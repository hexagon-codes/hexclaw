// Package session 提供会话管理
//
// 会话管理器负责：
//   - 创建/恢复会话
//   - 维护对话上下文窗口（最近 N 轮消息）
//   - 自动生成会话标题
//   - 将消息历史转换为 LLM 可理解的格式
//
// 会话数据持久化到 Storage 层。
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/hexagon-codes/hexagon"
	"github.com/hexagon-codes/hexagon/runtime"
	"github.com/hexagon-codes/hexclaw/adapter"
	"github.com/hexagon-codes/hexclaw/config"
	"github.com/hexagon-codes/hexclaw/internal/mediaflow"
	"github.com/hexagon-codes/hexclaw/internal/sqliteutil"
	"github.com/hexagon-codes/hexclaw/storage"
	"github.com/hexagon-codes/toolkit/lang/stringx"
	"github.com/hexagon-codes/toolkit/util/idgen"
)

// Manager 会话管理器
//
// 管理用户会话的生命周期，维护对话上下文。
// 线程安全，支持并发会话操作。
type Manager struct {
	store storage.Store
	cfg   config.MemoryConfig
}

// NewManager 创建会话管理器
func NewManager(store storage.Store, cfg config.MemoryConfig) *Manager {
	return &Manager{
		store: store,
		cfg:   cfg,
	}
}

type transientTurnKey struct{}

// WithTransientTurn 供已有独立持久回执的后台任务使用。身份和工具权限不变，不读写用户聊天记录。
func WithTransientTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, transientTurnKey{}, true)
}

func transientTurn(ctx context.Context) bool {
	v, _ := ctx.Value(transientTurnKey{}).(bool)
	return v
}

// GetOrCreate 获取或创建会话
//
// 会话 scope = (UserID, Platform, InstanceID, ChatID)，确保多实例不串上下文。
// 如果 sessionID 不为空且存在，返回已有会话。
// 如果 sessionID 为空或不存在，创建新会话。
func (m *Manager) GetOrCreate(ctx context.Context, msg *adapter.Message) (*storage.Session, error) {
	if transientTurn(ctx) {
		return &storage.Session{ID: "sess-" + idgen.ShortID(), UserID: msg.UserID, Platform: string(msg.Platform)}, nil
	}
	// 路由可按实例名匹配；会话归属只认入站账号，不随显示名复用或漂移。
	instanceID := msg.InstanceID
	if msg.Platform == adapter.PlatformDingtalk {
		if origin, ok := adapter.PlatformInstanceIdentityFromContext(ctx); ok {
			if origin.Platform != string(msg.Platform) {
				return nil, fmt.Errorf("DingTalk session origin mismatch")
			}
			instanceID = origin.ID
		}
	}
	// 如果消息已有 SessionID，尝试恢复
	if msg.SessionID != "" {
		sess, err := m.store.GetSession(ctx, msg.SessionID)
		if err == nil {
			if sess.UserID != msg.UserID {
				return nil, fmt.Errorf("会话 %s 不属于当前用户", msg.SessionID)
			}
			if msg.Platform == adapter.PlatformDingtalk && (sess.Platform != string(msg.Platform) ||
				sess.InstanceID != instanceID || sess.ChatID != msg.ChatID) {
				return nil, fmt.Errorf("DingTalk conversation does not own this session")
			}
			return sess, nil
		}
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return nil, fmt.Errorf("加载会话失败: %w", err)
		}
	}

	// 对 IM/WebSocket 等无显式 SessionID 的场景，按 scope 复用最近会话。
	if msg.ChatID != "" || instanceID != "" {
		sess, err := m.store.FindSessionByScope(ctx, msg.UserID, string(msg.Platform), instanceID, msg.ChatID)
		if err == nil {
			return sess, nil
		}
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return nil, fmt.Errorf("按 scope 查找会话失败: %w", err)
		}
	}

	// 创建新会话，scope 包含 InstanceID 以隔离多实例
	sessionID := msg.SessionID
	if sessionID == "" {
		sessionID = "sess-" + idgen.ShortID()
	}

	sess := &storage.Session{
		ID:         sessionID,
		UserID:     msg.UserID,
		Platform:   string(msg.Platform),
		InstanceID: instanceID,
		ChatID:     msg.ChatID,
		Title:      generateTitleForMessage(msg),
		CreatedAt:  time.Now(),
		UpdatedAt:  time.Now(),
	}

	if err := m.store.CreateSession(ctx, sess); err != nil {
		return nil, fmt.Errorf("创建会话失败: %w", err)
	}

	return sess, nil
}

