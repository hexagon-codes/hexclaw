package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/hexagon-codes/ai-core/llm"
	hruntime "github.com/hexagon-codes/hexagon/runtime"
	"github.com/hexagon-codes/hexclaw/skill"
)

func TestBudgetTerminalIsNotProviderFailure(t *testing.T) {
	for _, limit := range []int64{500000, 900000} {
		b := NewBudgetController(BudgetConfig{MaxTokens: limit})
		b.RecordTokens(int(limit) + 10460)
		m := runtimeBudgetMiddleware{budget: b}
		for _, err := range []error{b.Check(), m.BeforeTool(context.Background(), nil, llm.ToolCall{}), m.BeforeModelAttempt(context.Background(), &hruntime.State{}, hruntime.ModelAttempt{})} {
			if !errors.Is(err, hruntime.ErrBudgetExceeded) || isProviderUnavailableError(err) || !errors.Is(friendlyLLMError(err), hruntime.ErrBudgetExceeded) {
				t.Fatalf("budget misclassified: %v", err)
			}
		}
	}
	if isProviderUnavailableError(errors.New("request id 500000")) || !isProviderUnavailableError(&llm.ProviderError{StatusCode: 503}) {
		t.Fatal("upstream failover classification")
	}
}

func TestResearchCloseoutUsesEvidenceAndPreservesNewPages(t *testing.T) {
	if !researchRequest("帮我全面评审一下这个模型") || researchRequest("请调研这个模型，然后部署到云端") {
		t.Fatal("research scope must preserve the requested follow-up action")
	}
	r := &researchCloseout{seen: make(map[[32]byte]struct{})}
	state := &hruntime.State{Messages: []llm.Message{{Role: llm.RoleUser, Content: "调研"}}, Request: hruntime.Request{Limits: hruntime.Limits{MaxTurns: 20}}}
	for i, path := range []string{"page/1", "page/2", "page/2", "page/3", "page/3", "page/3"} {
		state.Turn++
		raw := &skill.Result{Content: "same excerpt", Detail: &skill.ToolExecutionDetail{ExecutionID: fmt.Sprint(i), Outcome: "success"}}
		state.ToolCalls = append(state.ToolCalls, hruntime.ToolCallRecord{Name: "browser", Arguments: `{"action":"fetch","url":"` + path + `"}`, Result: hruntime.ToolResult{Content: toolExecutionExplanation(raw.Content, raw), Raw: raw, Status: hruntime.ToolStatusSuccess}})
		if err := r.BeforeLLM(t.Context(), state); err != nil {
			t.Fatal(err)
		}
		if r.closing != (i == 5) {
			t.Fatalf("page=%d closing=%t", i, r.closing)
		}
	}
	if state.Request.Generation.ToolChoice != "none" || state.Request.Generation.MaxTokens <= 0 || !strings.Contains(state.Messages[0].Content, researchSummaryInstruction) {
		t.Fatal("summary not bounded")
	}
	if err := r.BeforeModelAttempt(t.Context(), state, hruntime.ModelAttempt{}); err != nil {
		t.Fatal(err)
	}
	if err := r.BeforeModelAttempt(t.Context(), state, hruntime.ModelAttempt{}); !errors.Is(err, errResearchSummary) {
		t.Fatal("duplicate summary allowed")
	}
	if err := r.AfterLLM(t.Context(), state, &llm.CompletionResponse{ToolCalls: []llm.ToolCall{{Name: "search"}}}); !errors.Is(err, errResearchSummary) {
		t.Fatal("summary dispatched another tool")
	}
}

func TestResearchReservesUnreportedUsage(t *testing.T) {
	r := &researchCloseout{budget: NewBudgetController(BudgetConfig{MaxTokens: 10000})}
	s := &hruntime.State{Messages: []llm.Message{{Role: llm.RoleUser, Content: "research a model"}}}
	if err := r.BeforeModelAttempt(t.Context(), s, hruntime.ModelAttempt{}); err != nil {
		t.Fatal(err)
	}
	if err := r.AfterModelAttempt(t.Context(), s, hruntime.ModelAttempt{ProviderCalled: true}); err != nil {
		t.Fatal(err)
	}
	if err := r.BeforeModelAttempt(t.Context(), s, hruntime.ModelAttempt{}); !errors.Is(err, hruntime.ErrBudgetExceeded) {
		t.Fatalf("unreported usage allowed another unbounded call: %v", err)
	}
	if got := r.budget.Status().TokensUsed; got != 0 {
		t.Fatalf("reserve became reported usage: %d", got)
	}
}
