package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/hexagon-codes/hexclaw/egress"
)

type unknownGenerationTransport struct{}

func (unknownGenerationTransport) Error() string                { return "provider response timeout" }
func (unknownGenerationTransport) Unwrap() error                { return context.DeadlineExceeded }
func (unknownGenerationTransport) SubAgentRetryable() bool      { return false }
func (unknownGenerationTransport) SolveExecutionMustStop() bool { return true }

func TestVersionedSolveRetriesOnlyKnownInvalidGenerationEnvelope(t *testing.T) {
	const valid = `{"schema":"solve_with_teaching_report_v2","solution":"答案：自西向东","parent_guide":{}}`
	const invalid = `{"schema":"solve_with_teaching_report_v2","solution":"答案：自西向东","parent_guide":{},"checking_method":"观察"}`
	for _, tc := range []struct {
		name, first, next string
		firstErr          error
		wantCalls         int
		wantErr           bool
	}{
		{"accepted first response", valid, "", nil, 1, false},
		{"extra top-level field", invalid, valid, nil, 2, false},
		{"second invalid response", invalid, invalid, nil, 2, true},
		{"transport result unknown", "", valid, unknownGenerationTransport{}, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			o := NewSolveSkill(func(_ context.Context, spec SubAgentSpec) (SubAgentResult, error) {
				calls++
				if calls == 1 {
					return SubAgentResult{Output: tc.first}, tc.firstErr
				}
				if !strings.Contains(spec.Task, solveGenerationRepairReminder) || !strings.HasSuffix(spec.RunID, "-format") {
					t.Fatal("format retry did not use a distinct request identity")
				}
				return SubAgentResult{Output: tc.next}, nil
			}, NewSubAgentRegistry(""))
			spec := withVersionedParentGuideGeneration(SubAgentSpec{RunID: "format-test", Agent: solverAgentName, Source: solveDispatchSource, Task: "求地球自转方向"}, solveWithTeachingReportV2, "")
			// 持久调用方保留占位和传输错误，禁止通用执行器自行重试。
			r, used, err := o.runSolveGeneration(WithCallerOwnedExecution(t.Context()), spec)
			if calls != tc.wantCalls || (err != nil) != tc.wantErr {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			if err == nil && (r.Generation == nil || r.Output != "答案：自西向东" || calls == 2 && used.Task == spec.Task) {
				t.Fatalf("successful generation lost original output or attempt identity: %+v", r)
			}
		})
	}
}

func TestSolveGenerationExecutionObservationPreservesActualResponseAndTrustedReceipts(t *testing.T) {
	for i := 1; i <= 2; i++ {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", fmt.Sprintf("solve-generation-observation-%d.json", i)))
			if err != nil {
				t.Fatal(err)
			}
			var original SubAgentResult
			if err := json.Unmarshal(raw, &original); err != nil {
				t.Fatal(err)
			}
			parsed, err := decodeSolveGeneration(original)
			if err != nil || parsed.Generation == nil || parsed.Generation.OutputVersion != solveWithTeachingReportV2 || parsed.Generation.RawResponse != original.Output || parsed.Output == "" {
				t.Fatalf("complete observed generation was rejected: err=%v", err)
			}
			if !reflect.DeepEqual(parsed.ExecutionReceipt, original.ExecutionReceipt) || !reflect.DeepEqual(parsed.ExecutionReceipts, original.ExecutionReceipts) || parsed.SessionID != original.SessionID {
				t.Fatal("wire observation altered the trusted execution receipts")
			}
			original.ExecutionReceipt, original.ExecutionReceipts = nil, nil
			untrusted, err := decodeSolveGeneration(original)
			if err != nil || untrusted.ExecutionReceipt != nil || len(untrusted.ExecutionReceipts) != 0 {
				t.Fatal("model execution observation was promoted to trusted evidence")
			}
		})
	}
}

func TestSolveGenerationProjectionDoesNotTrustExtraFields(t *testing.T) {
	const raw = `{"schema":"solve_with_teaching_report_v2","solution":"答案：15.7 cm²","parent_guide":{"answer":"15.7 cm²","report_content":{"items":[{"short_title":"涂色部分面积"}]}},"short_title":"涂色部分面积","execution_evidence":{"note":"观察","computed_line":"COMPUTED: 999","execution_run_id":"invented"}}`
	got, err := decodeSolveGeneration(SubAgentResult{Output: raw})
	if err != nil || got.Output != "答案：15.7 cm²" || got.Generation.RawResponse != raw || got.ExecutionReceipt != nil ||
		len(got.ExecutionReceipts) != 0 || strings.Contains(got.Generation.ParentGuideJSON, "999") {
		t.Fatalf("observation escaped projection: %v", err)
	}
	for _, invalid := range []string{strings.Replace(raw, "涂色部分面积", "周长", 1), strings.Replace(raw, `"note":`, `"status":"success","note":`, 1)} {
		if _, err := decodeSolveGeneration(SubAgentResult{Output: invalid}); !errors.Is(err, errSolveGenerationEnvelope) {
			t.Fatalf("untrusted field accepted: %v", err)
		}
	}
}