type messageMetadata struct {
	Attachments []adapter.Attachment `json:"attachments,omitempty"`
	// Documents 文档卡片（name/mime/size），前端随请求 metadata["documents"] 上送的 ChatDocumentRef[] JSON。
	// 此前只存前端本地、重载即丢 → 文档退化为纯文本；现一并落库（BUG-20260626）。
	Documents json.RawMessage `json:"documents,omitempty"`
	// Skills 发送时挂载/召唤的技能名（前端气泡 chip）。前端随请求 metadata["skills"] 逗号分隔上送；
	// 此前持久化漏编码 → 重载后 metadata.skills 缺失、chip 消失。现解析成**数组**一并落库
	// （与前端内存态 userMeta.skills、getMessageSkills 的 Array.isArray 契约一致）（BUG-20260627 #4）。
	Skills               []string        `json:"skills,omitempty"`
	PromptInvocation     json.RawMessage `json:"prompt_invocation,omitempty"`
	K12TaskIntent        json.RawMessage `json:"k12_task_intent,omitempty"`
	K12ActiveMaterial    json.RawMessage `json:"k12_active_material,omitempty"`
	K12ProvidedMaterials json.RawMessage `json:"k12_provided_materials,omitempty"`
}

// SaveUserMessage 保存用户消息到会话。
func (m *Manager) SaveUserMessage(ctx context.Context, sessionID string, msg *adapter.Message) error {
	if transientTurn(ctx) {
		return nil
	}
	if ChatRegenerationFromContext(ctx).matches(sessionID, requestIDFromMetadata(msg.Metadata)) {
		return nil // 原用户及其附件保留同一条持久记录。
	}
	metadata, err := encodeMessageMetadata(msg.Attachments, msg.Metadata["documents"], msg.Metadata["skills"], msg.Metadata)
	if err != nil {
		return fmt.Errorf("编码消息元数据失败: %w", err)
	}

	record := &storage.MessageRecord{
		ID:        userMessageID(msg.Metadata),
		SessionID: sessionID,
		Role:      "user",
		Content:   msg.Content,
		// BUG-20260626：图片附件 base64 存独立列 attachments（不受 metadata 64KB 截断）；
		// 读取时由 scanMessage 合并回 metadata，前端继续读 metadata.attachments 渲染。
		Attachments: metadata,
		RequestID:   requestIDFromMetadata(msg.Metadata),
		CreatedAt:   time.Now(),
	}
	if err := m.saveMessage(ctx, record); err != nil {
		return err
	}
	// 保留渠道原消息ID；工具副作用另引用实际持久用户消息主键。
	if msg.Metadata == nil {
		msg.Metadata = make(map[string]string)
	}
	msg.Metadata["source_message_id"] = record.ID

	// 首条用户消息时自动更新默认标题（同步、无 LLM 依赖）
	m.autoUpdateDefaultTitle(ctx, sessionID, msg.Content)
	return nil
}

// SaveAssistantMessage 保存助手回复到会话
func (m *Manager) SaveAssistantMessage(ctx context.Context, sessionID, content string) error {
	_, err := m.SaveAssistantMessageRecord(ctx, sessionID, content)
	return err
}

// SaveAssistantMessageRecord 保存助手回复并返回消息记录。
func (m *Manager) SaveAssistantMessageRecord(ctx context.Context, sessionID, content string) (*storage.MessageRecord, error) {
	return m.SaveAssistantMessageWithMeta(ctx, sessionID, content, "")
}

