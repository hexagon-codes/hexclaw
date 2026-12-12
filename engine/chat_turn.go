package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/hexagon-codes/hexclaw/adapter"
	"github.com/hexagon-codes/hexclaw/session"
	"github.com/hexagon-codes/hexclaw/storage"
)

// 同步与流式入口在会话归属、串行化与重放之后、读长历史和选技能之前共用此判断。
func (e *ReActEngine) handleLocalChatTurn(ctx context.Context, msg *adapter.Message) (*adapter.Reply, error) {
	if !plainChatInput(ctx, msg) || e.store == nil {
		return nil, nil
	}
	receipt, announcement := adapter.ChatReceipt(msg.Content)
	status := chatStatusQuestion(msg.Content)
	if !receipt && !status {
		return nil, nil
	}
	kind, answer := "receipt", "收到。"
	if !announcement && (status || confirmationReply(msg.Content)) {
		last, err := e.priorChatMessage(ctx, msg, status)
		if err != nil {
			return nil, err
		}
		if status {
			kind, answer = "status", chatStatusAnswer(last)
		} else if last != nil && last.Role == "assistant" &&
			(isCronClarificationQuestion(last.Content) || strings.HasSuffix(strings.TrimSpace(last.Content), "？") || strings.HasSuffix(strings.TrimSpace(last.Content), "?")) {
			if msg.ReplyTo != "" {
				recent, err := storage.ListContextMessages(ctx, e.store, msg.SessionID, 1, 0)
				if err != nil {
					return nil, err
				}
				if len(recent) == 0 || recent[0].ID != last.ID {
					return e.saveLocalChatTurn(ctx, msg, "status", "这条确认引用了之前的问题。请说明现在想继续哪一项。")
				}
			}
			if approvals, ok := e.store.(DurableToolApprovalStore); ok {
				pending, err := approvals.ListPendingToolApprovals(ctx, msg.UserID, msg.SessionID, time.Now())
				if err != nil {
					return nil, err
				}
				if len(pending) > 0 {
					return e.saveLocalChatTurn(ctx, msg, "status", "本会话有待确认的工具操作，请通过原审批入口处理。")
				}
			}
			// 已有的对话澄清（含定时任务）继续由原入口处理。
			return nil, nil
		}
	}
	return e.saveLocalChatTurn(ctx, msg, kind, answer)
}

func plainChatInput(ctx context.Context, msg *adapter.Message) bool {
	if msg == nil || len(msg.Attachments) != 0 || msg.RegenerateFromMessageID != "" || isSystemDispatch(msg) || workflowStepOptions(ctx) != nil {
		return false
	}
	for _, key := range []string{"documents", "skills", "prompt_invocation", "k12_task_intent", "k12_active_material", "k12_provided_materials"} {
		if msg.Metadata[key] != "" {
			return false
		}
	}
	return msg.Metadata["scenario"] != "k12"
}

func confirmationReply(text string) bool {
	switch strings.ToLower(strings.Trim(strings.TrimSpace(text), "，,。.!！")) {
	case "好", "好的", "ok", "okay":
		return true
	}
	return false
}

func chatStatusQuestion(text string) bool {
	switch strings.ToLower(strings.TrimRight(strings.TrimSpace(text), "?？。")) {
	case "处理好了吗", "上个请求怎么样了", "上一个请求怎么样了", "刚才的请求完成了吗", "刚才的任务完成了吗", "到哪一步了", "现在到哪一步了", "what is the status of my last request":
		return true
	}
	return false
}

