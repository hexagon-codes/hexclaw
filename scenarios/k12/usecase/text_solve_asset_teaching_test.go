package usecase

import (
	"context"
	"testing"

	"github.com/hexagon-codes/hexclaw/scenarios/k12"
)

// 仅模型边界受控，求解、调用账本和资产发布均使用正式用例及真实 SQLite。
type localMathWithDerivedGuide struct {
	operation k12.GradingItemOperation
	unknown   bool
}

func (localMathWithDerivedGuide) UsesGradingPhysicalCalls() bool { return true }
func (s localMathWithDerivedGuide) Solve(ctx context.Context, _, _, _ string) (SolveResult, error) {
	executor := ctx.Value(gradingPhysicalCallContextKey{}).(GradingPhysicalCallExecutor)
	_, _ = executor.ExecuteGradingPhysicalCall(ctx, GradingPhysicalCallSpec{Operation: s.operation, RequestDigest: "derived-observation"}, func(context.Context) (string, error) {
		if s.unknown {
			return "", context.DeadlineExceeded
		}
		return `{"Output":"derived observation"}`, nil
	})
	return SolveResult{Solution: "2+2=4", Evidence: SolveEvidence{Verdict: VerdictAgree, EvidenceType: EvidenceNumericExec}}, nil
}

func TestTextSolveLocalAssetDoesNotConfuseTeachingWithMathEvidence(t *testing.T) {
	for _, tc := range []struct {
		name          string
		operation     k12.GradingItemOperation
		unknown, want bool
	}{
		{"guide-success", k12.GradingItemOperationParentGuide, false, true},
		{"guide-unknown", k12.GradingItemOperationParentGuide, true, true},
		{"math-provider", k12.GradingItemOperationSolveGenerate, false, false},
		{"math-unknown", k12.GradingItemOperationSolveGenerate, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newParallelAnchorOrchestrator(t, &countingRecognizer{}, nil, WithGradingRunDir(t.TempDir()))
			d := o.deps
			d.Solver = localMathWithDerivedGuide{operation: tc.operation, unknown: tc.unknown}
			d.TextSolveRoute = func(context.Context, string) (k12.GradingModelSnapshot, error) {
				return k12.GradingModelSnapshot{Provider: "fixture", Model: "fixture", Route: "fixture"}, nil
			}
			result, err := d.SolveTextProblem(t.Context(), k12.TextSolveOrigin{OwnerID: DefaultLocalOwnerScope, RunID: "local-derived", InputRevision: 1}, GradeRequest{AgentName: "mingming", Subject: "数学", Grade: "五年级上", Problem: "2+2="})
			if err != nil || result.Finalization == nil {
				t.Fatalf("finalization: %v", err)
			}
			if (result.Finalization.Publication != nil) != tc.want {
				t.Fatalf("publication=%v want=%v", result.Finalization.Publication, tc.want)
			}
			calls, _ := d.Records.ListTextSolveInvocations(t.Context(), DefaultLocalOwnerScope, "mingming", "local-derived")
			found := false
			for _, call := range calls {
				if call.Operation == tc.operation {
					found = true
					if tc.unknown && call.Status != k12.ModelInvocationOutcomeUnknown {
						t.Fatal("unknown receipt changed")
					}
				}
			}
			if !found {
				t.Fatal("derived receipt lost")
			}
			if tc.want {
				asset, err := d.ResumeTextSolvePublication(t.Context(), DefaultLocalOwnerScope, "mingming", "local-derived")
				if err != nil || asset == nil {
					t.Fatalf("publish actual reference: %v", err)
				}
			}
		})
	}
}