// AssistantMeta 助手消息的完整元数据。
type AssistantMeta struct {
	// LocalTurn 在持久会话中区分宿主生成的回执和状态答复。
	LocalTurn string
	// RequireActiveSession 仅为原运行收口请求原子会话检查，默认false保持普通保存合同。
	// 底层必须实现 ActiveSessionMessageWriter；不支持时明确报告失败，不作非原子降级。
	RequireActiveSession bool
	MessageID            string
	Reasoning            string
	ThinkingDuration     int
	// ReasoningReceipt 是助手消息冻结的推理执行回执，必须与 runtime snapshot 一起持久化。
	ReasoningReceipt *adapter.ReasoningReceipt
	Provider         string
	Model            string
	AgentName        string
	RequestID        string
	// ToolCalls 本轮工具调用记录。持久化进 meta.tool_calls，切会话/重启重载后
	// 前端 normalizeLoadedMessage 据此重建工具卡（修「重载即蒸发」）。
	ToolCalls []adapter.ToolCall
	// Blocks 本轮有序内容块流（text↔tool 交错序）。持久化进 meta.blocks，重载后
	// 前端据此按序渲染多步 ReAct（而非回退扁平 content+tool_calls 的单轮近似）。
	Blocks []adapter.Block
	// ReplyMetadata carries structured UI metadata that must survive reload.
	// SaveAssistantReply applies its own allowlist; callers may pass the live
	// reply map without persisting routing, credentials, or internal flags.
	ReplyMetadata       map[string]string
	ReasoningDisclosure adapter.ReasoningDisclosure
	RuntimeEvents       []adapter.SequencedRuntimeEvent
	LastSequence        uint64
}

var replySafeAssistantMetadataKeys = map[string]struct{}{
	"producer_kind":              {},
	"locale":                     {},
	"self_context_receipt":       {},
	"provider_display_name":      {},
	"model_display_label":        {},
	"provider_instance_id":       {},
	"skill_context_receipts":     {},
	"teaching_context_receipts":  {},
	"record":                     {},
	"print_artifacts":            {},
	"print_reply_action":         {},
	"text_solve_run_id":          {},
	"text_solve_refs":            {},
	"text_solve_finalization_id": {},
	"text_solve_input_digest":    {},
	"answer_source":              {},
}

// SaveAssistantMessageWithMeta 保存助手回复（含 reasoning 等元数据）并返回消息记录。
func (m *Manager) SaveAssistantMessageWithMeta(ctx context.Context, sessionID, content, reasoning string) (*storage.MessageRecord, error) {
	return m.SaveAssistantMessageWithMetaAndRequestID(ctx, sessionID, content, reasoning, "")
}

// SaveAssistantMessageWithMetaAndRequestID 保存助手回复（含 reasoning 和 request_id）并返回消息记录。
// Deprecated: 新代码请使用 SaveAssistantReply。
func (m *Manager) SaveAssistantMessageWithMetaAndRequestID(ctx context.Context, sessionID, content, reasoning, requestID string) (*storage.MessageRecord, error) {
	return m.SaveAssistantReply(ctx, sessionID, content, AssistantMeta{
		Reasoning: reasoning,
		RequestID: requestID,
	})
}

// SaveAssistantMessageFull 保存助手回复（含 reasoning、thinking_duration 和 request_id）。
// Deprecated: 新代码请使用 SaveAssistantReply。
func (m *Manager) SaveAssistantMessageFull(ctx context.Context, sessionID, content, reasoning string, thinkingDuration int, requestID string) (*storage.MessageRecord, error) {
	return m.SaveAssistantReply(ctx, sessionID, content, AssistantMeta{
		Reasoning:        reasoning,
		ThinkingDuration: thinkingDuration,
		RequestID:        requestID,
	})
}