// 引用只在已核实归属的会话内生效；钉钉平台消息 ID 需先映射为原实例的请求身份。
func (e *ReActEngine) priorChatMessage(ctx context.Context, msg *adapter.Message, status bool) (*storage.MessageRecord, error) {
	if msg.ReplyTo != "" {
		record, err := e.store.GetMessage(ctx, msg.ReplyTo)
		if identity, ok := adapter.PlatformInstanceIdentityFromContext(ctx); ok && errors.Is(err, storage.ErrNotFound) {
			requestID := storage.IMRequestIDForEvent(identity.Platform, identity.ID, msg.ReplyTo)
			record, err = e.store.GetMessage(ctx, requestID+":assistant")
		}
		if err == nil && record != nil && record.Role == "user" && record.SessionID == msg.SessionID && record.RequestID != "" {
			record, err = e.store.GetMessage(ctx, record.RequestID+":assistant")
		}
		if errors.Is(err, storage.ErrNotFound) || err == nil && (record == nil || record.SessionID != msg.SessionID) {
			return nil, nil
		}
		return record, err
	}
	// 仅无引用的状态查询可跳过完整的本地回合。其他确认仍严格对应最近一条消息。
	for offset := 0; ; offset += 2 {
		records, err := storage.ListContextMessages(ctx, e.store, msg.SessionID, 1, offset)
		if err != nil || len(records) == 0 {
			return nil, err
		}
		last := records[0]
		if !status || !completedLocalChatTurn(last) {
			return last, nil
		}
		previous, err := storage.ListContextMessages(ctx, e.store, msg.SessionID, 1, offset+1)
		if err != nil || len(previous) == 0 {
			return nil, err
		}
		user := previous[0]
		if user == nil || user.Role != "user" || user.SessionID != msg.SessionID || last.SessionID != msg.SessionID || user.RequestID != last.RequestID {
			return nil, nil
		}
	}
}

func chatTurnMetadata(last *storage.MessageRecord) (durableAssistantMetadata, bool) {
	var meta durableAssistantMetadata
	if last == nil || last.Role != "assistant" {
		return meta, false
	}
	raw := last.Metadata
	if raw == "" || raw == "{}" {
		raw = last.Meta
	}
	err := json.Unmarshal([]byte(raw), &meta)
	return meta, err == nil
}

func completedLocalChatTurn(last *storage.MessageRecord) bool {
	meta, ok := chatTurnMetadata(last)
	if !ok || last.RequestID == "" || (meta.LocalTurn != "receipt" && meta.LocalTurn != "status") || len(meta.RuntimeEvents) == 0 {
		return false
	}
	event := meta.RuntimeEvents[len(meta.RuntimeEvents)-1].Event
	return event.Kind == adapter.RuntimeEventTerminal && event.TerminalStatus == adapter.RuntimeTerminalCompleted
}

func chatStatusAnswer(last *storage.MessageRecord) string {
	if meta, ok := chatTurnMetadata(last); ok && meta.LocalTurn == "" {
		for i := len(meta.RuntimeEvents) - 1; i >= 0; i-- {
			event := meta.RuntimeEvents[i].Event
			if event.Kind != adapter.RuntimeEventTerminal {
				continue
			}
			switch event.TerminalStatus {
			case adapter.RuntimeTerminalCompleted:
				return "上一条请求的回复已完成，可在本会话中查看。"
			case adapter.RuntimeTerminalCancelled:
				return "上一条请求已取消。"
			case adapter.RuntimeTerminalFailed:
				if event.TerminalReason == adapter.TerminalReasonBudget {
					return "上一条请求已达到执行预算并停止。"
				}
				return "上一条请求处理失败。"
			}
		}
		if strings.TrimSpace(last.Content) != "" {
			return "这条请求已有一条保存的回复，暂时查不到独立的完成回执。"
		}
	}
	return "暂时查不到这条请求的终态。你可以引用想查询的那条消息。"
}

func (e *ReActEngine) saveLocalChatTurn(ctx context.Context, msg *adapter.Message, kind, content string) (*adapter.Reply, error) {
	if err := e.sessions.SaveUserMessage(ctx, msg.SessionID, msg); err != nil {
		return nil, err
	}
	wire := adapter.NewRuntimeWire(msg.Metadata["assistant_message_id"], adapter.ReasoningDisclosure{Visibility: adapter.ReasoningNotExposed})
	wire.Decorate(&adapter.ReplyChunk{Content: content, Done: true})
	snapshot := wire.Snapshot()
	record, err := e.sessions.SaveAssistantReply(ctx, msg.SessionID, content, session.AssistantMeta{
		LocalTurn: kind, RequestID: messageRequestID(msg), AgentName: assistantAgentName(msg.Metadata),
		RuntimeEvents: snapshot.RuntimeEvents, LastSequence: snapshot.LastSequence, ReasoningReceipt: &snapshot.ReasoningReceipt,
	})
	if err != nil {
		return nil, err
	}
	return &adapter.Reply{Content: content, ReceiptOnly: kind == "receipt", Metadata: withAssistantMessageID(nil, record.ID),
		AssistantMessageID: record.ID, RuntimeEvents: snapshot.RuntimeEvents, LastSequence: snapshot.LastSequence}, nil
}
