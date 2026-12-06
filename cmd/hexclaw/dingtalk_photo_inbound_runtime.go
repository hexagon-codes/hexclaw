package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/hexagon-codes/hexclaw/adapter"
	"github.com/hexagon-codes/hexclaw/messagecontent"
	"github.com/hexagon-codes/hexclaw/records"
	agentrouter "github.com/hexagon-codes/hexclaw/router"
	k12 "github.com/hexagon-codes/hexclaw/scenarios/k12"
	k12storage "github.com/hexagon-codes/hexclaw/scenarios/k12/storage"
	k12usecase "github.com/hexagon-codes/hexclaw/scenarios/k12/usecase"
)

const (
	k12DingtalkPhotoRoutingObjectKind  = "dingtalk_photo_routing_confirmation"
	k12DingtalkPhotoUnreadableKind     = "dingtalk_photo_unreadable_result"
	k12DingtalkInboundRecoveryLimit    = 100
	k12DingtalkInboundMaxRetryInterval = 30 * time.Second
)

var errK12InboundPhotoRoutingSnapshotUnavailable = errors.New(
	"DingTalk inbound photo routing snapshot is unavailable",
)

const k12InboundPhotoCancelled = "image_task_canceled"

type k12InboundPhotoCoordinatorPort interface {
	Admit(context.Context, k12usecase.InboundPhotoAdmission) (k12usecase.InboundPhotoBundle, bool, error)
	Resume(context.Context, string, string) (k12usecase.InboundPhotoBundle, error)
	ResumeByIdentity(context.Context, k12usecase.InboundPhotoIdentity) (k12usecase.InboundPhotoBundle, error)
	Recoverable(context.Context, int) ([]k12usecase.InboundPhotoBundle, error)
	RecordImageTask(context.Context, string, string, int64, string) (k12usecase.InboundPhotoDispatch, error)
	RecordRoutingDecision(
		context.Context, string, string, int64, k12usecase.InboundPhotoRoutingDecision,
	) (k12usecase.InboundPhotoDispatch, error)
	RequestRoutingConfirmation(context.Context, string, string, int64) (k12usecase.InboundPhotoDispatch, error)
	ConfirmRouting(
		context.Context, string, string, int64, k12usecase.InboundPhotoRoutingDecision,
	) (k12usecase.InboundPhotoDispatch, error)
	RecordFinalArtifact(context.Context, string, string, int64, string) (k12usecase.InboundPhotoDispatch, error)
	BindReplyBatch(context.Context, string, string, int64, string) (k12usecase.InboundPhotoDispatch, error)
	CompleteReply(context.Context, string, string, int64) (k12usecase.InboundPhotoDispatch, error)
	FailTerminal(
		context.Context, string, string, int64,
		k12usecase.InboundPhotoTerminalStage, string,
	) (k12usecase.InboundPhotoDispatch, error)
}

type k12InboundPhotoImageTaskPort interface {
	k12ImageTaskFacade
	Retry(context.Context, string, string, int) (k12usecase.ImageTaskView, error)
}

type k12InboundPhotoFinalArtifactReader interface {
	GetGradingFinalArtifact(context.Context, string, string) (k12.GradingFinalArtifact, error)
	OpenGradingFinalAnnotatedAsset(context.Context, string, string) (k12.GradingFinalAnnotatedAsset, error)
}

type k12DingtalkPhotoReplyIdentityPort interface {
	k12DingtalkPhotoReplyBatchPort
	GetDeliveryBatchForMessageIdentity(
		context.Context,
		string,
		string,
		string,
		string,
		[]k12usecase.DeliveryAttachmentIdentity,
	) (k12.DeliveryBatch, error)
}

type k12DingtalkPhotoInboundRuntimeConfig struct {
	MessageLocale func() string
	BaseContext   context.Context
	Router        *agentrouter.Dispatcher
	Check         func(context.Context, *adapter.Message) error
	// BindDirect 在适配器事件进入 ACK 前，把 direct sender 提升为耐久 K12 物理目标绑定。
	BindDirect         func(context.Context, *adapter.Message) error
	ResolveInstanceID  func(string, string) (string, error)
	RecallStatusNotice func(context.Context, string, string) error
	ResolveRoute       func(k12.ImageTaskRouteSnapshot) (k12.ImageTaskRouteSnapshot, error)
	ResolveSharedRoute func(k12.ImageTaskRouteSnapshot) (k12.ImageTaskRouteSnapshot, error)
	Inbound            k12InboundPhotoCoordinatorPort
	ImageTasks         k12InboundPhotoImageTaskPort
	PracticeSets       k12InboundPhotoPracticeSetReader
	PracticeReturns    k12InboundPhotoPracticeReturnPort
	Artifacts          k12InboundPhotoFinalArtifactReader
	ReplyBatches       k12DingtalkPhotoReplyIdentityPort
	Now                func() int64
	PollInterval       time.Duration
	RetryInterval      time.Duration
	RestartCheckpoint  k12DingtalkPhotoRestartCheckpointPort
}

// k12DingtalkPhotoInboundRuntime 只编排 V88、ImageTask、V89 与既有 DeliveryBatch；
// 各自的幂等、CAS、媒体准备与回执状态机仍由原有领域实现唯一拥有。
type k12DingtalkPhotoInboundRuntime struct {
	messageLocale      func() string
	baseCtx            context.Context
	router             *agentrouter.Dispatcher
	check              func(context.Context, *adapter.Message) error
	bindDirect         func(context.Context, *adapter.Message) error
	resolveInstanceID  func(string, string) (string, error)
	recallStatusNotice func(context.Context, string, string) error
	resolveRoute       func(k12.ImageTaskRouteSnapshot) (k12.ImageTaskRouteSnapshot, error)
	resolveSharedRoute func(k12.ImageTaskRouteSnapshot) (k12.ImageTaskRouteSnapshot, error)
	inbound            k12InboundPhotoCoordinatorPort
	imageTasks         k12InboundPhotoImageTaskPort
	practiceSets       k12InboundPhotoPracticeSetReader
	practiceReturns    k12InboundPhotoPracticeReturnPort
	artifacts          k12InboundPhotoFinalArtifactReader
	replyBatches       k12DingtalkPhotoReplyIdentityPort
	replies            *k12DingtalkPhotoReplyCoordinator
	pollInterval       time.Duration
	retryInterval      time.Duration
	now                func() int64
	restartCheckpoint  k12DingtalkPhotoRestartCheckpointPort

	workerMu sync.Mutex
	running  map[string]struct{}
}

func newK12DingtalkPhotoInboundRuntime(
	config k12DingtalkPhotoInboundRuntimeConfig,
) *k12DingtalkPhotoInboundRuntime {
	baseCtx := config.BaseContext
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	pollInterval := config.PollInterval
	if pollInterval <= 0 {
		pollInterval = 500 * time.Millisecond
	}
	retryInterval := config.RetryInterval
	if retryInterval <= 0 {
		retryInterval = time.Second
	}
	now := config.Now
	if now == nil {
		now = func() int64 { return time.Now().Unix() }
	}
	runtime := &k12DingtalkPhotoInboundRuntime{
		baseCtx: baseCtx, router: config.Router, check: config.Check,
		bindDirect:         config.BindDirect,
		resolveInstanceID:  config.ResolveInstanceID,
		recallStatusNotice: config.RecallStatusNotice,
		resolveRoute:       config.ResolveRoute,
		resolveSharedRoute: config.ResolveSharedRoute,
		messageLocale:      config.MessageLocale,
		inbound:            config.Inbound, imageTasks: config.ImageTasks,
		practiceSets: config.PracticeSets, practiceReturns: config.PracticeReturns,
		artifacts: config.Artifacts, replyBatches: config.ReplyBatches,
		pollInterval: pollInterval, retryInterval: retryInterval,
		now:     now,
		running: make(map[string]struct{}),
	}
	runtime.restartCheckpoint = config.RestartCheckpoint
	if runtime.restartCheckpoint == nil {
		runtime.restartCheckpoint = newK12DingtalkPhotoRestartCheckpointFromEnvironment()
	}
	if config.ReplyBatches != nil {
		runtime.replies = newK12DingtalkPhotoReplyCoordinator(config.ReplyBatches)
	}
	return runtime
}

type k12DingtalkInboundPhotoCommand struct {
	StatusNoticeVersion string `json:"status_notice_version,omitempty"`
	MessageLocale       string `json:"message_locale,omitempty"`
	SchemaVersion       int    `json:"schema_version"`
	SourceSessionID     string `json:"source_session_id"`
	MessageIntent       string `json:"message_intent"`
	Provider            string `json:"provider"`
	Model               string `json:"model"`
}

func normalizeK12DingtalkInboundPhotoRoute(provider, model string) (string, string, bool) {
	provider = strings.TrimSpace(provider)
	model = strings.TrimSpace(model)
	return provider, model, provider != "" && model != "" &&
		!strings.EqualFold(provider, "auto") && !strings.EqualFold(model, "auto")
}

func k12DingtalkInboundIdentity(msg *adapter.Message) (k12usecase.InboundPhotoIdentity, error) {
	if msg == nil {
		return k12usecase.InboundPhotoIdentity{}, fmt.Errorf("DingTalk inbound photo message is required")
	}
	identity := k12usecase.InboundPhotoIdentity{
		Platform:          strings.ToLower(strings.TrimSpace(string(msg.Platform))),
		InstanceID:        strings.TrimSpace(msg.InstanceID),
		ChatID:            strings.TrimSpace(msg.ChatID),
		ProviderMessageID: strings.TrimSpace(msg.ID),
	}
	if identity.Platform != string(adapter.PlatformDingtalk) || identity.InstanceID == "" ||
		identity.ChatID == "" || identity.ProviderMessageID == "" {
		return k12usecase.InboundPhotoIdentity{}, fmt.Errorf("DingTalk inbound photo identity is incomplete")
	}
	return identity, nil
}

// AdmitInboundPhoto 在 callback ACK 前只做安全校验与 V88 原子接纳；模型与投递均由进程 worker 接续。
func (r *k12DingtalkPhotoInboundRuntime) AdmitInboundPhoto(
	ctx context.Context,
	msg *adapter.Message,
) (bool, error) {
	startedAt := time.Now()
	if r == nil || r.inbound == nil {
		return false, fmt.Errorf("DingTalk inbound photo runtime is unavailable")
	}
	if msg == nil || msg.Metadata["conversation_type"] == "2" || len(msg.Attachments) == 0 {
		return false, nil
	}
	for _, attachment := range msg.Attachments {
		if strings.TrimSpace(attachment.Type) != "image" {
			return false, nil
		}
	}
	originalMessage := msg
	identity, err := k12DingtalkInboundIdentity(msg)
	if err != nil {
		return false, err
	}
	pages, err := k12DingtalkAdmissionPages(msg.Attachments)
	if err != nil {
		return false, err
	}

	// 完整 provider identity 的首次冻结值优先于当前可变路由。
	existing, resumeErr := r.inbound.ResumeByIdentity(ctx, identity)
	if errors.Is(resumeErr, records.ErrNotFound) && r.resolveInstanceID != nil {
		instanceID, resolveErr := r.resolveInstanceID(identity.Platform, identity.InstanceID)
		if resolveErr != nil {
			return false, fmt.Errorf("resolve DingTalk inbound instance: %w", resolveErr)
		}
		if instanceID != identity.InstanceID {
			// 旧回执仍按首次接纳身份恢复；新消息以稳定实例身份匹配绑定。
			normalized := *msg
			normalized.InstanceID = instanceID
			msg = &normalized
			identity, err = k12DingtalkInboundIdentity(msg)
			if err != nil {
				return false, err
			}
			existing, resumeErr = r.inbound.ResumeByIdentity(ctx, identity)
		}
	}
	if resumeErr == nil {
		if r.check != nil {
			if err := r.check(ctx, msg); err != nil {
				return false, err
			}
		}
		pages[0].AssetName = existing.Asset.Name
		pages[0].AssetMIME = existing.Asset.MIME
		return r.admitPhotoPages(ctx, pages, existing.Receipt, originalMessage.InstanceID, startedAt)
	}
	if !errors.Is(resumeErr, records.ErrNotFound) {
		return false, resumeErr
	}

	route, handled, err := r.prepareDingtalkPhotoRoute(ctx, originalMessage, msg, k12DingtalkPhotoStatusNoticeVersion, r.check)
	if err != nil || !handled {
		return handled, err
	}
	return r.admitPhotoPages(ctx, pages, k12PhotoReceiptForRoute(identity, route), originalMessage.InstanceID, startedAt)
}