// SaveAssistantReply 统一的助手消息保存方法。
// 所有元数据（reasoning、duration、provider、model、agent）一次性写入 meta 字段。
func (m *Manager) SaveAssistantReply(ctx context.Context, sessionID, content string, am AssistantMeta) (*storage.MessageRecord, error) {
	metaMap := map[string]any{}
	if am.LocalTurn != "" {
		metaMap["local_turn"] = am.LocalTurn
	}
	stage := ChatRegenerationFromContext(ctx)
	if stage.matches(sessionID, am.RequestID) {
		metaMap["regenerate_from_message_id"] = stage.snapshot.Source.ID
	}
	disclosure := am.ReasoningDisclosure
	if disclosure.Visibility == "" {
		disclosure = ReasoningDisclosureFromContext(ctx)
	}
	if disclosure.Visibility == "" {
		disclosure.Visibility = adapter.ReasoningNotExposed
	}
	if am.Reasoning != "" && disclosure.Visibility == adapter.ReasoningVisible {
		metaMap["reasoning"] = am.Reasoning
	}
	if am.ThinkingDuration > 0 {
		metaMap["thinking_duration"] = am.ThinkingDuration
	}
	if am.Provider != "" {
		metaMap["provider"] = am.Provider
	}
	if am.Model != "" {
		metaMap["model"] = am.Model
	}
	if am.AgentName != "" {
		metaMap["agent_name"] = am.AgentName
	}
	// 工具调用持久化进 meta.tool_calls（schema 早有此约定，此前实现遗漏）——
	// 重载后前端据此重建工具卡，不再「重载即蒸发」。
	if len(am.ToolCalls) > 0 {
		metaMap["tool_calls"] = am.ToolCalls
	}
	// 有序内容块持久化进 meta.blocks —— 重载后多步 ReAct 仍按真实交错序渲染。
	if len(am.Blocks) > 0 {
		metaMap["blocks"] = am.Blocks
	}
	for key, value := range am.ReplyMetadata {
		if _, ok := replySafeAssistantMetadataKeys[key]; ok && value != "" {
			metaMap[key] = value
		}
	}
	messageID := am.MessageID
	if messageID == "" {
		messageID = assistantMessageIDFromContext(ctx)
	}
	if messageID != "" {
		metaMap["assistant_message_id"] = messageID
		metaMap["backend_message_id"] = messageID
		metaMap["message_id"] = messageID
		metaMap["reasoning_disclosure"] = disclosure
		if am.ReasoningReceipt != nil {
			metaMap["reasoning_receipt"] = adapter.NormalizeReasoningReceipt(am.ReasoningReceipt)
		}
		metaMap["runtime_events"] = append([]adapter.SequencedRuntimeEvent(nil), am.RuntimeEvents...)
		metaMap["last_sequence"] = am.LastSequence
	}
	meta := "{}"
	if len(metaMap) > 0 {
		if b, err := json.Marshal(metaMap); err == nil {
			meta = string(b)
		}
	}
	if messageID == "" {
		messageID = "msg-" + idgen.ShortID()
	}
	msg := &storage.MessageRecord{
		ID:        messageID,
		SessionID: sessionID,
		Role:      "assistant",
		Content:   content,
		Metadata:  meta,
		RequestID: am.RequestID,
		CreatedAt: time.Now(),
	}
	if completion, ok := mediaflow.ReplyCompletionFromContext(ctx); ok {
		assetRefs, _ := json.Marshal(completion.Assets)
		metaMap["artifacts"] = string(assetRefs)
		operationRefs, _ := json.Marshal(completion.Operations)
		metaMap["media_operations"] = string(operationRefs)
		if encoded, err := json.Marshal(metaMap); err == nil {
			msg.Metadata = string(encoded)
		}
		attachments := make([]adapter.Attachment, 0, len(completion.Assets))
		for _, asset := range completion.Assets {
			attachments = append(attachments, adapter.Attachment{ID: asset.ID, Type: asset.Kind, Name: path.Base(asset.Path), Mime: asset.MIME, URL: "/api/v1/files/generated/" + asset.Path, Size: asset.Size})
		}
		encoded, err := json.Marshal(messageMetadata{Attachments: attachments})
		if err != nil {
			return nil, err
		}
		msg.Attachments = string(encoded)
	}
	if completion, ok := storage.AssistantCompletionFromContext(ctx); ok {
		var existing messageMetadata
		if msg.Attachments != "" {
			if err := json.Unmarshal([]byte(msg.Attachments), &existing); err != nil {
				return nil, err
			}
		}
		existing.Attachments = append(existing.Attachments, completion.Attachments...)
		encoded, err := json.Marshal(existing)
		if err != nil {
			return nil, err
		}
		msg.Attachments = string(encoded)
	}
	if transientTurn(ctx) {
		return msg, nil
	}
	if err := persistProviderOutputHistory(ctx, msg); err != nil {
		return nil, err
	}
	if stage.matches(sessionID, am.RequestID) {
		stage.draft, stage.values = msg, ctx
		return msg, nil
	}
	var saveErr error
	if am.RequireActiveSession {
		writer, ok := m.store.(storage.ActiveSessionMessageWriter)
		if !ok {
			return nil, fmt.Errorf("storage does not support atomic active-session message writes")
		}
		saveErr = sqliteutil.RetryOnBusy(ctx, func() error { return writer.SaveMessageIfSessionActive(ctx, msg) })
	} else {
		saveErr = m.saveMessage(ctx, msg)
	}
	if saveErr != nil {
		return nil, saveErr
	}
	return msg, nil
}

