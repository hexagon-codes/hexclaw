package k12

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	// RecognizingRequestPolicyVersion 控制共享的 DD-036 线上协议策略。
	// 它有意与 recognition_plan_version V1/V2 保持独立。
	RecognizingRequestPolicyVersion           = "dd036-recognizing-v1"
	ConfiguredRecognizingPolicyVersion        = "k12-recognizing-v3"
	ConfiguredControlRecognizingPolicyVersion = "k12-recognizing-control-v1"
	configuredRecognizingPolicyV2             = "k12-recognizing-v2"
	LocatingRequestPolicyVersion              = "k12-locating-v1"
	RecognizingPolicyModel                    = "gpt-5.6-sol"
)

// ModelRequestPolicySnapshot is the allowlisted, non-sensitive request policy
// frozen before an external model invocation. ReasoningEffort records the
// expected adapter-resolved wire policy for audit; HexClaw sends only Thinking
// as semantic CompletionRequest metadata.
// v3 对显式布局识别同时声明 JSON 对象输出，旧 v1/v2 快照仍按原请求恢复。
type ModelRequestPolicySnapshot struct {
	PolicyVersion          string `json:"policy_version"`
	Stage                  string `json:"stage"`
	Thinking               string `json:"thinking"`
	ReasoningEffort        string `json:"reasoning_effort"`
	ReasoningControlDigest string `json:"reasoning_control_digest,omitempty"`
}

func ApprovedRecognizingRequestPolicy() ModelRequestPolicySnapshot {
	return ModelRequestPolicySnapshot{
		PolicyVersion:   RecognizingRequestPolicyVersion,
		Stage:           GradingStageRecognizing,
		Thinking:        "off",
		ReasoningEffort: "none",
	}
}

func ApprovedLocatingRequestPolicy() ModelRequestPolicySnapshot {
	return ModelRequestPolicySnapshot{
		PolicyVersion:   LocatingRequestPolicyVersion,
		Stage:           GradingStageLocating,
		Thinking:        "off",
		ReasoningEffort: "none",
	}
}

// ConfiguredRecognizingRequestPolicy 为新任务冻结已核实的推理映射和布局 JSON 输出。
func ConfiguredRecognizingRequestPolicy() ModelRequestPolicySnapshot {
	policy := ApprovedRecognizingRequestPolicy()
	policy.PolicyVersion = ConfiguredRecognizingPolicyVersion
	return policy
}

// ConfiguredControlRecognizingRequestPolicy 冻结已配置的布尔或对象推理开关合同。
func ConfiguredControlRecognizingRequestPolicy(digest string) ModelRequestPolicySnapshot {
	return ModelRequestPolicySnapshot{
		PolicyVersion: ConfiguredControlRecognizingPolicyVersion, Stage: GradingStageRecognizing,
		Thinking: "off", ReasoningControlDigest: digest,
	}
}

func (policy ModelRequestPolicySnapshot) UsesStructuredRecognitionOutput() bool {
	return policy == ConfiguredRecognizingRequestPolicy() || policy.configuredControlRecognizing()
}

func (policy ModelRequestPolicySnapshot) configuredControlRecognizing() bool {
	if !strings.HasPrefix(policy.ReasoningControlDigest, "sha256:") || len(policy.ReasoningControlDigest) != 71 {
		return false
	}
	if _, err := hex.DecodeString(strings.TrimPrefix(policy.ReasoningControlDigest, "sha256:")); err != nil {
		return false
	}
	return policy == ConfiguredControlRecognizingRequestPolicy(policy.ReasoningControlDigest)
}

func configuredRecognizingRequestPolicyV2() ModelRequestPolicySnapshot {
	policy := ApprovedRecognizingRequestPolicy()
	policy.PolicyVersion = configuredRecognizingPolicyV2
	return policy
}

func NormalizeModelRequestPolicySnapshot(
	policy ModelRequestPolicySnapshot,
) ModelRequestPolicySnapshot {
	policy.PolicyVersion = strings.TrimSpace(policy.PolicyVersion)
	policy.Stage = strings.TrimSpace(policy.Stage)
	policy.Thinking = strings.ToLower(strings.TrimSpace(policy.Thinking))
	policy.ReasoningEffort = strings.ToLower(strings.TrimSpace(policy.ReasoningEffort))
	policy.ReasoningControlDigest = strings.TrimSpace(policy.ReasoningControlDigest)
	return policy
}

