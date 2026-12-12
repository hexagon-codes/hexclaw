package main

import (
	"context"
	"fmt"

	"github.com/hexagon-codes/ai-core/llm"

	"github.com/hexagon-codes/hexclaw/config"
	"github.com/hexagon-codes/hexclaw/llmrouter"
	"github.com/hexagon-codes/hexclaw/scenarios/k12"
	"github.com/hexagon-codes/hexclaw/storage"
)

// 仅新图片任务在自动模式下选择供应商明确声明的 thinking 开关。
// 旧路由不会回填；不改变普通聊天、文字解题或 effort 档位。
func k12ImageSolveControl(cfg config.LLMConfig, provider, model string) string {
	if mode := cfg.DefaultReasoningPolicy.Mode; mode != "" && mode != config.ReasoningPolicyModeAuto {
		return ""
	}
	pc, ok := cfg.Providers[provider]
	if !ok {
		return ""
	}
	support, control := config.ModelReasoningControl(pc, model)
	if support != config.LLMReasoningSupportSupported || control == nil || control.Dialect != config.LLMReasoningDialectThinking || control.Off == nil {
		return ""
	}
	return config.ModelReasoningControlDigest(pc, model)
}

// 讲法补全与审计也使用本题的冻结控制合同。只给生成请求声明 JSON，
// 审计仍返回带 PARENT_GUIDE_AUDITS 前缀的一行原始结果。
func applyK12GuideControl(ctx context.Context, req *llm.CompletionRequest, generate bool) {
	snapshot, ok := k12.GradingModelSnapshotFromContext(ctx)
	if !ok || snapshot.SolveReasoningControlDigest == "" || req.Model != snapshot.Model {
		return
	}
	req.Metadata = map[string]any{"thinking": "off", "expected_reasoning_control_digest": snapshot.SolveReasoningControlDigest}
	if generate {
		req.ResponseFormat = &llm.ResponseFormat{Type: "json_object"}
	}
}

// resolveK12GradingModelSnapshot 只选择精确文本候选；视觉执行许可由当前成功回执冻结。
func resolveK12GradingModelSnapshot(
	router *llmrouter.Selector,
	requested k12.GradingModelSnapshot,
) (k12.GradingModelSnapshot, error) {
	if router == nil {
		return k12.GradingModelSnapshot{}, fmt.Errorf("LLM router 未初始化")
	}
	requested = k12.NormalizeGradingModelSnapshot(requested)
	route, providerConfig, err := router.ResolveK12VisionCandidate(requested.Provider, requested.Model)
	if err != nil {
		return k12.GradingModelSnapshot{}, err
	}
	providerInstanceID := config.EffectiveProviderInstanceID(route.ProviderName, providerConfig)
	snapshot := k12.GradingModelSnapshot{
		Provider:           route.ProviderName,
		Model:              route.Model,
		Route:              route.ProviderName + "/" + route.Model,
		ProviderInstanceID: providerInstanceID,
		Capability:         config.LLMModelCapabilityVision,
		TimeoutMS:          int(k12.GradingStageBudgetSeconds(k12.GradingStageRecognizing) * 1000),
	}
	// 新任务只依据当前供应商与模型的显式控制合同冻结策略，不从名称推断能力。
	support, control := config.ModelReasoningControl(providerConfig, snapshot.Model)
	if support == config.LLMReasoningSupportSupported && control != nil &&
		control.Dialect == config.LLMReasoningDialectEffort && control.Off == "none" {
		snapshot.RecognizingRequestPolicy = k12.ConfiguredRecognizingRequestPolicy()
	} else if support == config.LLMReasoningSupportSupported && control != nil && control.Dialect != config.LLMReasoningDialectEffort {
		snapshot.RecognizingRequestPolicy = k12.ConfiguredControlRecognizingRequestPolicy(config.ModelReasoningControlDigest(providerConfig, snapshot.Model))
	}
	return k12.NormalizeGradingModelSnapshot(snapshot), nil
}

// resolveK12PracticeModelSnapshot freezes the exact text-capable route used by
// one asynchronous practice-generation job. Explicit session selections are
// preserved exactly; only an empty request may resolve from current defaults.
func resolveK12PracticeModelSnapshot(
	router *llmrouter.Selector,
	requested k12.GradingModelSnapshot,
) (k12.GradingModelSnapshot, error) {
	if router == nil {
		return k12.GradingModelSnapshot{}, fmt.Errorf("LLM router 未初始化")
	}
	requested = k12.NormalizeGradingModelSnapshot(requested)
	route, err := router.ResolveRouteForCapabilities(
		requested.Provider,
		requested.Model,
		config.LLMModelCapabilityText,
	)
	if err != nil {
		return k12.GradingModelSnapshot{}, err
	}
	providerInstanceID, err := k12ProviderInstanceID(router, route.ProviderName)
	if err != nil {
		return k12.GradingModelSnapshot{}, err
	}
	return k12.GradingModelSnapshot{
		Provider:           route.ProviderName,
		Model:              route.Model,
		Route:              route.ProviderName + "/" + route.Model,
		ProviderInstanceID: providerInstanceID,
		Capability:         config.LLMModelCapabilityText,
		TimeoutMS:          60_000,
	}, nil
}