type assistantMessageIDContextKey struct{}
type reasoningDisclosureContextKey struct{}

type reasoningDisclosureState struct {
	mu         sync.Mutex
	disclosure adapter.ReasoningDisclosure
}

func WithAssistantMessageID(ctx context.Context, messageID string) context.Context {
	return context.WithValue(ctx, assistantMessageIDContextKey{}, messageID)
}

func WithReasoningDisclosureState(ctx context.Context) context.Context {
	return context.WithValue(ctx, reasoningDisclosureContextKey{}, &reasoningDisclosureState{
		disclosure: adapter.ReasoningDisclosure{Visibility: adapter.ReasoningNotExposed},
	})
}

func RecordReasoningDisclosure(ctx context.Context, disclosure adapter.ReasoningDisclosure) {
	if disclosure.Visibility != adapter.ReasoningVisible || ctx == nil {
		return
	}
	state, _ := ctx.Value(reasoningDisclosureContextKey{}).(*reasoningDisclosureState)
	if state == nil {
		return
	}
	state.mu.Lock()
	state.disclosure = disclosure
	state.mu.Unlock()
}

func ReasoningDisclosureFromContext(ctx context.Context) adapter.ReasoningDisclosure {
	if ctx == nil {
		return adapter.ReasoningDisclosure{Visibility: adapter.ReasoningNotExposed}
	}
	state, _ := ctx.Value(reasoningDisclosureContextKey{}).(*reasoningDisclosureState)
	if state == nil {
		return adapter.ReasoningDisclosure{Visibility: adapter.ReasoningNotExposed}
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.disclosure
}

func assistantMessageIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	messageID, _ := ctx.Value(assistantMessageIDContextKey{}).(string)
	return messageID
}

func (m *Manager) PersistAssistantRuntimeSnapshot(
	ctx context.Context,
	messageID string,
	snapshot adapter.RuntimeSnapshot,
) error {
	return m.persistAssistantRuntimeSnapshot(ctx, messageID, snapshot, false)
}

// PersistAssistantRuntimeSnapshotIfSessionActive 仅供原运行取消收口显式请求原子活动检查。
// 不支持该存储能力时返回持久化失败，不降级成存在检查后的普通UPDATE。
func (m *Manager) PersistAssistantRuntimeSnapshotIfSessionActive(ctx context.Context, messageID string, snapshot adapter.RuntimeSnapshot) error {
	return m.persistAssistantRuntimeSnapshot(ctx, messageID, snapshot, true)
}