func (r *k12DingtalkPhotoInboundRuntime) admitPhotoPages(
	ctx context.Context, pages []k12usecase.InboundPhotoAdmission, receipt k12usecase.InboundPhotoReceipt,
	sourceInstanceID string, startedAt time.Time,
) (bool, error) {
	for i := range pages {
		pages[i].OwnerScope, pages[i].AgentName = receipt.OwnerScope, receipt.AgentName
		pages[i].BindingID, pages[i].Identity = receipt.BindingID, receipt.Identity
		pages[i].CommandJSON = receipt.CommandJSON
	}
	var bundles []k12usecase.InboundPhotoBundle
	var created bool
	var err error
	if len(pages) == 1 {
		var bundle k12usecase.InboundPhotoBundle
		bundle, created, err = r.inbound.Admit(ctx, pages[0])
		bundles = []k12usecase.InboundPhotoBundle{bundle}
	} else {
		group, ok := r.inbound.(interface {
			AdmitPages(context.Context, []k12usecase.InboundPhotoAdmission) ([]k12usecase.InboundPhotoBundle, bool, error)
		})
		if !ok {
			return false, errors.New("DingTalk multi-page photo admission is unavailable")
		}
		bundles, created, err = group.AdmitPages(ctx, pages)
	}
	if err != nil {
		return false, err
	}
	if len(bundles) != len(pages) {
		return false, errors.New("DingTalk photo admission returned an incomplete page set")
	}
	for _, bundle := range bundles {
		slog.Info("K12 DingTalk inbound photo admitted", "stage", "admitted",
			"source_instance_ref", k12DingtalkPhotoRestartCheckpointValueDigest(sourceInstanceID),
			"chat_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.Identity.ChatID),
			"provider_message_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.Identity.ProviderMessageID),
			"agent_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.AgentName),
			"receipt_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.ReceiptID),
			"resumed", !created, "page_index", bundle.Receipt.Identity.PageIndex,
			"pages", len(bundles), "admitted_at_ms", time.Now().UnixMilli(), "elapsed_ms", time.Since(startedAt).Milliseconds())
		r.schedule(bundle.Receipt.AgentName, bundle.Receipt.ReceiptID)
	}
	return true, nil
}

func (r *k12DingtalkPhotoInboundRuntime) workerKey(agentName, receiptID string) string {
	return strings.TrimSpace(agentName) + "\x00" + strings.TrimSpace(receiptID)
}

func (r *k12DingtalkPhotoInboundRuntime) schedule(agentName, receiptID string) {
	if r == nil || r.inbound == nil || r.imageTasks == nil {
		return
	}
	key := r.workerKey(agentName, receiptID)
	if key == "\x00" {
		return
	}
	r.workerMu.Lock()
	if _, exists := r.running[key]; exists {
		r.workerMu.Unlock()
		return
	}
	r.running[key] = struct{}{}
	r.workerMu.Unlock()
	go func() {
		defer func() {
			r.workerMu.Lock()
			delete(r.running, key)
			r.workerMu.Unlock()
		}()
		r.run(agentName, receiptID)
	}()
}