// k12ProviderInstanceID 将路由名绑定到稳定的配置实体，而不使用可编辑的展示名。
func k12ProviderInstanceID(router *llmrouter.Selector, providerName string) (string, error) {
	providerConfig, configured := router.ProviderConfig(providerName)
	if !configured {
		return "", fmt.Errorf("K12 frozen provider %q has no active configuration", providerName)
	}
	return config.EffectiveProviderInstanceID(providerName, providerConfig), nil
}

// k12ProviderLogIdentity 分开记录路由注册名与底层兼容适配器名，避免把
// 自定义供应商使用兼容适配器误读成跨 Provider 路由。
func k12ProviderLogIdentity(ctx context.Context, provider llm.Provider) (routeProvider, adapterProvider string) {
	if provider == nil {
		return "", ""
	}
	adapterProvider = provider.Name()
	routeProvider = adapterProvider
	if snapshot, pinned := k12.GradingModelSnapshotFromContext(ctx); pinned {
		routeProvider = snapshot.Provider
	}
	return routeProvider, adapterProvider
}

// resolveK12FrozenVisionCompletionRoute 只为当前冻结回执创建 K12 图片请求许可。
func resolveK12FrozenVisionCompletionRoute(ctx context.Context, router *llmrouter.Selector, receipts storage.ModelCapabilityProbeReceiptStore, operation string) (llm.Provider, string, error) {
	if router == nil {
		return nil, "", fmt.Errorf("%s: LLM router is not initialized", operation)
	}
	snapshot, frozen := k12.GradingModelSnapshotFromContext(ctx)
	if !frozen || !snapshot.HasFrozenCapabilityProbeEvidence() {
		return nil, "", k12.ErrModelCapabilityUnverified
	}
	if err := k12.ValidateGradingModelRoute(ctx, snapshot.Provider, snapshot.Model); err != nil {
		return nil, "", err
	}
	route, err := router.ResolveK12VisionRoute(ctx, snapshot.ProviderInstanceID, snapshot.Provider, snapshot.Model,
		func(checkCtx context.Context, providerName string, providerConfig config.LLMProviderConfig, model string) error {
			if providerName != snapshot.Provider || model != snapshot.Model {
				return k12.ErrModelCapabilityUnverified
			}
			return validateK12FrozenModelCapabilityReceiptForProviderConfig(checkCtx, receipts, snapshot, config.LLMModelCapabilityVision, providerConfig)
		})
	if err != nil {
		return nil, "", err
	}
	return route.Provider, route.Model, nil
}

// resolveK12FrozenTextCompletionRoute 是 K12 文本回调的数据平面唯一解析器，
// 这些回调可能从已确认的 GradingJob 中运行。冻结的 Job 路由具有权威性；
// 只有不带该上下文的调用方才保留原有的配置默认行为。
func resolveK12FrozenTextCompletionRoute(
	ctx context.Context,
	router *llmrouter.Selector,
	receipts storage.ModelCapabilityProbeReceiptStore,
	operation string,
) (llm.Provider, string, error) {
	if router == nil {
		return nil, "", fmt.Errorf("%s: LLM router is not initialized", operation)
	}
	if snapshot, pinned := k12.GradingModelSnapshotFromContext(ctx); pinned {
		provider, found := router.Get(snapshot.Provider)
		if !found || provider == nil {
			return nil, "", fmt.Errorf(
				"K12 GradingJob frozen provider %q is unavailable; cross-route fallback is refused",
				snapshot.Provider,
			)
		}
		if err := k12.ValidateGradingModelRoute(ctx, snapshot.Provider, snapshot.Model); err != nil {
			return nil, "", err
		}
		if err := validateK12FrozenModelCapabilityReceipt(
			ctx, router, receipts, snapshot, k12ProbeKindForSnapshot(snapshot),
		); err != nil {
			return nil, "", err
		}
		return provider, snapshot.Model, nil
	}

	provider := router.Default()
	if provider == nil {
		return nil, "", fmt.Errorf("%s: no default LLM provider is available", operation)
	}
	return provider, "", nil
}

// k12VisionRequestMetadata 将冻结的阶段策略交给适配器；显式控制映射仍由路由层逐次核对。
func k12VisionRequestMetadata(
	ctx context.Context,
) (map[string]any, llm.ReasoningPolicyScope, error) {
	policy, marked := k12.GradingModelRequestPolicyFromContext(ctx)
	if !marked {
		return nil, "", nil
	}
	snapshot, frozen := k12.GradingModelSnapshotFromContext(ctx)
	if !frozen {
		return nil, "", fmt.Errorf("K12 recognizing request policy has no frozen route")
	}
	if err := k12.ValidateModelInvocationRequestPolicy(policy.Stage, snapshot, policy); err != nil {
		return nil, "", err
	}
	if !policy.IsApprovedRecognizing() && !policy.IsApprovedLocating() {
		return nil, "", fmt.Errorf("K12 vision request policy is not approved")
	}
	metadata := map[string]any{"thinking": policy.Thinking}
	if digest := snapshot.RecognizingRequestPolicy.ReasoningControlDigest; digest != "" {
		metadata["expected_reasoning_control_digest"] = digest
	} else if snapshot.RecognizingRequestPolicy.IsApprovedRecognizing() &&
		snapshot.RecognizingRequestPolicy.PolicyVersion != k12.RecognizingRequestPolicyVersion {
		metadata["expected_reasoning_effort"] = policy.ReasoningEffort
	}
	return metadata,
		llm.ReasoningPolicyScopeStructuredVisionRecognition,
		nil
}
