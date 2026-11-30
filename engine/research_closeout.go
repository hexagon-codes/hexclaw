package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hexagon-codes/ai-core/llm"
	hruntime "github.com/hexagon-codes/hexagon/runtime"
	"github.com/hexagon-codes/hexclaw/adapter"
)

const researchSummaryInstruction = "Answer the current research request now from the evidence already gathered. Cite the sources actually inspected, distinguish findings from gaps, and do not call tools or promise future work."

var errResearchSummary = errors.New("the research summary could not be completed from the available evidence")

// 包含后续交付动作的请求仍须执行完整业务流程。读资料只是其中一个步骤。
var researchWithAction = regexp.MustCompile(`(?:然后|之后|并且|并|再|调研后|评审后)[，,\s]*(?:请|帮我)?(?:修复|修改|发布|提交|推送|发送|部署|安装|删除|创建|生成|导出)|\b(?:then|and)\s+(?:fix|edit|publish|commit|push|send|deploy|install|delete|create|export)\b`)

// 每次请求独立持有收尾状态，同步、流式和供应商接续共享本次实例。
type researchCloseout struct {
	hruntime.MiddlewareFuncSet
	budget                      *BudgetController
	seen                        map[[32]byte]struct{}
	scanned, stale              int
	closing                     bool
	summaryMethod, summaryHTTP  atomic.Bool
	attemptEstimate, unreported int64
	lastDuration                time.Duration
	lastCost                    float64
}

func chatRuntimeMiddleware(ctx context.Context, msg *adapter.Message, budget *BudgetController, compaction hruntime.Middleware) ([]hruntime.Middleware, *researchCloseout) {
	var chain []hruntime.Middleware
	if budget != nil {
		chain = append(chain, runtimeBudgetMiddleware{budget: budget})
	}
	if !plainChatInput(ctx, msg) || !researchRequest(msg.Content) {
		return append(chain, compaction), nil
	}
	r := &researchCloseout{budget: budget, seen: make(map[[32]byte]struct{})}
	return append(chain, r, hruntime.MiddlewareFuncSet{BeforeLLMFunc: func(ctx context.Context, state *hruntime.State) error {
		if r.closing {
			return nil
		}
		return compaction.BeforeLLM(ctx, state)
	}}), r
}