func (policy ModelRequestPolicySnapshot) IsZero() bool {
	return NormalizeModelRequestPolicySnapshot(policy) == (ModelRequestPolicySnapshot{})
}

func (policy ModelRequestPolicySnapshot) IsApprovedRecognizing() bool {
	policy = NormalizeModelRequestPolicySnapshot(policy)
	return policy == ApprovedRecognizingRequestPolicy() || policy == ConfiguredRecognizingRequestPolicy() ||
		policy == configuredRecognizingRequestPolicyV2() || policy.configuredControlRecognizing()
}

func (policy ModelRequestPolicySnapshot) IsApprovedLocating() bool {
	return NormalizeModelRequestPolicySnapshot(policy) == ApprovedLocatingRequestPolicy()
}

func (policy ModelRequestPolicySnapshot) Digest() string {
	policy = NormalizeModelRequestPolicySnapshot(policy)
	if policy.IsZero() {
		return ""
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ValidateGradingRecognizingRequestPolicy 核对任务创建时冻结的识别策略。
func ValidateGradingRecognizingRequestPolicy(snapshot GradingModelSnapshot) error {
	snapshot = NormalizeGradingModelSnapshot(snapshot)
	policy := NormalizeModelRequestPolicySnapshot(snapshot.RecognizingRequestPolicy)
	if policy.IsZero() || policy == ConfiguredRecognizingRequestPolicy() || policy == configuredRecognizingRequestPolicyV2() || policy.configuredControlRecognizing() {
		return nil
	}
	// 历史任务的显式策略只按原合同读取，不再按型号给新任务补策略。
	if policy == ApprovedRecognizingRequestPolicy() && snapshot.Model == RecognizingPolicyModel {
		return nil
	}
	return fmt.Errorf("recognizing request policy is not approved for model %q", snapshot.Model)
}

// ValidateModelInvocationRequestPolicy checks the per-invocation copy against
// the Job route snapshot. Other stages must never inherit DD-036.
func ValidateModelInvocationRequestPolicy(
	stage string,
	route GradingModelSnapshot,
	policy ModelRequestPolicySnapshot,
) error {
	stage = strings.TrimSpace(stage)
	route = NormalizeGradingModelSnapshot(route)
	policy = NormalizeModelRequestPolicySnapshot(policy)
	if stage == GradingStageLocating {
		// 定位仅沿用任务显式冻结的识别能力合同，零策略不按型号补齐。
		if policy.IsZero() {
			return nil
		}
		if !policy.IsApprovedLocating() || !route.RecognizingRequestPolicy.IsApprovedRecognizing() {
			return fmt.Errorf("locating request policy is not approved for model %q", route.Model)
		}
		return nil
	}
	if stage != GradingStageRecognizing {
		if !policy.IsZero() {
			return fmt.Errorf("request policy is forbidden for stage %q", stage)
		}
		return nil
	}
	if err := ValidateGradingRecognizingRequestPolicy(route); err != nil {
		return err
	}
	if policy != route.RecognizingRequestPolicy {
		return fmt.Errorf("recognizing invocation policy does not match frozen route policy")
	}
	return nil
}

type gradingModelRequestPolicyContextKey struct{}

// WithGradingModelRequestPolicy is intentionally separate from the route
// context. Locating reuses the same Job route but must not inherit DD-036.
func WithGradingModelRequestPolicy(
	ctx context.Context,
	policy ModelRequestPolicySnapshot,
) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(
		ctx,
		gradingModelRequestPolicyContextKey{},
		NormalizeModelRequestPolicySnapshot(policy),
	)
}

func GradingModelRequestPolicyFromContext(
	ctx context.Context,
) (ModelRequestPolicySnapshot, bool) {
	if ctx == nil {
		return ModelRequestPolicySnapshot{}, false
	}
	policy, ok := ctx.Value(gradingModelRequestPolicyContextKey{}).(ModelRequestPolicySnapshot)
	if !ok {
		return ModelRequestPolicySnapshot{}, false
	}
	policy = NormalizeModelRequestPolicySnapshot(policy)
	return policy, !policy.IsZero()
}