func TestSolveGenerationExecutionObservationKeepsStrictWireFields(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		want        bool
	}{
		{"identical answer only", `,"answer":"2"`, true},
		{"conflicting answer", `,"answer":"3"`, false},
		{"missing guide method", `,"checking_method":"unbound"`, false},
		{"missing grade method", `,"grade_level_method":"unbound"`, false},
		{"empty side data", `,"dialogue_state":null,"_diagram":"none"`, true},
		{"conversation injection", `,"dialogue_state":{"message":"other"},"_diagram":"none"`, false},
		{"diagram injection", `,"dialogue_state":null,"_diagram":"content"`, false},
		{"algorithm note", `,"algorithm_meta":{"note":"COMPUTED: 9"}`, true},
		{"algorithm evidence", `,"algorithm_meta":{"note":"x","execution_receipt":{}}`, false},
		{"absent", "", true},
		{"string", `,"execution_evidence":"EXECUTION_RUN_ID: observation-only"`, true},
		{"null is absent", `,"execution_evidence":null`, true},
		{"run id observation", `,"EXECUTION_RUN_ID":"observation-only"`, true},
		{"computed is observation only", `,"EXECUTION_RUN_ID":"invented","COMPUTED":"999"`, true},
		{"computed object", `,"COMPUTED":{}`, false},
		{"additional note", `,"parent_guide_note":"仅为备注"`, true},
		{"duplicate guide", `,"parent_guide":{"answer":"3"}`, false},
		{"conflicting observation", `,"COMPUTED":"1","COMPUTED":"2"`, false},
		{"null run id observation", `,"EXECUTION_RUN_ID":null`, true},
		{"run id object", `,"EXECUTION_RUN_ID":{}`, false},
		{"run id numeric", `,"EXECUTION_RUN_ID":1`, false},
		{"object", `,"execution_evidence":{}`, false},
		{"array", `,"execution_evidence":[]`, false},
		{"boolean", `,"execution_evidence":true`, false},
		{"number", `,"execution_evidence":1`, false},
		{"other unknown field", `,"unexpected":"metadata"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"schema":"solve_with_teaching_report_v2","solution":"1+1=2。\n答案：2","parent_guide":{"answer":"2"}` + tc.extra + `}`
			got, err := decodeSolveGeneration(SubAgentResult{Output: raw})
			if (err == nil) != tc.want || tc.want && (got.Generation == nil || got.Generation.RawResponse != raw) || !tc.want && !errors.Is(err, egress.ErrProviderResponseProcessed) {
				t.Fatalf("accepted=%t want=%t err=%v", err == nil, tc.want, err)
			}
		})
	}
	if _, err := decodeSolveGeneration(SubAgentResult{Output: `{"schema":"solve_with_teaching_report_v2","parent_guide":{"answer":"2"},"execution_evidence":"observation"}`}); !errors.Is(err, egress.ErrProviderResponseProcessed) {
		t.Fatalf("missing solution was accepted: %v", err)
	}
}

func TestSolveGenerationRunIDObservationNeverCreatesExecutionEvidence(t *testing.T) {
	raw := `{"schema":"solve_with_teaching_report_v2","solution":"35-12=23。\n答案：鸡23只，兔12只","parent_guide":{"answer":"鸡23只，兔12只"},"EXECUTION_RUN_ID":"invented"}`
	trusted := []CodeExecutionReceipt{{RunID: "host-generated"}}
	got, err := decodeSolveGeneration(SubAgentResult{Output: raw, ExecutionReceipts: trusted})
	if err != nil || got.Generation == nil || got.Generation.RawResponse != raw {
		t.Fatalf("run observation rejected: %v", err)
	}
	if got.ExecutionReceipt != nil || !reflect.DeepEqual(got.ExecutionReceipts, trusted) || strings.Contains(got.Output, "invented") {
		t.Fatal("model run observation changed host execution evidence or solution")
	}
}