func (r *k12DingtalkPhotoInboundRuntime) run(agentName, receiptID string) {
	retryDelay := min(r.retryInterval, k12DingtalkInboundMaxRetryInterval)
	for {
		if err := r.baseCtx.Err(); err != nil {
			return
		}
		attemptStartedAt := time.Now()
		bundle, err := r.inbound.Resume(r.baseCtx, agentName, receiptID)
		if errors.Is(err, records.ErrNotFound) {
			// 入站聚合已不存在，结束对应worker，不重建或重发任务。
			return
		}
		done := false
		if err == nil {
			done, err = r.advance(r.baseCtx, bundle)
		}
		if done {
			return
		}
		delay := r.pollInterval
		if errors.Is(err, errK12DingtalkPhotoWaiting) {
			// 已知停止态仅观察原任务；用户显式恢复后仍由同一 worker 接续投递。
			delay = k12DingtalkInboundMaxRetryInterval
		} else if err != nil {
			delay = r.retryInterval
			if !errors.Is(err, records.ErrVersionConflict) {
				delay = retryDelay
				retryDelay = nextK12DingtalkPhotoRetryInterval(retryDelay)
				slog.Warn("K12 DingTalk inbound photo worker will retry",
					"agent", agentName,
					"receipt_id", receiptID,
					"dispatch_id", bundle.Dispatch.DispatchID,
					"image_task_id", bundle.Dispatch.ImageTaskID,
					"delivery_batch_id", bundle.Dispatch.DeliveryBatchID,
					"agent_ref", k12DingtalkPhotoRestartCheckpointValueDigest(agentName),
					"receipt_ref", k12DingtalkPhotoRestartCheckpointValueDigest(receiptID),
					"dispatch_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Dispatch.DispatchID),
					"image_task_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Dispatch.ImageTaskID),
					"delivery_batch_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Dispatch.DeliveryBatchID),
					"processing_status", bundle.Dispatch.ProcessingStatus,
					"routing_decision", bundle.Dispatch.RoutingDecision,
					"reply_status", bundle.Dispatch.ReplyStatus,
					"terminal_status", bundle.Dispatch.TerminalStatus,
					"elapsed_ms", time.Since(attemptStartedAt).Milliseconds(),
					"retry_delay_ms", delay.Milliseconds(),
					"error_type", fmt.Sprintf("%T", err),
					"error", err,
				)
			}
		} else {
			retryDelay = min(r.retryInterval, k12DingtalkInboundMaxRetryInterval)
		}
		timer := time.NewTimer(delay)
		select {
		case <-r.baseCtx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// 连续可恢复错误逐次退避；先检查上限，避免时长倍增溢出。
func nextK12DingtalkPhotoRetryInterval(current time.Duration) time.Duration {
	if current >= k12DingtalkInboundMaxRetryInterval/2 {
		return k12DingtalkInboundMaxRetryInterval
	}
	return current * 2
}

// Recover 只在平台实例已启动后调用；扫描结果按收据去重进入同一个进程 worker。
func (r *k12DingtalkPhotoInboundRuntime) Recover(ctx context.Context) (int, error) {
	if r == nil || r.inbound == nil {
		return 0, fmt.Errorf("DingTalk inbound photo runtime is unavailable")
	}
	pager, paged := r.inbound.(interface {
		RecoverableAfter(context.Context, string, int) ([]k12usecase.InboundPhotoBundle, error)
	})
	if !paged {
		bundles, err := r.inbound.Recoverable(ctx, k12DingtalkInboundRecoveryLimit)
		if err != nil {
			return 0, err
		}
		for _, bundle := range bundles {
			r.schedule(bundle.Receipt.AgentName, bundle.Receipt.ReceiptID)
		}
		return len(bundles), nil
	}
	count, after := 0, ""
	for {
		bundles, err := pager.RecoverableAfter(ctx, after, k12DingtalkInboundRecoveryLimit)
		if err != nil {
			return count, err
		}
		if len(bundles) == 0 {
			return count, nil
		}
		next := after
		for _, bundle := range bundles {
			if bundle.Dispatch.DispatchID <= after {
				return count, fmt.Errorf("DingTalk inbound photo recovery cursor did not advance")
			}
			next = max(next, bundle.Dispatch.DispatchID)
		}
		for _, bundle := range bundles {
			r.schedule(bundle.Receipt.AgentName, bundle.Receipt.ReceiptID)
		}
		count += len(bundles)
		after = next
	}
}

func (r *k12DingtalkPhotoInboundRuntime) advance(
	ctx context.Context,
	bundle k12usecase.InboundPhotoBundle,
) (bool, error) {
	if bundle.Dispatch.TerminalStatus == k12usecase.InboundPhotoTerminalFailed && bundle.Dispatch.TerminalStage == k12usecase.InboundPhotoTerminalStageImageTask {
		if resumer, ok := r.inbound.(interface {
			ResumeAfterClassificationRetry(context.Context, string, string, int64) (k12usecase.InboundPhotoBundle, bool, error)
		}); ok {
			resumed, changed, err := resumer.ResumeAfterClassificationRetry(ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID, bundle.Dispatch.Version)
			if err != nil {
				return false, err
			}
			if changed {
				bundle = resumed
			}
		}
	}
	if bundle.Dispatch.TerminalStatus == k12usecase.InboundPhotoTerminalFailed {
		if bundle.Dispatch.FailureKind == k12InboundPhotoCancelled {
			return true, nil
		}
		err := r.sendStatusNotice(ctx, bundle, "failed")
		return err == nil, err
	}
	if bundle.Dispatch.ReplyStatus == k12usecase.InboundPhotoReplyDelivered {
		return true, nil
	}
	if bundle.Dispatch.ProcessingStatus == k12usecase.InboundPhotoFinalArtifactReady {
		if bundle.Dispatch.ReplyStatus == k12usecase.InboundPhotoReplyReady &&
			strings.TrimSpace(bundle.Dispatch.DeliveryBatchID) == "" {
			if err := r.reachRestartCheckpoint(
				ctx, k12DingtalkPhotoRestartCheckpointBeforeDeliverySend, bundle, "",
			); err != nil {
				return false, err
			}
		}
		return r.advanceFinalReply(ctx, bundle)
	}
	switch bundle.Dispatch.ProcessingStatus {
	case k12usecase.InboundPhotoAdmitted:
		if err := r.reachRestartCheckpoint(
			ctx, k12DingtalkPhotoRestartCheckpointAdmissionCommitted, bundle, "",
		); err != nil {
			return false, err
		}
		return false, r.createAndBindImageTask(ctx, bundle)
	case k12usecase.InboundPhotoImageTaskSubmitted:
		return r.advanceImageTask(ctx, bundle)
	default:
		return false, fmt.Errorf("DingTalk inbound photo processing status is invalid")
	}
}

func (r *k12DingtalkPhotoInboundRuntime) createAndBindImageTask(
	ctx context.Context,
	bundle k12usecase.InboundPhotoBundle,
) error {
	var command k12DingtalkInboundPhotoCommand
	if err := json.Unmarshal([]byte(bundle.Receipt.CommandJSON), &command); err != nil {
		return fmt.Errorf("decode DingTalk inbound photo command: %w", err)
	}
	provider, model, exactRoute := normalizeK12DingtalkInboundPhotoRoute(
		command.Provider, command.Model,
	)
	if command.SchemaVersion != 2 || !exactRoute {
		return fmt.Errorf("DingTalk inbound photo frozen route is incomplete")
	}
	command.Provider = provider
	command.Model = model
	ready, err := r.imageTasks.PersistPageAsset(
		ctx, bundle.Receipt.OwnerScope, bundle.Receipt.AgentName, bundle.Asset.Bytes,
	)
	if err != nil {
		return err
	}
	view, _, err := r.imageTasks.Create(ctx, k12usecase.CreateImageTaskInput{
		OwnerScope: bundle.Receipt.OwnerScope, AgentName: bundle.Receipt.AgentName,
		LearnerID: bundle.Receipt.AgentName, SourceKind: k12.ImageTaskSourceIM,
		SourceRef:       "dingtalk-inbound:" + bundle.Receipt.ReceiptID,
		SourceSessionID: command.SourceSessionID,
		SourceAssetRefs: []string{ready.Metadata.PageAssetID},
		MessageIntent:   command.MessageIntent, AttemptGeneration: 1,
		RouteRequest: k12.ImageTaskRouteSnapshot{
			Provider: command.Provider, Model: command.Model, SelectionSource: "explicit",
			MessageLocale: command.MessageLocale,
		},
	})
	if err != nil {
		return err
	}
	if _, err := r.inbound.RecordImageTask(
		ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
		bundle.Dispatch.Version, view.Dispatch.DispatchID,
	); err != nil {
		return err
	}
	slog.Info("K12 DingTalk inbound photo image task submitted",
		"stage", "image_task_submitted",
		"agent_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.AgentName),
		"receipt_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.ReceiptID),
		"dispatch_ref", k12DingtalkPhotoRestartCheckpointValueDigest(view.Dispatch.DispatchID),
		"page_asset_ref", k12DingtalkPhotoRestartCheckpointValueDigest(ready.Metadata.PageAssetID),
		"provider", command.Provider,
		"model", command.Model,
	)
	// V88 已冻结 task identity 后才允许模型 worker 越过执行边界。
	r.imageTasks.StartAsync(bundle.Receipt.AgentName, view.Dispatch.DispatchID)
	// 通知独立于模型推进，发送失败不能撤销已持久接纳或阻止任务继续。
	if err := r.sendStatusNotice(ctx, bundle, "accepted"); err != nil {
		slog.Warn("K12 DingTalk photo acceptance notice failed", "receipt_id", bundle.Receipt.ReceiptID, "error", err)
	}
	return nil
}

func (r *k12DingtalkPhotoInboundRuntime) advanceImageTask(
	ctx context.Context,
	bundle k12usecase.InboundPhotoBundle,
) (bool, error) {
	view, err := r.imageTasks.Get(
		ctx, bundle.Receipt.AgentName, bundle.Dispatch.ImageTaskID,
	)
	if err != nil {
		return false, err
	}
	homeworkCompleted := view.HomeworkProjection != nil &&
		view.HomeworkProjection.Stage == k12.GradingStageCompleted
	if !homeworkCompleted && view.HomeworkProjection != nil {
		switch view.HomeworkProjection.Stage {
		case k12.GradingStageFailedRetryable, k12.GradingStageFailedTerminal:
			// 技术恢复可重新推进原子任务，通知不能把入站永久终止。
			return r.waitWithStatusNotice(ctx, bundle, "failed")
		case k12.GradingStageOutcomeUnknown:
			return r.waitWithStatusNotice(ctx, bundle, "outcome_unknown")
		}
	}
	if !homeworkCompleted && (view.ClassificationInvocationStatus == k12.ImageTaskInvocationOutcomeUnknown ||
		view.Dispatch.OutcomeUnknown()) {
		return r.waitWithStatusNotice(ctx, bundle, "outcome_unknown")
	}
	if view.ClassificationRetryPending {
		r.imageTasks.StartAsync(bundle.Receipt.AgentName, bundle.Dispatch.ImageTaskID)
		return false, nil
	}
	if view.Dispatch.Status == k12.ImageTaskStatusFailed && view.Dispatch.RetrySafe &&
		view.ClassificationInvocationStatus == k12.ImageTaskInvocationFailed {
		// 自动恢复资格由领域协调器决定。旧明确失败保留原收条以接续显式重试。
		return r.waitWithStatusNotice(ctx, bundle, "failed")
	}
	if view.Dispatch.Status == k12.ImageTaskStatusFailed &&
		!homeworkCompleted &&
		(!view.Dispatch.RetrySafe ||
			bundle.Dispatch.RoutingDecision != k12usecase.InboundPhotoRouteNewSubmission) {
		failureKind := strings.TrimSpace(view.Dispatch.FailureKind)
		if failureKind == "" {
			failureKind = "image_task_failed"
		}
		if err := r.sendStatusNotice(ctx, bundle, "failed"); err != nil {
			return false, err
		}
		_, err := r.inbound.FailTerminal(
			ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID, bundle.Dispatch.Version,
			k12usecase.InboundPhotoTerminalStageImageTask, failureKind,
		)
		return err == nil, err
	}
	if !homeworkCompleted && inboundPhotoAutomaticallyRetries(view, bundle.Dispatch.RoutingDecision) {
		retryStartedAt := time.Now()
		slog.Info("K12 DingTalk inbound photo image task retry started",
			"agent", bundle.Receipt.AgentName,
			"receipt_id", bundle.Receipt.ReceiptID,
			"dispatch_id", bundle.Dispatch.DispatchID,
			"image_task_id", bundle.Dispatch.ImageTaskID,
			"image_task_version", view.Dispatch.Version,
			"failure_kind", view.Dispatch.FailureKind,
		)
		retried, retryErr := r.imageTasks.Retry(
			ctx,
			bundle.Receipt.AgentName,
			bundle.Dispatch.ImageTaskID,
			view.Dispatch.Version,
		)
		if retryErr != nil {
			slog.Warn("K12 DingTalk inbound photo image task retry failed",
				"agent", bundle.Receipt.AgentName,
				"receipt_id", bundle.Receipt.ReceiptID,
				"dispatch_id", bundle.Dispatch.DispatchID,
				"image_task_id", bundle.Dispatch.ImageTaskID,
				"image_task_version", view.Dispatch.Version,
				"elapsed_ms", time.Since(retryStartedAt).Milliseconds(),
				"error_type", fmt.Sprintf("%T", retryErr),
				"error", retryErr,
			)
			return false, retryErr
		}
		gradingJobID := ""
		if retried.Homework != nil {
			gradingJobID = retried.Homework.GradingJobID
		}
		slog.Info("K12 DingTalk inbound photo image task retry completed",
			"agent", bundle.Receipt.AgentName,
			"receipt_id", bundle.Receipt.ReceiptID,
			"dispatch_id", bundle.Dispatch.DispatchID,
			"image_task_id", bundle.Dispatch.ImageTaskID,
			"image_task_status", retried.Dispatch.Status,
			"grading_job_id", gradingJobID,
			"elapsed_ms", time.Since(retryStartedAt).Milliseconds(),
		)
		return false, nil
	}
	practiceRoutingConfigured := r.practiceSets != nil || r.practiceReturns != nil
	if practiceRoutingConfigured && (r.practiceSets == nil || r.practiceReturns == nil) {
		return false, fmt.Errorf("DingTalk practice-return routing dependencies are incomplete")
	}
	if bundle.Dispatch.RoutingDecision == k12usecase.InboundPhotoRouteRegrade {
		if !practiceRoutingConfigured {
			return false, fmt.Errorf("DingTalk practice-return routing is unavailable")
		}
		return r.advancePracticeReturn(ctx, bundle, view, "")
	}
	if practiceRoutingConfigured &&
		bundle.Dispatch.RoutingDecision == k12usecase.InboundPhotoRouteAskedUser {
		// 已确定是作业的旧分类停点沿同一任务恢复，历史关联由共享批改处理。
		if view.Dispatch.TaskIntent == k12.ImageTaskIntentCompletedHomework {
			dispatch, err := r.inbound.ConfirmRouting(
				ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
				bundle.Dispatch.Version, k12usecase.InboundPhotoRouteNewSubmission,
			)
			if err != nil {
				return false, err
			}
			bundle.Dispatch = dispatch
		} else {
			if err := r.sendRoutingConfirmation(ctx, bundle); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	if bundle.Dispatch.RoutingDecision == k12usecase.InboundPhotoRoutePending &&
		view.Dispatch.TaskIntent == k12.ImageTaskIntentCompletedHomework {
		// 新图片不按练习候选分流，统一使用已经接纳的图片任务及判定回执。
		dispatch, err := r.inbound.RecordRoutingDecision(
			ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
			bundle.Dispatch.Version, k12usecase.InboundPhotoRouteNewSubmission,
		)
		if err != nil {
			return false, err
		}
		bundle.Dispatch = dispatch
	}
	switch view.Dispatch.Status {
	case k12.ImageTaskStatusFailed:
		// 子批改任务已完成时直接读取其最终产物，旧的父任务失败态不再触发重试。
		if !homeworkCompleted {
			return false, fmt.Errorf("DingTalk inbound photo image task failed")
		}
	case k12.ImageTaskStatusCancelled:
		var command k12DingtalkInboundPhotoCommand
		if decodeErr := json.Unmarshal([]byte(bundle.Receipt.CommandJSON), &command); decodeErr != nil {
			return false, fmt.Errorf("decode DingTalk inbound photo command: %w", decodeErr)
		}
		if command.StatusNoticeVersion == k12DingtalkSharedPhotoStatusNoticeVersion {
			_, terminalErr := r.inbound.FailTerminal(ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID, bundle.Dispatch.Version,
				k12usecase.InboundPhotoTerminalStageImageTask, k12InboundPhotoCancelled)
			return terminalErr == nil, terminalErr
		}
		return true, nil
	case k12.ImageTaskStatusAwaitingConfirmation:
		switch bundle.Dispatch.RoutingDecision {
		case k12usecase.InboundPhotoRoutePending:
			dispatch, err := r.requestRoutingConfirmation(ctx, bundle, nil)
			if err != nil {
				return false, err
			}
			bundle.Dispatch = dispatch
			if err := r.sendRoutingConfirmation(ctx, bundle); err != nil {
				return false, err
			}
			return true, nil
		case k12usecase.InboundPhotoRouteAskedUser:
			if err := r.sendRoutingConfirmation(ctx, bundle); err != nil {
				return false, err
			}
			return true, nil
		case k12usecase.InboundPhotoRouteNewSubmission:
			if _, err := r.imageTasks.Confirm(ctx, k12usecase.ConfirmImageTaskInput{
				AgentName:       bundle.Receipt.AgentName,
				DispatchID:      bundle.Dispatch.ImageTaskID,
				ExpectedVersion: view.Dispatch.Version,
				Intent:          k12.ImageTaskIntentCompletedHomework,
			}); err != nil {
				return false, err
			}
			r.imageTasks.StartAsync(bundle.Receipt.AgentName, bundle.Dispatch.ImageTaskID)
			return false, nil
		case k12usecase.InboundPhotoRouteRegrade:
			return false, fmt.Errorf("DingTalk practice-return routing is unavailable")
		}
	}
	if view.HomeworkProjection != nil && !homeworkCompleted {
		// 自动确认由共享 ImageTask worker 唯一推进；渠道只观察并接续自己的状态通知。
		if err := r.sendStatusNotice(ctx, bundle, "accepted"); err != nil {
			slog.Warn("K12 DingTalk photo acceptance notice failed", "receipt_id", bundle.Receipt.ReceiptID, "error", err)
		}
		return false, nil
	}
	result, err := r.imageTasks.Result(
		ctx, bundle.Receipt.AgentName, bundle.Dispatch.ImageTaskID,
	)
	if err != nil {
		return false, err
	}
	if result.Kind == "creative" && result.Creative != nil &&
		result.Creative.Status == k12.CreativeWorkIntakeUnreadable {
		// 无可靠正文也是内容终态，沿原接纳身份交付，不新建作品或重新派发识别。
		if bundle.Dispatch.RoutingDecision == k12usecase.InboundPhotoRoutePending {
			_, err := r.inbound.RecordRoutingDecision(ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
				bundle.Dispatch.Version, k12usecase.InboundPhotoRouteNewSubmission)
			return false, err
		}
		if bundle.Dispatch.RoutingDecision != k12usecase.InboundPhotoRouteNewSubmission || result.Creative.IntakeID == "" {
			return false, fmt.Errorf("DingTalk unreadable creative routing is unresolved")
		}
		_, err := r.inbound.RecordFinalArtifact(ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
			bundle.Dispatch.Version, result.Creative.IntakeID)
		return false, err
	}
	if result.Kind == "creative" && result.CreativeWork != nil {
		generation := result.CreativeWork.GenerationState.Latest
		if generation == nil || generation.Status != k12.WorkFeedbackSucceeded || generation.Feedback == nil {
			return false, fmt.Errorf("DingTalk creative feedback is incomplete")
		}
		if bundle.Dispatch.RoutingDecision == k12usecase.InboundPhotoRoutePending {
			_, err := r.inbound.RecordRoutingDecision(
				ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
				bundle.Dispatch.Version, k12usecase.InboundPhotoRouteNewSubmission,
			)
			return false, err
		}
		if bundle.Dispatch.RoutingDecision != k12usecase.InboundPhotoRouteNewSubmission {
			return false, fmt.Errorf("DingTalk creative routing is unresolved")
		}
		// 作品已有独立持久化点评，终稿身份使用该 generation；不要求批改专属批注图。
		_, err := r.inbound.RecordFinalArtifact(
			ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
			bundle.Dispatch.Version, generation.GenerationID,
		)
		return false, err
	}
	if result.FinalArtifact == nil {
		if view.Homework == nil || strings.TrimSpace(view.Homework.GradingJobID) == "" {
			r.imageTasks.StartAsync(bundle.Receipt.AgentName, bundle.Dispatch.ImageTaskID)
		}
		return false, nil
	}
	if bundle.Dispatch.RoutingDecision == k12usecase.InboundPhotoRoutePending {
		_, err = r.inbound.RecordRoutingDecision(
			ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
			bundle.Dispatch.Version, k12usecase.InboundPhotoRouteNewSubmission,
		)
		return false, err
	}
	if bundle.Dispatch.RoutingDecision != k12usecase.InboundPhotoRouteRegrade &&
		bundle.Dispatch.RoutingDecision != k12usecase.InboundPhotoRouteNewSubmission {
		return false, fmt.Errorf("DingTalk inbound photo routing is unresolved")
	}
	validated := bundle
	validated.Dispatch.FinalArtifactID = result.FinalArtifact.ArtifactID
	if _, _, err := r.openValidatedFinalArtifact(ctx, validated, k12usecase.EffectiveImageTaskHomeworkIntent(view.Dispatch)); err != nil {
		return false, err
	}
	if err := r.reachRestartCheckpoint(
		ctx, k12DingtalkPhotoRestartCheckpointGradingModelCompleted,
		bundle, result.FinalArtifact.ArtifactID,
	); err != nil {
		return false, err
	}
	_, err = r.inbound.RecordFinalArtifact(
		ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
		bundle.Dispatch.Version, result.FinalArtifact.ArtifactID,
	)
	if err != nil {
		return false, err
	}
	slog.Info("K12 DingTalk inbound photo final artifact ready",
		"stage", "final_artifact_ready",
		"agent_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.AgentName),
		"receipt_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.ReceiptID),
		"image_task_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Dispatch.ImageTaskID),
		"final_artifact_ref", k12DingtalkPhotoRestartCheckpointValueDigest(result.FinalArtifact.ArtifactID),
	)
	return false, nil
}

func (r *k12DingtalkPhotoInboundRuntime) resolvePracticeRoute(
	ctx context.Context,
	bundle k12usecase.InboundPhotoBundle,
	view k12usecase.ImageTaskView,
) (k12InboundPhotoPracticeRoute, error) {
	sets, err := r.practiceSets.ListPracticeSets(ctx, bundle.Receipt.AgentName)
	if err != nil {
		return k12InboundPhotoPracticeRoute{}, err
	}
	evidence := make([]string, 0, len(view.Dispatch.IntentEvidence)+1)
	evidence = append(evidence, view.Dispatch.MessageIntent)
	evidence = append(evidence, view.Dispatch.IntentEvidence...)
	return resolveK12InboundPhotoPracticeRoute(k12InboundPhotoPracticeRouteInput{
		Now: r.now(),
		ExplicitDecision: k12InboundPhotoExplicitRoutingDecision(
			view.Dispatch.MessageIntent,
		),
		RecognizedText: evidence,
	}, sets), nil
}

func (r *k12DingtalkPhotoInboundRuntime) requestRoutingConfirmation(
	ctx context.Context,
	bundle k12usecase.InboundPhotoBundle,
	candidates []k12usecase.InboundPhotoRoutingCandidate,
) (k12usecase.InboundPhotoDispatch, error) {
	if coordinator, ok := r.inbound.(k12InboundPhotoRoutingSnapshotCoordinator); ok {
		return coordinator.RequestRoutingConfirmationWithSnapshot(
			ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID, bundle.Dispatch.Version,
			k12usecase.InboundPhotoRoutingSnapshot{
				ReceiptID:  bundle.Receipt.ReceiptID,
				Stage:      k12usecase.InboundPhotoRoutingStageIntent,
				Candidates: append([]k12usecase.InboundPhotoRoutingCandidate(nil), candidates...),
			},
		)
	}
	return r.inbound.RequestRoutingConfirmation(
		ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID, bundle.Dispatch.Version,
	)
}

func (r *k12DingtalkPhotoInboundRuntime) advancePracticeReturn(
	ctx context.Context,
	bundle k12usecase.InboundPhotoBundle,
	view k12usecase.ImageTaskView,
	practiceSetID string,
) (bool, error) {
	state, err := r.practiceReturns.ResumePracticeReturn(
		ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
	)
	if errors.Is(err, records.ErrNotFound) {
		if strings.TrimSpace(practiceSetID) == "" {
			// 多候选确认后的复批必须消费持久化的选中卷号；只有旧的
			// 单候选协议没有快照时，才允许回退到实时练习集解析。
			if snapshotCoordinator, ok := r.inbound.(k12InboundPhotoRoutingSnapshotCoordinator); ok {
				snapshot, snapshotErr := snapshotCoordinator.GetRoutingSnapshot(
					ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
				)
				if snapshotErr == nil && snapshot.Stage == k12usecase.InboundPhotoRoutingStageCandidate {
					practiceSetID = strings.TrimSpace(snapshot.SelectedPracticeSetID)
					if practiceSetID == "" {
						return false, fmt.Errorf("DingTalk practice-return selected candidate is incomplete")
					}
				} else if snapshotErr != nil &&
					!errors.Is(snapshotErr, records.ErrNotFound) &&
					!errors.Is(snapshotErr, errK12InboundPhotoRoutingSnapshotUnavailable) {
					return false, snapshotErr
				}
			}
		}
		if strings.TrimSpace(practiceSetID) == "" {
			route, routeErr := r.resolvePracticeRoute(ctx, bundle, view)
			if routeErr != nil {
				return false, routeErr
			}
			if route.Decision != k12usecase.InboundPhotoRouteRegrade ||
				strings.TrimSpace(route.PracticeSetID) == "" {
				return false, fmt.Errorf("DingTalk practice-return binding is unresolved")
			}
			practiceSetID = route.PracticeSetID
		}
		questions := []k12usecase.RecognizedQuestion(nil)
		if view.HomeworkProjection != nil {
			questions = append(questions, view.HomeworkProjection.Questions...)
		}
		if len(view.Dispatch.SourceAssetRefs) != 1 ||
			strings.TrimSpace(view.Dispatch.SourceAssetRefs[0]) == "" {
			return false, fmt.Errorf("DingTalk practice-return source asset is invalid")
		}
		state, err = r.practiceReturns.AdvancePracticeReturn(
			ctx,
			k12InboundPhotoPracticeReturnInput{
				AgentName: bundle.Receipt.AgentName, ReceiptID: bundle.Receipt.ReceiptID,
				PracticeSetID: practiceSetID, AssetID: view.Dispatch.SourceAssetRefs[0],
				Questions: questions,
			},
		)
	}
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(state.PracticeSetID) == "" || strings.TrimSpace(state.ReturnID) == "" {
		return false, fmt.Errorf("DingTalk practice-return binding is incomplete")
	}
	if bundle.Dispatch.RoutingDecision == k12usecase.InboundPhotoRoutePending {
		dispatch, err := r.inbound.RecordRoutingDecision(
			ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
			bundle.Dispatch.Version, k12usecase.InboundPhotoRouteRegrade,
		)
		if err != nil {
			return false, err
		}
		bundle.Dispatch = dispatch
	}
	if strings.TrimSpace(state.FinalArtifactID) == "" {
		return false, nil
	}
	validated := bundle
	validated.Dispatch.FinalArtifactID = state.FinalArtifactID
	if _, _, err := r.openValidatedFinalArtifact(ctx, validated, k12.ImageTaskIntentCompletedHomework); err != nil {
		return false, err
	}
	if err := r.reachRestartCheckpoint(
		ctx, k12DingtalkPhotoRestartCheckpointGradingModelCompleted,
		bundle, state.FinalArtifactID,
	); err != nil {
		return false, err
	}
	_, err = r.inbound.RecordFinalArtifact(
		ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
		bundle.Dispatch.Version, state.FinalArtifactID,
	)
	return false, err
}

func inboundPhotoFrozenTarget(bundle k12usecase.InboundPhotoBundle) k12usecase.ResolvedDeliveryTarget {
	return k12usecase.ResolvedDeliveryTarget{
		BindingID: bundle.Receipt.BindingID,
		Target: k12.DeliveryTarget{
			Platform:   bundle.Receipt.Identity.Platform,
			InstanceID: bundle.Receipt.Identity.InstanceID,
			ChatID:     bundle.Receipt.Identity.ChatID,
		},
	}
}

func (r *k12DingtalkPhotoInboundRuntime) resolveInboundPhotoFrozenTarget(
	bundle k12usecase.InboundPhotoBundle,
) (k12usecase.ResolvedDeliveryTarget, error) {
	target := inboundPhotoFrozenTarget(bundle)
	if r.resolveInstanceID == nil {
		return target, nil
	}
	instanceID, err := r.resolveInstanceID(target.Target.Platform, target.Target.InstanceID)
	if err != nil {
		return k12usecase.ResolvedDeliveryTarget{}, fmt.Errorf("resolve inbound photo instance: %w", err)
	}
	target.Target.InstanceID = strings.TrimSpace(instanceID)
	if target.Target.InstanceID == "" {
		return k12usecase.ResolvedDeliveryTarget{}, fmt.Errorf("resolve inbound photo instance: stable instance ID is required")
	}
	return target, nil
}

func (r *k12DingtalkPhotoInboundRuntime) sendRoutingConfirmation(
	ctx context.Context,
	bundle k12usecase.InboundPhotoBundle,
) error {
	if r.replyBatches == nil {
		return fmt.Errorf("DingTalk photo routing confirmation delivery is unavailable")
	}
	content := k12PhotoRoutingConfirmationText
	if coordinator, ok := r.inbound.(k12InboundPhotoRoutingSnapshotCoordinator); ok {
		snapshot, snapshotErr := coordinator.GetRoutingSnapshot(
			ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
		)
		if snapshotErr != nil &&
			!errors.Is(snapshotErr, records.ErrNotFound) &&
			!errors.Is(snapshotErr, errK12InboundPhotoRoutingSnapshotUnavailable) {
			return snapshotErr
		}
		if snapshotErr == nil && snapshot.Stage == k12usecase.InboundPhotoRoutingStageCandidate {
			content = k12PhotoRoutingCandidateText(snapshot)
		}
	}
	target, err := r.resolveInboundPhotoFrozenTarget(bundle)
	if err != nil {
		return err
	}
	startedAt := time.Now()
	batch, _, err := r.replyBatches.PrepareAndSendMessageBatchForTargets(
		ctx, bundle.Receipt.AgentName, k12DingtalkPhotoRoutingObjectKind,
		bundle.Receipt.ReceiptID,
		k12usecase.DeliveryMessage{Content: content},
		[]k12usecase.ResolvedDeliveryTarget{target},
	)
	if err != nil {
		return err
	}
	slog.Info("K12 DingTalk inbound photo routing confirmation send result",
		"stage", "routing_confirmation_send_result",
		"agent_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.AgentName),
		"receipt_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.ReceiptID),
		"delivery_batch_ref", k12DingtalkPhotoRestartCheckpointValueDigest(batch.BatchID),
		"delivery_status", batch.Status,
		"elapsed_ms", time.Since(startedAt).Milliseconds(),
	)
	return nil
}

func validateInboundFinalArtifact(
	bundle k12usecase.InboundPhotoBundle,
	artifact k12.GradingFinalArtifact,
	asset k12.GradingFinalAnnotatedAsset,
) error {
	if artifact.AgentName != bundle.Receipt.AgentName ||
		artifact.ArtifactID != bundle.Dispatch.FinalArtifactID ||
		artifact.ArtifactDigest != k12.ComputeGradingFinalArtifactDigest(artifact) {
		return fmt.Errorf("DingTalk photo final artifact identity drifted")
	}
	if err := artifact.Validate(); err != nil {
		return fmt.Errorf("DingTalk photo final artifact is invalid: %w", err)
	}
	if !artifact.HasAnnotatedAsset() {
		return fmt.Errorf("DingTalk photo final artifact has no annotated asset")
	}
	if asset.OwnerScope != artifact.AnnotatedAssetOwnerScope ||
		asset.AssetID != artifact.AnnotatedAssetID || asset.MIME != artifact.AnnotatedMIME ||
		asset.Digest != artifact.AnnotatedDigest ||
		asset.OriginalSourceDigest != artifact.OriginalSourceDigest || len(asset.Data) == 0 {
		return fmt.Errorf("DingTalk photo annotated asset identity drifted")
	}
	annotatedSum := sha256.Sum256(asset.Data)
	if hex.EncodeToString(annotatedSum[:]) != asset.Digest {
		return fmt.Errorf("DingTalk photo annotated asset bytes drifted")
	}
	originalDigest := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(bundle.Asset.Digest)), "sha256:")
	if originalDigest == "" || originalDigest != asset.OriginalSourceDigest {
		return fmt.Errorf("DingTalk photo annotated asset source drifted")
	}
	return nil
}

func (r *k12DingtalkPhotoInboundRuntime) completeBoundReply(
	ctx context.Context,
	bundle k12usecase.InboundPhotoBundle,
) (bool, error) {
	target, err := r.resolveInboundPhotoFrozenTarget(bundle)
	if err != nil {
		return false, err
	}
	batch, _, queryErr := r.replies.Deliver(ctx, k12DingtalkPhotoReplyCommand{
		AgentName:       bundle.Receipt.AgentName,
		DeliveryBatchID: bundle.Dispatch.DeliveryBatchID,
	})
	if queryErr != nil && !errors.Is(queryErr, k12usecase.ErrDeliveryQueryUnavailable) {
		return false, queryErr
	}
	if batch.ObjectKind == k12DingtalkPhotoUnreadableKind {
		if err := validateK12UnreadableReplyBatch(batch, bundle, target); err != nil {
			return false, err
		}
	} else if batch.ObjectKind == "creative_work" && strings.HasSuffix(batch.ObjectID, ":"+k12.DeliveryProjectionVersionIMFinalPDFV1) {
		if err := k12.ValidateDeliveryProjectionTarget(batch, batch.Receipts); err != nil {
			return false, err
		}
		for _, receipt := range batch.Receipts {
			if receipt.BindingID != target.BindingID || receipt.Target != target.Target {
				return false, errors.New("creative bound reply target mismatch")
			}
		}
	} else if batch.ObjectKind == "creative_work" && len(batch.Receipts) == 1 {
		receipt := batch.Receipts[0]
		if strings.TrimSpace(batch.BatchID) == "" || receipt.PartKind != messagecontent.PartMarkdown ||
			receipt.PartOrdinal != 1 || strings.TrimSpace(receipt.DeliveryID) == "" ||
			receipt.BindingID != target.BindingID || receipt.Target != target.Target {
			return false, fmt.Errorf("DingTalk creative bound reply batch is invalid")
		}
	} else {
		imageMIME := ""
		if (len(batch.Receipts) == 1 || (len(batch.Receipts) == 2 && batch.Receipts[1].PartMIME == "application/pdf")) && r.imageTasks != nil {
			view, err := r.imageTasks.Get(ctx, bundle.Receipt.AgentName, bundle.Dispatch.ImageTaskID)
			if err != nil {
				return false, err
			}
			intent := k12usecase.EffectiveImageTaskHomeworkIntent(view.Dispatch)
			route := bundle.Dispatch.RoutingDecision
			if route == k12usecase.InboundPhotoRouteRegrade {
				intent = k12.ImageTaskIntentCompletedHomework
			}
			gradingPDF := len(batch.Receipts) == 2 && intent == k12.ImageTaskIntentCompletedHomework
			if (route != k12usecase.InboundPhotoRouteNewSubmission && route != k12usecase.InboundPhotoRouteRegrade) ||
				(intent != k12.ImageTaskIntentBlankWorksheet && !gradingPDF) {
				return false, fmt.Errorf("DingTalk photo bound reply batch is invalid")
			}
		} else if (len(batch.Receipts) == 2 || len(batch.Receipts) == 3) && strings.HasPrefix(batch.Receipts[1].PartMIME, "image/") {
			imageMIME = batch.Receipts[1].PartMIME
		} else {
			return false, fmt.Errorf("DingTalk photo bound reply batch is invalid")
		}
		if err := validateK12DingtalkPhotoReplyBatch(batch, target, imageMIME); err != nil {
			return false, err
		}
	}
	if queryErr != nil {
		if batch.Status != k12.DeliveryBatchOutcomeUnknown {
			return false, queryErr
		}
		for _, receipt := range batch.Receipts {
			if (receipt.Status == k12.DeliverySending || receipt.Status == k12.DeliveryOutcomeUnknown) &&
				strings.TrimSpace(receipt.ExternalMessageID) != "" {
				return false, queryErr
			}
		}
		// 没有可查询证据时仅退出当前 worker；持久化未知态留待后续恢复核对。
		slog.Warn("K12 DingTalk inbound photo worker waiting for delivery evidence",
			"agent_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.AgentName),
			"receipt_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.ReceiptID),
			"delivery_batch_ref", k12DingtalkPhotoRestartCheckpointValueDigest(batch.BatchID),
			"delivery_status", batch.Status,
		)
		return true, nil
	}
	if batch.Status == k12.DeliveryBatchFailed || batch.Status == k12.DeliveryBatchPartialFailed {
		failureKind := "delivery_batch_failed"
		if batch.Status == k12.DeliveryBatchPartialFailed {
			failureKind = "delivery_batch_partial_failed"
		}
		_, err := r.inbound.FailTerminal(
			ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID, bundle.Dispatch.Version,
			k12usecase.InboundPhotoTerminalStageDelivery, failureKind,
		)
		return err == nil, err
	}
	if batch.Status != k12.DeliveryBatchDelivered {
		return false, nil
	}
	return r.finishDeliveredPhotoReply(ctx, bundle, batch)
}

// 首次发送和重启回读共用同一收尾：只清理原提示，不再准备已送达的部件。
func (r *k12DingtalkPhotoInboundRuntime) finishDeliveredPhotoReply(
	ctx context.Context, bundle k12usecase.InboundPhotoBundle, batch k12.DeliveryBatch,
) (bool, error) {
	// 清理失败只重读已经送达的批次；不会再走模型或终稿发送路径。
	if err := r.recallAcceptedStatusNotice(ctx, bundle); err != nil {
		return false, err
	}
	completed, err := r.inbound.CompleteReply(
		ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID, bundle.Dispatch.Version,
	)
	if err != nil {
		return false, err
	}
	bundle.Dispatch = completed
	if err := r.reachRestartCheckpoint(
		ctx, k12DingtalkPhotoRestartCheckpointAfterDeliverySend, bundle, "",
	); err != nil {
		return false, err
	}
	// 已送达子回执的时间由首次终态写入；重启后的收尾和撤回提示不重置计时。
	var confirmedAt int64
	for _, part := range batch.Receipts {
		confirmedAt = max(confirmedAt, part.UpdatedAt)
	}
	slog.Info("K12 DingTalk inbound photo reply delivered",
		"stage", "reply_delivered",
		"agent_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.AgentName),
		"receipt_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.ReceiptID),
		"delivery_batch_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Dispatch.DeliveryBatchID),
		"delivery_status", batch.Status,
		"last_part_confirmed_unix", confirmedAt,
		"part_count", len(batch.Receipts),
	)
	return true, nil
}

func (r *k12DingtalkPhotoInboundRuntime) openValidatedFinalArtifact(
	ctx context.Context,
	bundle k12usecase.InboundPhotoBundle,
	intent k12.ImageTaskIntent,
) (k12.GradingFinalArtifact, k12.GradingFinalAnnotatedAsset, error) {
	if r.artifacts == nil {
		return k12.GradingFinalArtifact{}, k12.GradingFinalAnnotatedAsset{},
			fmt.Errorf("DingTalk photo final artifact reader is unavailable")
	}
	artifact, err := r.artifacts.GetGradingFinalArtifact(
		ctx, bundle.Receipt.AgentName, bundle.Dispatch.FinalArtifactID,
	)
	if err != nil {
		return k12.GradingFinalArtifact{}, k12.GradingFinalAnnotatedAsset{}, err
	}
	// 讲题报告可冻结真实原图；沿原产物身份读取，不为其制造批注资产。
	originalReport := !artifact.HasAnnotatedAsset() && artifact.ReportSnapshotJSON != ""
	if intent == k12.ImageTaskIntentBlankWorksheet || originalReport {
		if artifact.AgentName != bundle.Receipt.AgentName ||
			artifact.ArtifactID != bundle.Dispatch.FinalArtifactID ||
			artifact.ArtifactDigest != k12.ComputeGradingFinalArtifactDigest(artifact) {
			return k12.GradingFinalArtifact{}, k12.GradingFinalAnnotatedAsset{},
				fmt.Errorf("DingTalk photo final artifact identity drifted")
		}
		if err := artifact.Validate(); err != nil {
			return k12.GradingFinalArtifact{}, k12.GradingFinalAnnotatedAsset{}, err
		}
		if originalReport {
			if _, err := k12usecase.GradingTeachingReportOriginalImage(artifact, k12usecase.DeliveryAttachment{
				MIME: bundle.Asset.MIME, Data: bundle.Asset.Bytes,
			}); err != nil {
				return k12.GradingFinalArtifact{}, k12.GradingFinalAnnotatedAsset{}, err
			}
		}
		return artifact, k12.GradingFinalAnnotatedAsset{}, nil
	}
	asset, err := r.artifacts.OpenGradingFinalAnnotatedAsset(
		ctx, bundle.Receipt.AgentName, bundle.Dispatch.FinalArtifactID,
	)
	if err != nil {
		return k12.GradingFinalArtifact{}, k12.GradingFinalAnnotatedAsset{}, err
	}
	if err := validateInboundFinalArtifact(bundle, artifact, asset); err != nil {
		return k12.GradingFinalArtifact{}, k12.GradingFinalAnnotatedAsset{}, err
	}
	return artifact, asset, nil
}

func (r *k12DingtalkPhotoInboundRuntime) advanceFinalReply(
	ctx context.Context,
	bundle k12usecase.InboundPhotoBundle,
) (bool, error) {
	if r.inbound == nil || r.replies == nil || r.replyBatches == nil {
		return false, fmt.Errorf("DingTalk photo final reply runtime is unavailable")
	}
	// V88 已绑定批次后只允许读冻结批次并查询回执，不再打开 V89 字节。
	if strings.TrimSpace(bundle.Dispatch.DeliveryBatchID) != "" {
		return r.completeBoundReply(ctx, bundle)
	}
	if bundle.Receipt.Identity.PageIndex > 0 {
		ready, err := r.earlierPhotoPagesSettled(ctx, bundle)
		if err != nil || !ready {
			return false, err
		}
	}
	taskIntent := k12.ImageTaskIntent("")
	if r.imageTasks != nil {
		view, err := r.imageTasks.Get(ctx, bundle.Receipt.AgentName, bundle.Dispatch.ImageTaskID)
		if err != nil {
			return false, err
		}
		taskIntent = k12usecase.EffectiveImageTaskHomeworkIntent(view.Dispatch)
		if view.Creative != nil {
			result, err := r.imageTasks.Result(ctx, bundle.Receipt.AgentName, bundle.Dispatch.ImageTaskID)
			if err != nil {
				return false, err
			}
			if result.Creative != nil && result.Creative.Status == k12.CreativeWorkIntakeUnreadable {
				return r.advanceUnreadableCreativeFinalReply(ctx, bundle, result)
			}
			return r.advanceCreativeFinalReply(ctx, bundle, result)
		}
	}
	if bundle.Dispatch.RoutingDecision == k12usecase.InboundPhotoRouteRegrade {
		taskIntent = k12.ImageTaskIntentCompletedHomework
	}
	// 已冻结的实际计划先接续，不能因升级后重新读取媒体失败而阻断旧回执。
	if reader, ok := r.replyBatches.(interface {
		GetK12FinalReplyBatch(context.Context, string, string, string) (k12.DeliveryBatch, error)
	}); ok {
		meta, readErr := r.artifacts.GetGradingFinalArtifact(ctx, bundle.Receipt.AgentName, bundle.Dispatch.FinalArtifactID)
		if readErr != nil {
			return false, readErr
		}
		identity := k12DingtalkPhotoReplyCommand{InboundReceiptID: bundle.Receipt.ReceiptID, FinalArtifactID: meta.ArtifactID, FinalArtifactDigest: meta.ArtifactDigest}
		batch, lookupErr := reader.GetK12FinalReplyBatch(ctx, bundle.Receipt.AgentName, k12DingtalkPhotoReplyObjectKind, k12DingtalkPhotoReplyObjectID(identity))
		if lookupErr == nil && !k12usecase.K12FinalReplyNeedsFallback(batch) {
			bound, bindErr := r.inbound.BindReplyBatch(ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID, bundle.Dispatch.Version, batch.BatchID)
			if bindErr != nil {
				return false, bindErr
			}
			bundle.Dispatch = bound
			return r.completeBoundReply(ctx, bundle)
		}
		if lookupErr != nil && !errors.Is(lookupErr, records.ErrNotFound) {
			return false, lookupErr
		}
	}
	artifact, asset, err := r.openValidatedFinalArtifact(ctx, bundle, taskIntent)
	if err != nil {
		return false, err
	}
	target, err := r.resolveInboundPhotoFrozenTarget(bundle)
	if err != nil {
		return false, err
	}
	command := k12DingtalkPhotoReplyCommand{
		AgentName:           bundle.Receipt.AgentName,
		InboundReceiptID:    bundle.Receipt.ReceiptID,
		FinalArtifactID:     artifact.ArtifactID,
		FinalArtifactDigest: artifact.ArtifactDigest,
		Target:              target,
		TaskIntent:          taskIntent,
		Message: k12usecase.DeliveryMessage{
			Content: artifact.CanonicalMarkdown,
		},
	}
	identities := []k12usecase.DeliveryAttachmentIdentity(nil)
	imageMIME := ""
	if taskIntent != k12.ImageTaskIntentBlankWorksheet {
		image := k12usecase.DeliveryAttachment{
			Name: correctedPhotoFilename(asset.MIME), MIME: asset.MIME,
			Data: append([]byte(nil), asset.Data...),
		}
		if !artifact.HasAnnotatedAsset() && artifact.ReportSnapshotJSON != "" {
			image, err = k12usecase.GradingTeachingReportOriginalImage(artifact, k12usecase.DeliveryAttachment{
				MIME: bundle.Asset.MIME, Data: bundle.Asset.Bytes,
			})
			if err != nil {
				return false, err
			}
		}
		command.Message.Attachments = []k12usecase.DeliveryAttachment{image}
		imageMIME = image.MIME
		identities = []k12usecase.DeliveryAttachmentIdentity{{
			Name:          command.Message.Attachments[0].Name,
			MIME:          image.MIME,
			ContentDigest: fmt.Sprintf("sha256:%x", sha256.Sum256(image.Data)),
		}}
	}
	objectID := k12DingtalkPhotoReplyObjectID(command)
	existing, lookupErr := r.replyBatches.GetDeliveryBatchForMessageIdentity(
		ctx, command.AgentName, k12DingtalkPhotoReplyObjectKind, objectID,
		artifact.CanonicalMarkdown, identities,
	)
	if lookupErr == nil {
		if err := validateK12DingtalkPhotoReplyBatch(existing, target, imageMIME); err != nil {
			return false, err
		}
		bound, err := r.inbound.BindReplyBatch(
			ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
			bundle.Dispatch.Version, existing.BatchID,
		)
		if err != nil {
			return false, err
		}
		bundle.Dispatch = bound
		slog.Info("K12 DingTalk inbound photo delivery batch bound",
			"stage", "delivery_batch_bound",
			"agent_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.AgentName),
			"receipt_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.ReceiptID),
			"final_artifact_ref", k12DingtalkPhotoRestartCheckpointValueDigest(artifact.ArtifactID),
			"delivery_batch_ref", k12DingtalkPhotoRestartCheckpointValueDigest(existing.BatchID),
			"delivery_status", existing.Status,
			"reused", true,
		)
		return r.completeBoundReply(ctx, bundle)
	}
	if !errors.Is(lookupErr, records.ErrNotFound) {
		return false, lookupErr
	}
	command.Message.Content = k12DingtalkHomeworkNumberedContent(artifact.CanonicalMarkdown, bundle.Dispatch.ImageTaskID)
	// 旧内容先查，保留升级前尚未绑定的批次；新内容也须先查，避免崩溃窗口重复外发。
	if command.Message.Content != artifact.CanonicalMarkdown {
		existing, lookupErr = r.replyBatches.GetDeliveryBatchForMessageIdentity(
			ctx, command.AgentName, k12DingtalkPhotoReplyObjectKind, objectID, command.Message.Content, identities,
		)
		if lookupErr == nil {
			if err := validateK12DingtalkPhotoReplyBatch(existing, target, imageMIME); err != nil {
				return false, err
			}
			bound, err := r.inbound.BindReplyBatch(ctx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID, bundle.Dispatch.Version, existing.BatchID)
			if err != nil {
				return false, err
			}
			bundle.Dispatch = bound
			return r.completeBoundReply(ctx, bundle)
		}
		if !errors.Is(lookupErr, records.ErrNotFound) {
			return false, lookupErr
		}
	}
	deliveryStartedAt := time.Now()
	batch, _, deliverErr := r.replies.Deliver(ctx, command)
	if strings.TrimSpace(batch.BatchID) != "" {
		persistCtx := context.WithoutCancel(ctx)
		bound, bindErr := r.inbound.BindReplyBatch(
			persistCtx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
			bundle.Dispatch.Version, batch.BatchID,
		)
		if bindErr != nil {
			return false, errors.Join(deliverErr, bindErr)
		}
		bundle.Dispatch = bound
		slog.Info("K12 DingTalk inbound photo delivery batch bound",
			"stage", "delivery_batch_bound",
			"agent_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.AgentName),
			"receipt_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.ReceiptID),
			"final_artifact_ref", k12DingtalkPhotoRestartCheckpointValueDigest(artifact.ArtifactID),
			"delivery_batch_ref", k12DingtalkPhotoRestartCheckpointValueDigest(batch.BatchID),
			"delivery_status", batch.Status,
			"reused", false,
			"elapsed_ms", time.Since(deliveryStartedAt).Milliseconds(),
			"send_error", deliverErr != nil,
		)
	}
	if deliverErr != nil {
		return false, deliverErr
	}
	if bundle.Dispatch.DeliveryBatchID == "" {
		return false, fmt.Errorf("DingTalk photo reply returned no durable batch identity")
	}
	if batch.Status != k12.DeliveryBatchDelivered {
		return false, nil
	}
	return r.finishDeliveredPhotoReply(ctx, bundle, batch)
}

// 各页可以独立识题，正常终稿按页序发送。已明确停放的前页不会阻断后页。
func (r *k12DingtalkPhotoInboundRuntime) earlierPhotoPagesSettled(ctx context.Context, bundle k12usecase.InboundPhotoBundle) (bool, error) {
	reader, ok := r.inbound.(interface {
		PendingEarlierPages(context.Context, k12usecase.InboundPhotoIdentity) ([]k12usecase.InboundPhotoDispatch, error)
	})
	if !ok {
		return false, errors.New("DingTalk photo page order is unavailable")
	}
	pages, err := reader.PendingEarlierPages(ctx, bundle.Receipt.Identity)
	if err != nil {
		return false, err
	}
	for _, page := range pages {
		if page.DeliveryBatchID != "" {
			// 排序只读本地回执，不代表另一页查询平台、重发或完成其入站。
			batches, ok := r.replyBatches.(interface {
				GetDeliveryBatch(context.Context, string, string) (k12.DeliveryBatch, error)
			})
			if !ok {
				return false, errors.New("DingTalk photo delivery receipt is unavailable")
			}
			batch, err := batches.GetDeliveryBatch(ctx, bundle.Receipt.AgentName, page.DeliveryBatchID)
			if err != nil {
				return false, err
			}
			switch batch.Status {
			case k12.DeliveryBatchDelivered, k12.DeliveryBatchFailed, k12.DeliveryBatchPartialFailed, k12.DeliveryBatchOutcomeUnknown:
				continue
			default:
				return false, nil
			}
		}
		if page.ConfirmationStatus == k12usecase.InboundPhotoConfirmationWaiting {
			continue
		}
		if page.ImageTaskID == "" || page.ProcessingStatus == k12usecase.InboundPhotoFinalArtifactReady {
			return false, nil
		}
		if r.imageTasks == nil {
			return false, errors.New("DingTalk image task reader is unavailable")
		}
		view, err := r.imageTasks.Get(ctx, bundle.Receipt.AgentName, page.ImageTaskID)
		if err != nil {
			return false, err
		}
		if !inboundPhotoPageParked(view, page.RoutingDecision) {
			return false, nil
		}
	}
	return true, nil
}

func inboundPhotoAutomaticallyRetries(view k12usecase.ImageTaskView, route k12usecase.InboundPhotoRoutingDecision) bool {
	return view.Dispatch.Status == k12.ImageTaskStatusFailed &&
		view.Dispatch.RetrySafe && route == k12usecase.InboundPhotoRouteNewSubmission
}

func inboundPhotoPageParked(view k12usecase.ImageTaskView, route k12usecase.InboundPhotoRoutingDecision) bool {
	if view.HomeworkProjection != nil {
		switch view.HomeworkProjection.Stage {
		case k12.GradingStageCompleted:
			return false
		case k12.GradingStageFailedRetryable, k12.GradingStageFailedTerminal, k12.GradingStageOutcomeUnknown, k12.GradingStageCancelled:
			return true
		}
	}
	// 结果未知的分类或派发先停放，只有 worker 真会自动重试的前页才继续占用顺序。
	if view.ClassificationInvocationStatus == k12.ImageTaskInvocationOutcomeUnknown || view.Dispatch.OutcomeUnknown() {
		return true
	}
	if inboundPhotoAutomaticallyRetries(view, route) {
		return false
	}
	switch view.Dispatch.Status {
	case k12.ImageTaskStatusAwaitingConfirmation, k12.ImageTaskStatusCancelled, k12.ImageTaskStatusFailed:
		return true
	}
	return view.CreativeFeedback == "feedback_failed" || view.CreativeFeedback == "feedback_outcome_unknown" ||
		(view.Creative != nil && view.Creative.Status == k12.CreativeWorkIntakeAwaitingConfirmation)
}

func validateK12UnreadableReplyBatch(batch k12.DeliveryBatch, bundle k12usecase.InboundPhotoBundle, target k12usecase.ResolvedDeliveryTarget) error {
	if batch.BatchID == "" || batch.AgentName != bundle.Receipt.AgentName || batch.ObjectKind != k12DingtalkPhotoUnreadableKind ||
		batch.ObjectID != bundle.Receipt.ReceiptID+":"+bundle.Dispatch.FinalArtifactID || len(batch.Receipts) != 1 {
		return fmt.Errorf("DingTalk unreadable result batch identity mismatch")
	}
	receipt := batch.Receipts[0]
	if receipt.DeliveryID == "" || receipt.PartKind != messagecontent.PartMarkdown || receipt.PartOrdinal != 1 ||
		receipt.BindingID != target.BindingID || receipt.Target != target.Target {
		return fmt.Errorf("DingTalk unreadable result receipt identity mismatch")
	}
	return nil
}

func (r *k12DingtalkPhotoInboundRuntime) advanceUnreadableCreativeFinalReply(ctx context.Context, bundle k12usecase.InboundPhotoBundle, result k12usecase.ImageTaskResult) (bool, error) {
	intake := result.Creative
	if result.Kind != "creative" || intake == nil || intake.Status != k12.CreativeWorkIntakeUnreadable ||
		intake.IntakeID != bundle.Dispatch.FinalArtifactID || intake.AgentName != bundle.Receipt.AgentName ||
		intake.DispatchID != bundle.Dispatch.ImageTaskID || result.Dispatch.DispatchID != bundle.Dispatch.ImageTaskID {
		return false, fmt.Errorf("DingTalk unreadable result identity mismatch")
	}
	reply, err := k12CreativeWorkReply(result)
	if err != nil {
		return false, err
	}
	target, err := r.resolveInboundPhotoFrozenTarget(bundle)
	if err != nil {
		return false, err
	}
	objectID := bundle.Receipt.ReceiptID + ":" + intake.IntakeID
	batch, lookupErr := r.replyBatches.GetDeliveryBatchForMessageIdentity(ctx, bundle.Receipt.AgentName,
		k12DingtalkPhotoUnreadableKind, objectID, reply.Content, nil)
	var deliveryErr error
	if errors.Is(lookupErr, records.ErrNotFound) {
		batch, _, deliveryErr = r.replyBatches.PrepareAndSendMessageBatchForTargets(ctx, bundle.Receipt.AgentName,
			k12DingtalkPhotoUnreadableKind, objectID, k12usecase.DeliveryMessage{Content: reply.Content},
			[]k12usecase.ResolvedDeliveryTarget{target})
	} else if lookupErr != nil {
		return false, lookupErr
	} else {
		if err := validateK12UnreadableReplyBatch(batch, bundle, target); err != nil {
			return false, err
		}
		if len(batch.Receipts) == 1 && batch.Receipts[0].Status == k12.DeliveryPending {
			port, ok := r.replyBatches.(k12DingtalkPhotoStatusBatchPort)
			if !ok {
				return false, fmt.Errorf("DingTalk unreadable result pending recovery is unavailable")
			}
			batch, deliveryErr = port.ResumePendingDeliveryBatch(ctx, bundle.Receipt.AgentName, batch.BatchID)
		}
	}
	if err := validateK12UnreadableReplyBatch(batch, bundle, target); err != nil {
		return false, errors.Join(deliveryErr, err)
	}
	// 发送回执已取得后先冻结批次；后续恢复只查询该批次，不重发内容结果。
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	bound, err := r.inbound.BindReplyBatch(persistCtx, bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
		bundle.Dispatch.Version, batch.BatchID)
	if err != nil {
		return false, errors.Join(deliveryErr, err)
	}
	if deliveryErr != nil {
		return false, deliveryErr
	}
	bundle.Dispatch = bound
	return r.completeBoundReply(ctx, bundle)
}

type k12InboundPhotoCreativeFeedbackReader interface {
	GetWorkFeedbackGeneration(context.Context, string, string) (k12.WorkFeedbackGeneration, error)
	GetLatestWorkFeedbackInvocation(context.Context, string, string, string) (k12.ImageTaskInvocation, error)
}

// frozenCreativeReplyResult 只为原入站恢复其冻结代次，不改变作品当前点评。
func (r *k12DingtalkPhotoInboundRuntime) frozenCreativeReplyResult(
	ctx context.Context, bundle k12usecase.InboundPhotoBundle, result k12usecase.ImageTaskResult,
) (k12usecase.ImageTaskResult, error) {
	work := *result.CreativeWork
	if latest := work.GenerationState.Latest; latest != nil && latest.GenerationID == bundle.Dispatch.FinalArtifactID {
		return result, nil
	}
	reader, ok := r.artifacts.(k12InboundPhotoCreativeFeedbackReader)
	if !ok {
		return result, fmt.Errorf("DingTalk frozen creative feedback reader is unavailable")
	}
	generation, err := reader.GetWorkFeedbackGeneration(ctx, bundle.Receipt.AgentName, bundle.Dispatch.FinalArtifactID)
	if err != nil {
		return result, err
	}
	initial := work.GenerationState.Initial
	if generation.GenerationID != bundle.Dispatch.FinalArtifactID || generation.AgentName != bundle.Receipt.AgentName ||
		generation.WorkID != work.Record.RecordID || generation.Status != k12.WorkFeedbackSucceeded || generation.Feedback == nil ||
		initial == nil || initial.AgentName != generation.AgentName || initial.WorkID != generation.WorkID || generation.Source != initial.Source {
		return result, fmt.Errorf("DingTalk frozen creative feedback identity mismatch")
	}
	work.GenerationState.Latest, work.GenerationState.Current = &generation, &generation
	work.Fields.WorkType, work.Fields.DisplayName, work.Fields.WorkTitle = generation.Source.WorkType, generation.Source.DisplayName, generation.Source.WorkTitle
	work.Fields.Versions = append([]k12.CreativeWorkVersion(nil), work.Fields.Versions...)
	if len(work.Fields.Versions) > 0 {
		last := &work.Fields.Versions[len(work.Fields.Versions)-1]
		last.StructuredFeedback, last.Feedback = generation.Feedback, generation.Feedback.ProjectionMarkdown
		last.FeedbackSource, last.FeedbackSkill = generation.Feedback.SourceSnapshot.Source, generation.Feedback.SourceSnapshot.MethodRef
	}
	result.CreativeWork = &work
	// 当前结果可能携带新代次回执；只保留同图的识别回执，再读取原代次的实际调用。
	receipts := make([]k12usecase.ImageTaskOperationReceipt, 0, len(result.OperationReceipts))
	for _, receipt := range result.OperationReceipts {
		if receipt.Operation != string(k12.ImageTaskOperationWorkFeedback) {
			receipts = append(receipts, receipt)
		}
	}
	key := "work:" + generation.WorkID + ":version:" + generation.GenerationID + ":feedback"
	invocation, err := reader.GetLatestWorkFeedbackInvocation(ctx, generation.AgentName, generation.WorkID, key)
	if err != nil && !errors.Is(err, k12storage.ErrImageTaskNotFound) {
		return result, err
	}
	if err == nil {
		if invocation.AgentName != generation.AgentName || invocation.WorkRecordID != generation.WorkID || invocation.OperationKey != key ||
			invocation.Operation != k12.ImageTaskOperationWorkFeedback || invocation.Status != k12.ImageTaskInvocationSucceeded ||
			invocation.InvocationID == "" || invocation.ResultDigest == "" {
			return result, fmt.Errorf("DingTalk frozen creative feedback invocation mismatch")
		}
		receipts = append(receipts, k12usecase.ImageTaskOperationReceipt{
			InvocationID: invocation.InvocationID, Operation: string(invocation.Operation),
			ExecutionKind: string(k12.GradingExecutionProvider), CanonicalInputDigest: result.Dispatch.SourceDigest,
			Provider: invocation.RouteSnapshot.Provider, Model: invocation.RouteSnapshot.Model,
			Status: string(invocation.Status), Attempt: invocation.Attempt, ResultDigest: invocation.ResultDigest,
		})
	}
	result.OperationReceipts = receipts
	return result, nil
}

func (r *k12DingtalkPhotoInboundRuntime) advanceCreativeFinalReply(
	ctx context.Context,
	bundle k12usecase.InboundPhotoBundle,
	result k12usecase.ImageTaskResult,
) (bool, error) {
	if result.Kind != "creative" || result.CreativeWork == nil || result.CreativeWork.Record == nil ||
		result.CreativeWork.Record.AgentName != bundle.Receipt.AgentName {
		return false, fmt.Errorf("DingTalk creative work identity is incomplete")
	}
	result, err := r.frozenCreativeReplyResult(ctx, bundle, result)
	if err != nil {
		return false, err
	}
	generation := result.CreativeWork.GenerationState.Latest
	if generation == nil || generation.Status != k12.WorkFeedbackSucceeded || generation.Feedback == nil ||
		generation.GenerationID != bundle.Dispatch.FinalArtifactID {
		return false, fmt.Errorf("DingTalk creative feedback identity drifted")
	}
	reply, err := k12CreativeWorkReply(result)
	if err != nil {
		return false, err
	}
	content := reply.Content
	if reply.MessageContent != nil {
		content = reply.MessageContent.Markdown
	}
	target, err := r.resolveInboundPhotoFrozenTarget(bundle)
	if err != nil {
		return false, err
	}
	message := k12usecase.DeliveryMessage{Content: content}
	// 发送与绑定之间发生重启时只绑定既有作品批次，不再次跨越发送边界。
	batch, lookupErr := r.replyBatches.GetDeliveryBatchForMessageIdentity(
		ctx, bundle.Receipt.AgentName, "creative_work", result.CreativeWork.Record.RecordID,
		content, nil,
	)
	if lookupErr != nil && !errors.Is(lookupErr, records.ErrNotFound) {
		return false, lookupErr
	}
	legacyBatch := false
	if errors.Is(lookupErr, records.ErrNotFound) {
		// 旧图文批次尚未绑定时仍只接续原回执，不因正文身份改变再次发送。
		batch, lookupErr = r.replyBatches.GetDeliveryBatchForMessageIdentity(
			ctx, bundle.Receipt.AgentName, "creative_work", result.CreativeWork.Record.RecordID,
			content, []k12usecase.DeliveryAttachmentIdentity{{
				Name: bundle.Asset.Name, MIME: bundle.Asset.MIME, ContentDigest: bundle.Asset.Digest,
			}},
		)
		if lookupErr != nil && !errors.Is(lookupErr, records.ErrNotFound) {
			return false, lookupErr
		}
		legacyBatch = lookupErr == nil
	}
	var deliverErr error
	if errors.Is(lookupErr, records.ErrNotFound) {
		deliveryCtx := k12usecase.WithCreativeWorkResultDeliveryDisclosure(ctx, *result.CreativeWork, result, content)
		if finalReplies, ok := r.replyBatches.(interface {
			PrepareAndSendCreativeFinalReply(context.Context, k12usecase.CreativeWorkView, k12usecase.DeliveryMessage, []k12usecase.ResolvedDeliveryTarget, string) (k12.DeliveryBatch, bool, error)
		}); ok {
			batch, _, deliverErr = finalReplies.PrepareAndSendCreativeFinalReply(deliveryCtx, *result.CreativeWork, message, []k12usecase.ResolvedDeliveryTarget{target}, result.Dispatch.OperationRouteRequest.MessageLocale)
		} else {
			batch, _, deliverErr = r.replyBatches.PrepareAndSendMessageBatchForTargets(deliveryCtx, bundle.Receipt.AgentName, "creative_work", result.CreativeWork.Record.RecordID, message, []k12usecase.ResolvedDeliveryTarget{target})
		}
	}
	if strings.TrimSpace(batch.BatchID) == "" {
		return false, errors.Join(deliverErr, fmt.Errorf("DingTalk creative reply returned no durable batch identity"))
	}
	if legacyBatch {
		if err := validateK12DingtalkPhotoReplyBatch(batch, target, bundle.Asset.MIME); err != nil {
			return false, errors.Join(deliverErr, err)
		}
	} else if strings.HasSuffix(batch.ObjectID, ":"+k12.DeliveryProjectionVersionIMFinalPDFV1) {
		if err := k12.ValidateDeliveryProjectionTarget(batch, batch.Receipts); err != nil {
			return false, errors.Join(deliverErr, err)
		}
		for _, receipt := range batch.Receipts {
			if receipt.BindingID != target.BindingID || receipt.Target != target.Target {
				return false, errors.New("creative final reply target mismatch")
			}
		}
	} else if len(batch.Receipts) != 1 || batch.Receipts[0].PartKind != messagecontent.PartMarkdown ||
		batch.Receipts[0].PartOrdinal != 1 || strings.TrimSpace(batch.Receipts[0].DeliveryID) == "" ||
		batch.Receipts[0].BindingID != target.BindingID || batch.Receipts[0].Target != target.Target {
		return false, errors.Join(deliverErr, fmt.Errorf("DingTalk creative reply batch is incomplete"))
	}
	bound, bindErr := r.inbound.BindReplyBatch(
		context.WithoutCancel(ctx), bundle.Receipt.AgentName, bundle.Receipt.ReceiptID,
		bundle.Dispatch.Version, batch.BatchID,
	)
	if bindErr != nil {
		return false, errors.Join(deliverErr, bindErr)
	}
	bundle.Dispatch = bound
	slog.Info("K12 DingTalk creative reply delivery batch bound",
		"agent_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.AgentName),
		"receipt_ref", k12DingtalkPhotoRestartCheckpointValueDigest(bundle.Receipt.ReceiptID),
		"work_ref", k12DingtalkPhotoRestartCheckpointValueDigest(result.CreativeWork.Record.RecordID),
		"delivery_batch_ref", k12DingtalkPhotoRestartCheckpointValueDigest(batch.BatchID),
		"delivery_status", batch.Status,
	)
	if deliverErr != nil {
		return false, deliverErr
	}
	return r.completeBoundReply(ctx, bundle)
}

// k12DingtalkHomeworkNumberedContent 将稳定作业身份冻结进新投递正文，标签沿用正文语言。
func k12DingtalkHomeworkNumberedContent(content, dispatchID string) string {
	if strings.TrimSpace(dispatchID) == "" {
		return content
	}
	label := "Homework ID: "
	if strings.ContainsFunc(content, func(r rune) bool { return unicode.Is(unicode.Han, r) }) {
		label = "作业编号："
	}
	return strings.TrimSpace(content) + "\n\n" + label + "HW-" + dispatchID
}

func (r *k12DingtalkPhotoInboundRuntime) reachRestartCheckpoint(
	ctx context.Context,
	stage k12DingtalkPhotoRestartCheckpointStage,
	bundle k12usecase.InboundPhotoBundle,
	finalArtifactID string,
) error {
	if r == nil || r.restartCheckpoint == nil {
		return nil
	}
	return r.restartCheckpoint.Reach(ctx, k12DingtalkPhotoRestartCheckpoint{
		Stage: stage, Bundle: bundle, FinalArtifactID: strings.TrimSpace(finalArtifactID),
	})
}

// 下列方法让文字确认入口与旧同步入口消费同一个运行时门面。
func (r *k12DingtalkPhotoInboundRuntime) PersistPageAsset(
	ctx context.Context, ownerScope, agentName string, data []byte,
) (k12usecase.ReadyPageAsset, error) {
	return r.imageTasks.PersistPageAsset(ctx, ownerScope, agentName, data)
}

func (r *k12DingtalkPhotoInboundRuntime) Create(
	ctx context.Context, input k12usecase.CreateImageTaskInput,
) (k12usecase.ImageTaskView, bool, error) {
	return r.imageTasks.Create(ctx, input)
}

func (r *k12DingtalkPhotoInboundRuntime) StartAsync(agentName, dispatchID string) bool {
	return r.imageTasks.StartAsync(agentName, dispatchID)
}

// AllowIMCompletedHomeworkGrading 校验入站身份；只有已经绑定旧复批的任务继续原管道。
func (r *k12DingtalkPhotoInboundRuntime) AllowIMCompletedHomeworkGrading(
	ctx context.Context,
	dispatch k12.ImageTaskDispatch,
) (bool, error) {
	if r == nil || r.inbound == nil {
		return false, fmt.Errorf("DingTalk inbound photo routing gate is unavailable")
	}
	if dispatch.SourceKind != k12.ImageTaskSourceIM ||
		dispatch.TaskIntent != k12.ImageTaskIntentCompletedHomework {
		return false, fmt.Errorf("DingTalk inbound photo routing gate received an invalid task")
	}
	const sourcePrefix = "dingtalk-inbound:"
	if !strings.HasPrefix(dispatch.SourceRef, sourcePrefix) {
		return false, fmt.Errorf("DingTalk inbound photo routing identity is invalid")
	}
	receiptID := strings.TrimSpace(strings.TrimPrefix(dispatch.SourceRef, sourcePrefix))
	if receiptID == "" {
		return false, fmt.Errorf("DingTalk inbound photo routing identity is invalid")
	}
	bundle, err := r.inbound.Resume(ctx, dispatch.AgentName, receiptID)
	if err != nil {
		return false, err
	}
	if bundle.Receipt.AgentName != dispatch.AgentName ||
		bundle.Receipt.ReceiptID != receiptID ||
		bundle.Dispatch.ImageTaskID != dispatch.DispatchID {
		return false, fmt.Errorf("DingTalk inbound photo routing identity drifted")
	}
	switch bundle.Dispatch.RoutingDecision {
	case k12usecase.InboundPhotoRouteNewSubmission,
		k12usecase.InboundPhotoRoutePending,
		k12usecase.InboundPhotoRouteAskedUser:
		return true, nil
	case k12usecase.InboundPhotoRouteRegrade:
		return false, nil
	default:
		return false, fmt.Errorf("DingTalk inbound photo routing decision is invalid")
	}
}

func (r *k12DingtalkPhotoInboundRuntime) Get(
	ctx context.Context, agentName, dispatchID string,
) (k12usecase.ImageTaskView, error) {
	return r.imageTasks.Get(ctx, agentName, dispatchID)
}

func (r *k12DingtalkPhotoInboundRuntime) Confirm(
	ctx context.Context, input k12usecase.ConfirmImageTaskInput,
) (k12usecase.ImageTaskView, error) {
	return r.imageTasks.Confirm(ctx, input)
}

func (r *k12DingtalkPhotoInboundRuntime) Result(
	ctx context.Context, agentName, dispatchID string,
) (k12usecase.ImageTaskResult, error) {
	return r.imageTasks.Result(ctx, agentName, dispatchID)
}

func (r *k12DingtalkPhotoInboundRuntime) Recoverable(
	ctx context.Context, limit int,
) ([]k12usecase.InboundPhotoBundle, error) {
	return r.inbound.Recoverable(ctx, limit)
}

func (r *k12DingtalkPhotoInboundRuntime) ConfirmRouting(
	ctx context.Context,
	agentName, receiptID string,
	expectedVersion int64,
	decision k12usecase.InboundPhotoRoutingDecision,
) (k12usecase.InboundPhotoDispatch, error) {
	dispatch, err := r.inbound.ConfirmRouting(
		ctx, agentName, receiptID, expectedVersion, decision,
	)
	if err == nil {
		r.schedule(agentName, receiptID)
	}
	return dispatch, err
}

// RequestRoutingConfirmationWithSnapshot 将二阶段候选快照转发到耐久协调器；
// runtime 只负责把确认成功后的 worker 重新纳入同一收据，不复制存储状态机。
func (r *k12DingtalkPhotoInboundRuntime) RequestRoutingConfirmationWithSnapshot(
	ctx context.Context,
	agentName, receiptID string,
	expectedVersion int64,
	snapshot k12usecase.InboundPhotoRoutingSnapshot,
) (k12usecase.InboundPhotoDispatch, error) {
	if r == nil || r.inbound == nil {
		return k12usecase.InboundPhotoDispatch{}, errK12InboundPhotoRoutingSnapshotUnavailable
	}
	coordinator, ok := r.inbound.(interface {
		RequestRoutingConfirmationWithSnapshot(
			context.Context, string, string, int64, k12usecase.InboundPhotoRoutingSnapshot,
		) (k12usecase.InboundPhotoDispatch, error)
	})
	if !ok {
		return k12usecase.InboundPhotoDispatch{}, errK12InboundPhotoRoutingSnapshotUnavailable
	}
	return coordinator.RequestRoutingConfirmationWithSnapshot(
		ctx, agentName, receiptID, expectedVersion, snapshot,
	)
}

// GetRoutingSnapshot 只读取冻结候选，不重新读取可变练习集列表。
func (r *k12DingtalkPhotoInboundRuntime) GetRoutingSnapshot(
	ctx context.Context, agentName, receiptID string,
) (k12usecase.InboundPhotoRoutingSnapshot, error) {
	if r == nil || r.inbound == nil {
		return k12usecase.InboundPhotoRoutingSnapshot{}, errK12InboundPhotoRoutingSnapshotUnavailable
	}
	coordinator, ok := r.inbound.(interface {
		GetRoutingSnapshot(context.Context, string, string) (k12usecase.InboundPhotoRoutingSnapshot, error)
	})
	if !ok {
		return k12usecase.InboundPhotoRoutingSnapshot{}, errK12InboundPhotoRoutingSnapshotUnavailable
	}
	return coordinator.GetRoutingSnapshot(ctx, agentName, receiptID)
}

// ConfirmRoutingSelection 只提交冻结候选中的 practice set，并让恢复 worker 接续复批。
func (r *k12DingtalkPhotoInboundRuntime) ConfirmRoutingSelection(
	ctx context.Context,
	agentName, receiptID string,
	expectedVersion int64,
	decision k12usecase.InboundPhotoRoutingDecision,
	practiceSetID string,
) (k12usecase.InboundPhotoDispatch, error) {
	if r == nil || r.inbound == nil {
		return k12usecase.InboundPhotoDispatch{}, errK12InboundPhotoRoutingSnapshotUnavailable
	}
	coordinator, ok := r.inbound.(interface {
		ConfirmRoutingSelection(
			context.Context, string, string, int64, k12usecase.InboundPhotoRoutingDecision, string,
		) (k12usecase.InboundPhotoDispatch, error)
	})
	if !ok {
		return k12usecase.InboundPhotoDispatch{}, errK12InboundPhotoRoutingSnapshotUnavailable
	}
	dispatch, err := coordinator.ConfirmRoutingSelection(
		ctx, agentName, receiptID, expectedVersion, decision, practiceSetID,
	)
	if err == nil {
		r.schedule(agentName, receiptID)
	}
	return dispatch, err
}

type k12InboundPhotoQueryPort interface {
	ResumeByIdentity(context.Context, k12usecase.InboundPhotoIdentity) (k12usecase.InboundPhotoBundle, error)
}

type k12InboundPhotoIdentityProjection struct {
	Platform          string `json:"platform"`
	InstanceID        string `json:"instance_id"`
	ChatID            string `json:"chat_id"`
	ProviderMessageID string `json:"provider_message_id"`
	PageIndex         *int   `json:"page_index,omitempty"`
	PageCount         int    `json:"page_count,omitempty"`
}

type k12InboundPhotoReceiptProjection struct {
	Identity      k12InboundPhotoIdentityProjection `json:"identity"`
	AgentName     string                            `json:"agent_name"`
	ReceiptID     string                            `json:"receipt_id"`
	BindingID     string                            `json:"binding_id"`
	CommandDigest string                            `json:"command_digest"`
}

type k12InboundPhotoAssetProjection struct {
	AssetID   string `json:"asset_id"`
	ReceiptID string `json:"receipt_id"`
	MIME      string `json:"mime"`
	Size      int    `json:"size"`
	Digest    string `json:"digest"`
}

type k12InboundPhotoDispatchProjection struct {
	ReceiptID          string `json:"receipt_id"`
	DispatchID         string `json:"dispatch_id"`
	ProcessingStatus   string `json:"processing_status"`
	RoutingDecision    string `json:"routing_decision"`
	ConfirmationStatus string `json:"confirmation_status"`
	ReplyStatus        string `json:"reply_status"`
	Version            int64  `json:"version"`
	ImageTaskID        string `json:"image_task_id,omitempty"`
	FinalArtifactID    string `json:"final_artifact_id,omitempty"`
	DeliveryBatchID    string `json:"delivery_batch_id,omitempty"`
}

type k12InboundPhotoBundleProjection struct {
	Receipt  k12InboundPhotoReceiptProjection  `json:"receipt"`
	Asset    k12InboundPhotoAssetProjection    `json:"asset"`
	Dispatch k12InboundPhotoDispatchProjection `json:"dispatch"`
}

func projectK12InboundPhotoBundle(bundle k12usecase.InboundPhotoBundle) k12InboundPhotoBundleProjection {
	identity := bundle.Receipt.Identity
	projected := k12InboundPhotoIdentityProjection{Platform: identity.Platform, InstanceID: identity.InstanceID,
		ChatID: identity.ChatID, ProviderMessageID: identity.ProviderMessageID}
	if bundle.Receipt.PageCount > 1 {
		projected.PageIndex, projected.PageCount = &identity.PageIndex, bundle.Receipt.PageCount
	}
	return k12InboundPhotoBundleProjection{
		Receipt: k12InboundPhotoReceiptProjection{
			Identity:  projected,
			AgentName: bundle.Receipt.AgentName, ReceiptID: bundle.Receipt.ReceiptID,
			BindingID: bundle.Receipt.BindingID, CommandDigest: bundle.Receipt.CommandDigest,
		},
		Asset: k12InboundPhotoAssetProjection{
			AssetID: bundle.Asset.AssetID, ReceiptID: bundle.Asset.ReceiptID,
			MIME: bundle.Asset.MIME, Size: bundle.Asset.Size, Digest: bundle.Asset.Digest,
		},
		Dispatch: k12InboundPhotoDispatchProjection{
			ReceiptID: bundle.Dispatch.ReceiptID, DispatchID: bundle.Dispatch.DispatchID,
			ProcessingStatus:   string(bundle.Dispatch.ProcessingStatus),
			RoutingDecision:    string(bundle.Dispatch.RoutingDecision),
			ConfirmationStatus: string(bundle.Dispatch.ConfirmationStatus),
			ReplyStatus:        string(bundle.Dispatch.ReplyStatus), Version: bundle.Dispatch.Version,
			ImageTaskID:     bundle.Dispatch.ImageTaskID,
			FinalArtifactID: bundle.Dispatch.FinalArtifactID,
			DeliveryBatchID: bundle.Dispatch.DeliveryBatchID,
		},
	}
}

// newK12DingtalkPhotoInboundQueryHandler 暴露可信 principal 下的完整身份只读查询。
// owner、命令与图片字节永不进入公开 DTO。
func newK12DingtalkPhotoInboundQueryHandler(
	next http.Handler,
	query k12InboundPhotoQueryPort,
	ownerScope string,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/dingtalk-inbound" {
			next.ServeHTTP(w, req)
			return
		}
		if req.Method != http.MethodGet || query == nil {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		identity := k12usecase.InboundPhotoIdentity{
			Platform:          req.URL.Query().Get("platform"),
			InstanceID:        req.URL.Query().Get("instance_id"),
			ChatID:            req.URL.Query().Get("chat_id"),
			ProviderMessageID: req.URL.Query().Get("provider_message_id"),
		}
		if req.URL.Query().Has("page_index") {
			index, err := strconv.Atoi(req.URL.Query().Get("page_index"))
			if err != nil || index < 0 {
				http.Error(w, "invalid page_index", http.StatusBadRequest)
				return
			}
			identity.PageIndex = index
		}
		bundle, err := query.ResumeByIdentity(req.Context(), identity)
		if errors.Is(err, records.ErrNotFound) || err == nil &&
			(bundle.Receipt.OwnerScope != strings.TrimSpace(ownerScope) ||
				bundle.Receipt.AgentName != strings.TrimSpace(req.URL.Query().Get("agent"))) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if err != nil {
			http.Error(w, "query failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(projectK12InboundPhotoBundle(bundle)); err != nil {
			return
		}
	})
}