func researchRequest(text string) bool {
	text = strings.ToLower(text)
	if researchWithAction.MatchString(text) || strings.Contains(text, "不要调研") || strings.Contains(text, "不用调研") {
		return false
	}
	for _, marker := range []string{"调研", "全面评审", "全面评估", "深入评估", "查资料对比", "查资料比较", "research ", "research:", "comprehensive review", "in-depth review"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func (r *researchCloseout) exploring() bool { return r == nil || !r.closing }

func (r *researchCloseout) BeforeLLM(ctx context.Context, s *hruntime.State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.closing {
		return errResearchSummary
	}
	if len(s.ToolCalls) <= r.scanned {
		return nil
	}
	// 一轮可以查多个来源。任一新结果即为进展；不解析不透明命令来猜它访问了什么。
	progress, opaque := false, false
	for _, call := range s.ToolCalls[r.scanned:] {
		read := runtimeCallSideEffect(llm.ToolCall{Name: call.Name, Arguments: call.Arguments}) == hruntime.SideEffectReadOnly
		if !read {
			opaque = true
			continue
		}
		// 每次执行都有新的回执 ID，正文和真实来源才是证据。
		value := strings.TrimSpace(toolExecutionDisplayContent(call.Result.Content, call.Result.Raw))
		if value == "" || call.Result.Error != "" || call.Result.Status == hruntime.ToolStatusError {
			continue
		}
		var source struct {
			URL   string
			Query []struct{ Name, Value string }
		}
		if call.Name == "browser" {
			_ = json.Unmarshal([]byte(call.Arguments), &source)
		}
		if call.Name == "search" && strings.HasPrefix(value, "搜索 \"") {
			// 搜索技能首行回显查询。比较来源、标题及其后真正取得的摘要。
			if _, body, ok := strings.Cut(value, "\n\n"); ok {
				value = body
			}
		}
		location, err := json.Marshal(source)
		if err != nil {
			return err
		}
		key := sha256.Sum256([]byte(call.Name + "\x00" + string(location) + "\x00" + value))
		if _, exists := r.seen[key]; !exists {
			r.seen[key] = struct{}{}
			progress = true
		}
	}
	r.scanned = len(s.ToolCalls)
	if progress || opaque {
		r.stale = 0
	} else {
		r.stale++
	}

	const summaryOutput = 1024
	// 保留当前用户输入、工具与调用的原始关联和指令优先级。估算只决定提前收尾，
	// 实际用量仍按供应商回执结算。输入估算不等于供应商计费事实。
	input := EstimateMessagesTokens(s.Messages) + 8*len(s.Messages) + tokenEstimator.Count(researchSummaryInstruction)
	maxOutput := summaryOutput
	if s.Request.Generation.MaxTokens > 0 {
		maxOutput = min(maxOutput, s.Request.Generation.MaxTokens)
	}
	closeNow := r.stale >= 2 || (s.Request.Limits.MaxTurns > 0 && s.Turn+1 >= s.Request.Limits.MaxTurns)
	if r.budget != nil {
		availableBudget := r.budget.Remaining()
		remaining := availableBudget.Tokens - r.unreported
		definitions, err := json.Marshal(s.Request.Tools)
		if err != nil {
			return err
		}
		explore := int64(input + tokenEstimator.Count(string(definitions)) + max(maxOutput, s.Request.Generation.MaxTokens))
		closeNow = closeNow || remaining < explore+int64(input+maxOutput)
		closeNow = closeNow || availableBudget.Duration <= 2*r.lastDuration || availableBudget.Cost <= 2*r.lastCost
		if available := remaining - int64(input); available <= 0 {
			return fmt.Errorf("%w: insufficient remaining tokens for the research summary", hruntime.ErrBudgetExceeded)
		} else if available < int64(maxOutput) {
			maxOutput = int(available)
		}
	}
	if closeNow {
		r.closing = true
		s.Request.Tools = nil
		s.Request.Generation.ToolChoice = "none"
		s.Request.Generation.MaxTokens = maxOutput
		if len(s.Messages) > 0 && s.Messages[0].Role == llm.RoleSystem {
			s.Messages[0].Content += "\n\n" + researchSummaryInstruction
		} else {
			s.Messages = append([]llm.Message{{Role: llm.RoleSystem, Content: researchSummaryInstruction}}, s.Messages...)
		}
	}
	return nil
}

// 在原请求内至多发出一次总结。已派发而未知的物理尝试不会换供应商重做。
func (r *researchCloseout) BeforeModelAttempt(_ context.Context, s *hruntime.State, a hruntime.ModelAttempt) error {
	if r.budget != nil && r.unreported > 0 && r.budget.Remaining().Tokens <= r.unreported {
		return fmt.Errorf("%w: remaining research budget is reserved for unreported usage", hruntime.ErrBudgetExceeded)
	}
	if r.budget != nil && a.Granularity != "http_round_trip" {
		definitions, err := json.Marshal(s.Request.Tools)
		if err != nil {
			return err
		}
		input := EstimateMessagesTokens(s.Messages) + 8*len(s.Messages) + tokenEstimator.Count(string(definitions))
		r.attemptEstimate = int64(input + s.Request.Generation.MaxTokens)
		if s.Request.Generation.MaxTokens <= 0 {
			// 无输出上界也无用量回执时，不能把本次可能占用的余额当成下一次的免费额度。
			r.attemptEstimate = max(r.attemptEstimate, r.budget.Remaining().Tokens-r.unreported)
		}
	}
	if r.closing {
		used := &r.summaryMethod
		if a.Granularity == "http_round_trip" {
			used = &r.summaryHTTP
		}
		if used.Swap(true) {
			return errResearchSummary
		}
	}
	return nil
}

func (r *researchCloseout) AfterModelAttempt(_ context.Context, _ *hruntime.State, a hruntime.ModelAttempt) error {
	if a.ProviderCalled {
		r.lastDuration = a.FinishedAt.Sub(a.StartedAt)
		r.lastCost = EstimateCost(a.Provider, a.Model, a.Usage.PromptTokens, a.Usage.CompletionTokens)
		if r.budget != nil && (!a.UsageKnown || a.UsagePartial) {
			known := int64(max(a.Usage.TotalTokens, a.Usage.PromptTokens+a.Usage.CompletionTokens))
			r.unreported += max(0, r.attemptEstimate-known)
		}
	}
	return nil
}

func (r *researchCloseout) AfterLLM(_ context.Context, _ *hruntime.State, resp *llm.CompletionResponse) error {
	if r.closing && (resp == nil || len(resp.ToolCalls) != 0 || strings.TrimSpace(resp.Content) == "") {
		return errResearchSummary
	}
	return nil
}