func (m *Manager) persistAssistantRuntimeSnapshot(ctx context.Context, messageID string, snapshot adapter.RuntimeSnapshot, requireActiveSession bool) error {
	record, err := m.store.GetMessage(ctx, messageID)
	if err != nil {
		return err
	}
	raw, err := encodeAssistantRuntimeSnapshot(record, snapshot)
	if err != nil {
		return err
	}
	if requireActiveSession {
		writer, ok := m.store.(storage.ActiveSessionMessageMetadataWriter)
		if !ok {
			return fmt.Errorf("storage does not support atomic active-session metadata writes")
		}
		return writer.UpdateMessageMetadataIfSessionActive(ctx, messageID, raw)
	}
	return m.store.UpdateMessageMetadata(ctx, messageID, raw)
}

func encodeAssistantRuntimeSnapshot(record *storage.MessageRecord, snapshot adapter.RuntimeSnapshot) (string, error) {
	meta := map[string]any{}
	if record.Metadata != "" {
		_ = json.Unmarshal([]byte(record.Metadata), &meta)
	}
	meta["assistant_message_id"] = record.ID
	meta["backend_message_id"] = record.ID
	meta["message_id"] = record.ID
	disclosure := snapshot.ReasoningDisclosure
	if disclosure.Visibility != adapter.ReasoningVisible {
		disclosure = adapter.ReasoningDisclosure{Visibility: adapter.ReasoningNotExposed}
		delete(meta, "reasoning")
	} else if snapshot.Reasoning != "" {
		meta["reasoning"] = snapshot.Reasoning
	} else {
		delete(meta, "reasoning")
	}
	meta["reasoning_disclosure"] = disclosure
	meta["reasoning_receipt"] = adapter.NormalizeReasoningReceipt(&snapshot.ReasoningReceipt)
	meta["runtime_events"] = snapshot.RuntimeEvents
	if len(snapshot.Blocks) > 0 {
		meta["blocks"] = snapshot.Blocks
	}
	if len(snapshot.ToolCalls) > 0 {
		meta["tool_calls"] = snapshot.ToolCalls
	}
	meta["last_sequence"] = snapshot.LastSequence
	raw, err := json.Marshal(meta)
	return string(raw), err
}

// saveMessage 持久化一条消息，并对 SQLite 写写冲突（SQLITE_BUSY/517）做有限退避重试。
//
// 并发写场景下底层存储可能瞬时返回 "database is locked (517)" 之类的可重试错误
// （busy_timeout 不覆盖 BUSY_SNAPSHOT 写写冲突）。直接上抛会导致用户/助手消息
// 被静默丢弃、上下文残缺。这里统一经 sqliteutil.RetryOnBusy 重试，让瞬时冲突在
// 对方提交后自动落库；非 BUSY 错误立即原样返回，不改变错误语义。
//
// 重试用的写入闭包是幂等的：消息 ID 在上层已生成且固定，重复 INSERT 同一行
// 在首次成功后不会发生（成功即返回 nil，不再重试）。
func (m *Manager) saveMessage(ctx context.Context, record *storage.MessageRecord) error {
	return sqliteutil.RetryOnBusy(ctx, func() error {
		return m.store.SaveMessage(ctx, record)
	})
}

func requestIDFromMetadata(metadata map[string]string) string {
	if metadata == nil {
		return ""
	}
	return metadata["request_id"]
}

// userMessageID 选定用户消息的存储主键：优先用前端 request_id（前端唯一持有的消息句柄，
// 编辑/重试时按它 DELETE /api/v1/messages/{id}）；缺省才回退生成。二者一致后端 delete 才命中，
// 否则 404 → 前端报 "删除消息失败"（BUG-20260626）。
func userMessageID(metadata map[string]string) string {
	if rid := requestIDFromMetadata(metadata); rid != "" {
		return rid
	}
	return "msg-" + idgen.ShortID()
}

// BuildContext 构建对话上下文
//
// 从存储中加载最近 N 轮消息，转换为 hexagon.Message（即 llm.Message）格式。
// 消息按时间正序排列，最新消息在最后。
// 如果消息数超过 maxTurns，只返回最近的 maxTurns 条。
func (m *Manager) contextMessageLimit() int {
	maxTurns := m.cfg.Conversation.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 50
	}
	return maxTurns
}

func (m *Manager) BuildContext(ctx context.Context, sessionID string) ([]hexagon.Message, error) {
	if transientTurn(ctx) {
		return nil, nil
	}
	var records []*storage.MessageRecord
	if stage := ChatRegenerationFromContext(ctx); stage != nil && stage.snapshot.Source.SessionID == sessionID {
		records = stage.snapshot.Prefix
	} else {
		var err error
		records, err = storage.ListContextMessages(ctx, m.store, sessionID, m.contextMessageLimit(), 0)
		if err != nil {
			return nil, fmt.Errorf("加载消息历史失败: %w", err)
		}
	}

	messages := make([]hexagon.Message, 0, len(records))
	for _, r := range records {
		if r.Role == "user" {
			attachments := decodeMessageAttachments(r.Metadata)
			messages = append(messages, buildHistoricalUserMessage(r.Content, attachments))
			continue
		}
		if r.Role == "assistant" {
			group, found, err := restoreProviderOutputHistory(r.Metadata)
			if err != nil {
				return nil, err
			}
			if found {
				messages = append(messages, alignProviderOutputHistory(projectChatToolHistory(group), historicalAssistantMediaReferences(r))...)
				continue
			}
		}
		messages = append(messages, hexagon.Message{
			Role:    toRole(r.Role),
			Content: historicalAssistantMediaReferences(r),
		})
	}

	// Token 预算兜底：按字符数近似估算，从最新消息往回保留
	// 预留 40% 给 system prompt + knowledge context + 新回复
	tokenBudget := m.cfg.Conversation.TokenBudget
	if tokenBudget <= 0 {
		tokenBudget = 60000 // 默认 6 万 token（适配 128K 上下文窗口的 ~47%）
	}
	// 近似：1 token ≈ 3 个字符（中文偏保守）
	charBudget := tokenBudget * 3
	totalChars := 0
	cutIdx := 0
	for i := len(messages) - 1; i >= 0; i-- {
		totalChars += len(messages[i].Content)
		if totalChars > charBudget {
			cutIdx = i + 1
			break
		}
	}
	if cutIdx > 0 && cutIdx < len(messages) {
		// Fix 12: 确保截断后以 user 消息开头，避免孤立的 assistant 消息
		for cutIdx < len(messages) && (messages[cutIdx].Role != "user" || messages[cutIdx].Name == runtime.ToolMediaMessageName) {
			cutIdx++
		}
		if cutIdx < len(messages) {
			messages = messages[cutIdx:]
		}
	}

	return messages, nil
}

// buildHistoricalUserMessage 保留本地图片来源与已有正文，不把耐久资产引用当成
// Base64 图片再次提交。当前请求的图片仍由原附件接纳链路处理。
func buildHistoricalUserMessage(content string, attachments []adapter.Attachment) hexagon.Message {
	retained := make([]adapter.Attachment, 0, len(attachments))
	for _, attachment := range attachments {
		assetRef := strings.TrimSpace(attachment.Data)
		if !strings.HasPrefix(assetRef, "asset://") {
			assetRef = strings.TrimSpace(attachment.URL)
		}
		if attachment.Type != "image" || !strings.HasPrefix(assetRef, "asset://") {
			retained = append(retained, attachment)
			continue
		}
		if content != "" {
			content += "\n\n"
		}
		content += "[Historical image source: " + assetRef + "]"
	}
	return adapter.BuildUserMessage(content, retained)
}

// ListSessions 列出用户的会话
func (m *Manager) ListSessions(ctx context.Context, userID string, limit, offset int) ([]*storage.Session, error) {
	return m.store.ListSessions(ctx, userID, limit, offset)
}

// DeleteSession 删除会话
func (m *Manager) DeleteSession(ctx context.Context, sessionID string) error {
	return m.store.DeleteSession(ctx, sessionID)
}

// CleanupOldSessions 清理超过指定天数未活跃的会话
func (m *Manager) CleanupOldSessions(ctx context.Context, olderThanDays int) (int64, error) {
	return m.store.CleanupOldSessions(ctx, olderThanDays)
}

// toRole 将字符串角色转换为 hexagon.LLMRole
func toRole(role string) hexagon.LLMRole {
	switch role {
	case "system":
		return hexagon.RoleSystem
	case "user":
		return hexagon.RoleUser
	case "assistant":
		return hexagon.RoleAssistant
	case "tool":
		return hexagon.RoleTool
	default:
		return hexagon.RoleUser
	}
}

// autoUpdateDefaultTitle 当 session 标题为默认值时，用消息内容同步更新。
func (m *Manager) autoUpdateDefaultTitle(ctx context.Context, sessionID, content string) {
	sess, err := m.store.GetSession(ctx, sessionID)
	if err != nil || sess == nil {
		return
	}
	title := strings.ToLower(strings.TrimSpace(sess.Title))
	if title != "" && title != "new chat" && title != "新对话" && title != "新会话" {
		return // 已有自定义标题
	}
	newTitle := generateTitle(content)
	if newTitle == "" {
		return
	}
	if writer, ok := m.store.(storage.SessionTitleWriter); ok {
		_, _ = writer.CompareAndSetSessionTitle(ctx, sess.ID, sess.UserID, sess.Title, newTitle)
	}
}

// generateTitle 从消息内容生成会话标题
//
// 取消息前 30 个字符作为标题。
// 后续可接入 LLM 自动生成更好的标题。
func generateTitle(content string) string {
	return stringx.Truncate(content, 30)
}

func generateTitleForMessage(msg *adapter.Message) string {
	if title := generateTitle(msg.Content); title != "" {
		return title
	}
	if len(msg.Attachments) > 0 {
		return "图片消息"
	}
	return ""
}

// encodeMessageMetadata 组装用户消息富内容 blob（图片附件 + 文档卡片）。
// documentsJSON 来自前端随请求 metadata["documents"] 上送的 ChatDocumentRef[] JSON（可空）。
func encodeMessageMetadata(attachments []adapter.Attachment, documentsJSON, skillsCSV string, invocation ...map[string]string) (string, error) {
	mm := messageMetadata{Attachments: attachments}
	if documentsJSON != "" && documentsJSON != "null" && json.Valid([]byte(documentsJSON)) {
		mm.Documents = json.RawMessage(documentsJSON)
	}
	mm.Skills = parseSkillsCSV(skillsCSV)
	if len(invocation) > 0 {
		for key, target := range map[string]*json.RawMessage{"prompt_invocation": &mm.PromptInvocation, "k12_task_intent": &mm.K12TaskIntent, "k12_active_material": &mm.K12ActiveMaterial, "k12_provided_materials": &mm.K12ProvidedMaterials} {
			value := invocation[0][key]
			if value != "" && json.Valid([]byte(value)) {
				*target = json.RawMessage(value)
			}
		}
	}
	if len(mm.Attachments) == 0 && mm.Documents == nil && len(mm.Skills) == 0 && mm.PromptInvocation == nil && mm.K12TaskIntent == nil && mm.K12ActiveMaterial == nil && mm.K12ProvidedMaterials == nil {
		return "{}", nil
	}
	data, err := json.Marshal(mm)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// parseSkillsCSV 把前端逗号分隔的挂载技能名解析成数组：trim 去空、丢空项、保持原顺序。
// 全空/空串返回 nil（配合 omitempty 不写 skills 键，无技能消息 metadata 保持干净）。
func parseSkillsCSV(csv string) []string {
	if strings.TrimSpace(csv) == "" {
		return nil
	}
	parts := strings.Split(csv, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func decodeMessageAttachments(raw string) []adapter.Attachment {
	if raw == "" || raw == "{}" {
		return nil
	}

	var metadata messageMetadata
	if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
		return nil
	}
	return metadata.Attachments
}
