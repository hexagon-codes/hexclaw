package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hexagon-codes/ai-core/llm"
	"github.com/hexagon-codes/hexagon"
	"github.com/hexagon-codes/hexclaw/adapter"
	"github.com/hexagon-codes/hexclaw/egress"
	"github.com/hexagon-codes/hexclaw/internal/elementarymath"
	"github.com/hexagon-codes/hexclaw/skill"
	"github.com/hexagon-codes/hexclaw/skill/builtin"
	"github.com/hexagon-codes/toolkit/os/sandbox"
)

func TestPhotoVerificationUsesOnlyOwnPrintedUnit(t *testing.T) {
	const q = "（1）涂色部分的面积是（ ）cm²。"
	problem := elementarymath.WithPhotoAnswerRequirements(q+elementarymath.PhotoMaterialSeparator+"另有空位（ ）米", q)
	if same, ok := verificationAnswersEqual(problem, "157/10 cm^2", "15.7"); !ok || !same {
		t.Fatal("lost printed unit of current blank")
	}
	for _, other := range []string{"面积是多少？", "面积是（ ）m²。", "面积是（ ）cm²，周长是（ ）cm。"} {
		if same, ok := verificationAnswersEqual(other, "157/10 cm^2", "15.7"); same && ok {
			t.Fatalf("assumed unit for %s", other)
		}
	}
	if same, ok := verificationAnswersEqual(problem, "157/10 cm^2", "15.7 dm²"); same && ok {
		t.Fatal("replaced explicit unit")
	}
}

func TestPhotoMaterialVerificationCountsOnlyCurrentBlanks(t *testing.T) {
	const material = "大圆半径3厘米，小圆直径4厘米，图①与图②共用这些条件。"
	for _, tc := range []struct {
		question, answer string
		ordered          bool
	}{
		{"图②中涂色部分的面积是（ ）cm²。", "15.7 cm²", false},
		{"图②中的大圆半径是（ ）厘米，小圆半径是（ ）厘米。", "3厘米，2厘米", true},
	} {
		problem := elementarymath.WithPhotoAnswerRequirements(tc.question+elementarymath.PhotoMaterialSeparator+material, tc.question)
		spec := verifierSpecWithSolution(problem, "", tc.answer, "")
		prompt := verificationProgramPrompt(spec.verification)
		if strings.Contains(prompt, "2 ordered blanks") != tc.ordered || !strings.Contains(prompt, material) || !strings.Contains(spec.Task, problem) {
			t.Fatalf("incorrect target scope or changed frozen request for %s", tc.question)
		}
		if equal, comparable := verificationAnswersEqual(problem, tc.answer, tc.answer); !equal || !comparable {
			t.Fatalf("current answers not comparable for %s", tc.question)
		}
		if tc.ordered {
			if _, comparable := verificationAnswersEqual(problem, tc.answer, "3厘米"); comparable {
				t.Fatal("incomplete multi-blank answer accepted")
			}
		}
		changed := elementarymath.WithPhotoAnswerRequirements(tc.question+elementarymath.PhotoMaterialSeparator+material, "另一个题目（ ）")
		if elementarymath.PhotoVerificationProblem(changed) != changed {
			t.Fatal("conflicting source and restatement were collapsed")
		}
	}
}

func TestPhotoVerificationKeepsNumberedAndRecoveredTarget(t *testing.T) {
	const question = "涂色部分的面积是（ ）cm²。"
	for _, entry := range []struct{ echoed, source string }{
		{"1. " + question, elementarymath.PhotoMaterialSeparator + "大圆半径3厘米"},
		{question, elementarymath.PhotoRecoverySeparator + "condition gap (use only this fragment; do not infer other missing content or student handwriting):\n半径3厘米"},
		{"1. " + question, ""},
	} {
		wire := elementarymath.WithPhotoAnswerRequirements(question+entry.source, entry.echoed) + elementarymath.TextbookEvidenceSeparator + "复核图示条件。"
		spec := verifierSpecWithSolution(wire, "", "15.7 cm²", "")
		prompt := verificationProgramPrompt(spec.verification)
		equal, comparable := verificationAnswersEqual(wire, "15.70 cm²", "15.7 cm²")
		if strings.Contains(prompt, "2 ordered blanks") || !strings.Contains(prompt, "复核图示条件") || !equal || !comparable || !strings.Contains(spec.Task, wire) {
			t.Fatal("verification changed the source request or counted a duplicate target")
		}
	}
}

func TestStandaloneVerificationRequiresTrustedInputAndCodeExec(t *testing.T) {
	for _, tc := range []struct {
		name      string
		grant     bool
		withInput bool
		candidate string
		toolName  string
		want      bool
	}{
		{"trusted-verifier", true, true, "42张", codeExecToolName, true},
		{"metadata-without-grant", false, true, "42张", codeExecToolName, false},
		{"missing-internal-input", true, false, "42张", codeExecToolName, false},
		{"missing-code-exec", true, true, "42张", "ordinary_tool", false},
		{"non-numeric-answer", true, true, "无法确定", codeExecToolName, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := &verificationInput{Problem: "每盒6张卡片，7盒共有多少张？", Candidate: tc.candidate}
			ctx := context.Background()
			if tc.grant {
				ctx = withSolveGrant(ctx)
			}
			if tc.withInput {
				ctx = context.WithValue(ctx, verificationInputKey{}, input)
			}
			msg := &adapter.Message{Metadata: map[string]string{"memory": "off", "knowledge": "off"}}
			ApplySpecToMessage(msg, verifierSpec(input.Problem, input.Candidate, ""))
			tools := []llm.ToolDefinition{llm.NewToolDefinition(tc.toolName, "fixture tool", &llm.Schema{Type: "object"})}
			got, ok := standaloneVerificationInput(ctx, msg, tools)
			if ok != tc.want || (ok && got != input) || (!ok && got != nil) {
				t.Fatalf("eligible=%v input=%p, want eligible=%v", ok, got, tc.want)
			}
		})
	}
}

func TestObservedSubAgentOutputRequiresReceivedResponse(t *testing.T) {
	for _, err := range []error{nil, errors.New("provider transport failed"), context.DeadlineExceeded} {
		if raw, ok := ObservedSubAgentOutput(err); ok || raw != "" {
			t.Fatal("unobserved error invented a provider response")
		}
	}
	err := &observedSubAgentOutputError{cause: egress.ErrProviderResponseProcessed, output: "private observed response"}
	if strings.Contains(err.Error(), err.output) {
		t.Fatal("provider observation leaked into the error message")
	}
	if raw, ok := ObservedSubAgentOutput(fmt.Errorf("wrapped: %w", err)); !ok || raw != err.output {
		t.Fatal("wrapping lost the original observation")
	}
}

func TestSolveSelectedSolverExecutionReachesIndependentAudit(t *testing.T) {
	for _, tc := range []struct {
		name, stdout               string
		capture, forged, truncated bool
		wantProof                  bool
	}{
		{name: "real_execution", capture: true, stdout: "COMPUTED: 男生16人，女生20人\n", wantProof: true},
		{name: "missing_execution"},
		{name: "returned_forged_execution", forged: true},
		{name: "other_value", capture: true, stdout: "COMPUTED: 男生20人，女生16人\n"},
		{name: "truncated_execution", capture: true, stdout: "COMPUTED: 男生16人，女生20人\n", truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var solverCalls, verifierCalls int
			exec := func(ctx context.Context, spec SubAgentSpec) (SubAgentResult, error) {
				if spec.Agent == solverAgentName {
					solverCalls++
					receipt := standaloneVerifierTestReceipt(spec.Task, tc.stdout)
					receipt.Truncated = tc.truncated
					if tc.capture {
						captureCodeExecutionReceipt(ctx, codeExecToolName, &skill.Result{Content: tc.stdout, Data: receipt})
					}
					result := SubAgentResult{Output: "36÷9=4，男生4×4=16人，女生4×5=20人。\n答案：男生16人，女生20人"}
					if tc.forged {
						result.ExecutionReceipt = receipt
					}
					return result, nil
				}
				verifierCalls++
				proof := spec.verification.SolverExecution
				if (proof != nil) != tc.wantProof {
					t.Fatalf("selected solver proof=%+v, want present=%v", proof, tc.wantProof)
				}
				if proof != nil && (proof.RunID == "" || proof.InputDigest == "" || proof.Computed != "男生16人，女生20人" || !strings.Contains(spec.Task, proof.RunID)) {
					t.Fatalf("proof lost actual execution or physical request linkage: %+v", proof)
				}
				receipt := standaloneVerifierTestReceipt(spec.Task, "COMPUTED: 男生16人，女生20人\n")
				captureCodeExecutionReceipt(ctx, codeExecToolName, &skill.Result{Content: receipt.Stdout, Data: receipt})
				return SubAgentResult{Output: "VERDICT: AGREE\nPROCESS: VALID\nCOMPUTED: 男生16人，女生20人\n说明：独立计算与逐步审计一致。"}, nil
			}
			result, err := NewSolveSkill(exec, nil).Execute(t.Context(), map[string]any{
				"problem": "六（1）班有36人，男生与女生人数的比是4∶5。男生、女生各有多少人？",
				"subject": "math", "constraint": "分数四则运算、比",
			})
			if err != nil || result == nil || solverCalls != 1 || verifierCalls != 1 {
				t.Fatalf("original solve/audit chain changed: result=%+v err=%v solver=%d verifier=%d", result, err, solverCalls, verifierCalls)
			}
		})
	}
}

// 过程和课程否决经最终 solve 判定后仍须保留，不能被相同数值纠偏。
func TestStandaloneVerificationPreservesProcessAndScope(t *testing.T) {
	for _, tc := range []struct {
		name, scope, solution string
		valid                 bool
		want                  verifyVerdict
	}{
		{"invalid-process-with-equal-answer", "IN_SCOPE", "6+7=42张。", false, verdictDisagree},
		{"out-of-scope-with-equal-answer", "OUT_OF_SCOPE", "设共有x张，x/7=6，所以x=42。", true, verdictOutOfScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			var judgment string
			execute := func(ctx context.Context, spec SubAgentSpec) (SubAgentResult, error) {
				calls++
				program := standaloneVerifierTestProgram(tc.scope, tc.valid)
				program.Checks[0].Step = tc.solution
				receipt := standaloneVerifierTestReceipt(spec.Task, "COMPUTED: 42张\n")
				captureCodeExecutionReceipt(ctx, codeExecToolName, &skill.Result{Content: receipt.Stdout, Data: receipt})
				judgment = verificationProgramJudgment(spec.verification, program, receipt, spec.Task, "original response")
				return SubAgentResult{Output: judgment}, nil
			}
			verdict, computed, _, receipt := NewSolveSkill(execute, nil).verifySolutionWithReceipt(
				t.Context(), "每盒6张卡片，7盒共有多少张？", tc.solution, "42张", "小学乘法",
			)
			if verdict != tc.want || computed != "42张" || receipt == nil || calls != 1 {
				t.Fatalf("verdict=%s computed=%q receipt=%+v calls=%d, want verdict=%s and one call",
					verdictString(verdict), computed, receipt, calls, verdictString(tc.want))
			}
			if tc.valid && !strings.Contains(judgment, "PROCESS: VALID") || !tc.valid && !strings.Contains(judgment, "PROCESS: INVALID") {
				t.Fatalf("process audit was lost: %s", judgment)
			}
		})
	}
}

// 原始程序文字中的正确答案不能补足缺失或截断的工具回执。
func TestStandaloneVerificationRejectsUnusableEvidence(t *testing.T) {
	const task = "verify cards"
	input := &verificationInput{Problem: "每盒6张卡片，7盒共有多少张？", Solution: "6×7=42张。", Candidate: "42张"}
	program := standaloneVerifierTestProgram("IN_SCOPE", true)
	for _, tc := range []struct {
		name    string
		stdout  string
		missing bool
		mutate  func(*CodeExecutionReceipt)
		want    verifyVerdict
		value   string
	}{
		{name: "wrong-value", stdout: "COMPUTED: 43张\n", want: verdictDisagree, value: "43张"},
		{name: "wrong-unit", stdout: "COMPUTED: 42米\n", want: verdictUnverifiable, value: "42米"},
		{name: "missing-receipt", missing: true, want: verdictUnverifiable, value: ""},
		{name: "truncated-receipt", stdout: "COMPUTED: 42张\n", mutate: func(r *CodeExecutionReceipt) { r.StdoutTruncated = true }, want: verdictUnverifiable, value: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var receipt *CodeExecutionReceipt
			if !tc.missing {
				receipt = standaloneVerifierTestReceipt(task, tc.stdout)
				if tc.mutate != nil {
					tc.mutate(receipt)
				}
			}
			judgment := verificationProgramJudgment(input, program, receipt, task, `{"program":"print('COMPUTED: 42张')"}`)
			verdict, computed := parseVerdict(judgment)
			if verdict != tc.want || computed != tc.value {
				t.Fatalf("verdict=%s computed=%q, want %s %q: %s", verdictString(verdict), computed, verdictString(tc.want), tc.value, judgment)
			}
		})
	}
}

func TestStandaloneVerificationIdentifiesProcessedResponseFailures(t *testing.T) {
	raw, err := json.Marshal(standaloneVerifierTestProgram("IN_SCOPE", true))
	if err != nil {
		t.Fatal(err)
	}
	failedProgram := standaloneVerifierTestProgram("IN_SCOPE", true)
	failedProgram.Program = "raise RuntimeError('controlled verification program failure')"
	failedRaw, err := json.Marshal(failedProgram)
	if err != nil {
		t.Fatal(err)
	}
	runtimeSyntaxProgram := failedProgram
	runtimeSyntaxProgram.Program = "raise SyntaxError('controlled runtime exception')"
	runtimeSyntaxRaw, err := json.Marshal(runtimeSyntaxProgram)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, response, reason string
		throughSolve, pipeline bool
	}{
		{"program-parse-failure", "not JSON", "verification program is invalid", false, false},
		{"missing-execution-receipt", string(raw), "verification execution receipt is invalid", false, false},
		{"execution-failure-through-solve", string(failedRaw), "verification execution receipt is invalid", true, false},
		{"runtime-failure-through-pipeline", string(failedRaw), "pipeline execution failed", true, true},
		{"runtime-syntax-exception-through-pipeline", string(runtimeSyntaxRaw), "pipeline execution failed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &standaloneVerifierTestProvider{response: tc.response}
			eng := newEngineWithProvider(t, provider)
			eng.cfg.LLM.Tools.Enabled = "on"
			registry := skill.NewRegistry()
			var codeExec *standaloneVerifierCountingCodeExec
			var executionSkill skill.Skill = &syncChildToolPolicySkill{name: codeExecToolName}
			if tc.throughSolve {
				// 模型边界受控，程序失败由真实沙箱执行产生。
				sbCfg := sandbox.Config{Workspace: t.TempDir(), Timeout: 30, RequiredCapabilities: sandbox.UntrustedCodeIsolationCapabilities}
				sb, err := sandbox.New(sbCfg)
				if err != nil {
					t.Fatal(err)
				}
				codeExec = &standaloneVerifierCountingCodeExec{CodeExecSkill: builtin.NewCodeExecSkill(sb, sbCfg)}
				executionSkill = codeExec
			}
			if err := registry.Register(executionSkill); err != nil {
				t.Fatal(err)
			}
			eng.SetToolCollector(NewToolCollector(registry, nil, 40))
			eng.SetToolExecutor(NewToolExecutor(registry, nil))
			if tc.throughSolve {
				generation, _ := jointGuideJSON(t, "6×7=42张。\n答案：42张", "七个六相加。")
				var calls int
				var executionErr error
				execute := func(ctx context.Context, spec SubAgentSpec) (SubAgentResult, error) {
					calls++
					if spec.Agent == solverAgentName {
						return SubAgentResult{Output: generation}, nil
					}
					if spec.Agent != verifierAgentName {
						t.Fatalf("unexpected separate call: %s", spec.Agent)
					}
					msg := &adapter.Message{ID: tc.name, Platform: adapter.PlatformAPI, UserID: "test-user",
						Content: spec.Task, Metadata: map[string]string{"memory": "off", "knowledge": "off"}}
					ApplySpecToMessage(msg, spec)
					reply, err := eng.Process(ctx, msg)
					executionErr = err
					if reply != nil || !errors.Is(err, egress.ErrProviderResponseProcessed) || !strings.Contains(err.Error(), tc.reason) {
						t.Fatalf("execution did not fail as expected: reply=%+v err=%v", reply, err)
					}
					return SubAgentResult{}, err
				}
				solveCtx := t.Context()
				if tc.pipeline {
					solveCtx = withFlagOn(solveCtx, skill.FlagSkillPipelineV1)
					solveCtx = skill.WithExecutionPolicySource(solveCtx, func() skill.ExecutionPolicy {
						return skill.ExecutionPolicy{Profile: "full_access", Revision: 1}
					})
				}
				result, err := NewSolveSkill(execute, nil).Execute(solveCtx, jointGuideArgs())
				if result != nil || !errors.Is(err, executionErr) || !errors.Is(err, egress.ErrProviderResponseProcessed) ||
					!strings.Contains(err.Error(), tc.reason) || strings.Contains(err.Error(), "no valid independent audit") {
					t.Fatalf("solve lost the original processed execution failure: result=%+v err=%v original=%v", result, err, executionErr)
				}
				provider.mu.Lock()
				providerCalls := len(provider.requests)
				provider.mu.Unlock()
				if calls != 2 || providerCalls != 1 || codeExec.calls.Load() != 1 {
					t.Fatalf("failed verification repeated calls: subagents=%d providers=%d executions=%d", calls, providerCalls, codeExec.calls.Load())
				}
				return
			}
			spec := verifierSpecWithSolution("每盒6张卡片，7盒共有多少张？", "6×7=42张。", "42张", "小学乘法")
			ctx := context.WithValue(withSolveGrant(t.Context()), verificationInputKey{}, spec.verification)
			ctx = context.WithValue(ctx, codeExecutionReceiptKey{}, &codeExecutionReceiptSink{inputDigest: executionInputDigest(spec.Task)})
			msg := &adapter.Message{
				ID: tc.name, Platform: adapter.PlatformAPI, UserID: "test-user", Content: spec.Task,
				Metadata: map[string]string{"memory": "off", "knowledge": "off"},
			}
			ApplySpecToMessage(msg, spec)
			reply, err := eng.Process(ctx, msg)
			if reply != nil || !errors.Is(err, egress.ErrProviderResponseProcessed) || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("local failure lost processed-response identity: reply=%+v err=%v", reply, err)
			}
			if observed, ok := ObservedSubAgentOutput(err); !ok || observed != tc.response {
				t.Fatal("processed verification failure lost the original provider response")
			}
			provider.mu.Lock()
			calls := len(provider.requests)
			provider.mu.Unlock()
			if calls != 1 {
				t.Fatalf("complete calls=%d, want one responded request", calls)
			}
		})
	}
}

func TestStandaloneVerificationExecutesOnceAndPersistsEvidence(t *testing.T) {
	program := standaloneVerifierTestProgram("IN_SCOPE", true)
	raw, err := json.Marshal(program)
	if err != nil {
		t.Fatal(err)
	}
	provider := &standaloneVerifierTestProvider{response: string(raw)}
	eng := newEngineWithProvider(t, provider)
	eng.cfg.LLM.Tools.Enabled = "on"
	registry := skill.NewRegistry()
	sbCfg := sandbox.Config{
		Workspace:            t.TempDir(),
		Timeout:              30,
		RequiredCapabilities: sandbox.UntrustedCodeIsolationCapabilities,
	}
	sb, err := sandbox.New(sbCfg)
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	codeExec := &standaloneVerifierCountingCodeExec{CodeExecSkill: builtin.NewCodeExecSkill(sb, sbCfg)}
	if err := registry.Register(codeExec); err != nil {
		t.Fatalf("register code_exec: %v", err)
	}
	eng.SetToolCollector(NewToolCollector(registry, nil, 40))
	eng.SetToolExecutor(NewToolExecutor(registry, nil))

	var reply *adapter.Reply
	var task string
	execute := func(ctx context.Context, spec SubAgentSpec) (SubAgentResult, error) {
		task = spec.Task
		msg := &adapter.Message{
			ID: "standalone-verifier-component", Platform: adapter.PlatformAPI, UserID: "test-user",
			Content: spec.Task, Metadata: map[string]string{"memory": "off", "knowledge": "off"},
		}
		ApplySpecToMessage(msg, spec)
		var callErr error
		reply, callErr = eng.Process(ctx, msg)
		if callErr != nil {
			return SubAgentResult{}, callErr
		}
		return SubAgentResult{Output: reply.Content, SessionID: msg.SessionID}, nil
	}
	verdict, computed, grounded, receipt := NewSolveSkill(execute, nil).verifySolutionWithReceipt(
		t.Context(), "每盒6张卡片，7盒共有多少张？", "6×7=42张。", "42张", "小学乘法",
	)
	if verdict != verdictAgree || computed != "42张" || !grounded || reply == nil {
		t.Fatalf("verdict=%s computed=%q grounded=%v reply=%+v code_exec_result=%+v", verdictString(verdict), computed, grounded, reply, codeExec.lastResult.Load())
	}
	if receipt == nil || receipt.RunID == "" || receipt.InputDigest != executionInputDigest(task) || receipt.Stdout != "COMPUTED: 42张\n" {
		t.Fatalf("actual execution receipt was lost or mismatched: %+v", receipt)
	}
	if codeExec.calls.Load() != 1 {
		t.Fatalf("code_exec calls=%d, want one actual execution", codeExec.calls.Load())
	}
	provider.mu.Lock()
	requests := append([]hexagon.CompletionRequest(nil), provider.requests...)
	streamCalls := provider.streamCalls
	provider.mu.Unlock()
	if len(requests) != 1 || streamCalls != 0 {
		t.Fatalf("complete calls=%d stream calls=%d, want one request", len(requests), streamCalls)
	}
	req := requests[0]
	if len(req.Tools) != 0 || req.ToolChoice != nil || req.ResponseFormat == nil || req.ResponseFormat.Type != "json_object" {
		t.Fatalf("standalone request retained tool round-trip or lost JSON mode: %+v", req)
	}
	last := req.Messages[len(req.Messages)-1]
	for _, field := range []string{`"problem":"每盒6张卡片，7盒共有多少张？"`, `"solution":"6×7=42张。"`, `"candidate":"42张"`, `"curriculum":"小学乘法"`} {
		if !strings.Contains(last.Content, field) {
			t.Fatalf("structured verification input missing %s: %s", field, last.Content)
		}
	}
	var original string
	_, originalJSON, found := strings.Cut(reply.Content, "VERIFIER_RESPONSE_JSON: ")
	if !found {
		t.Fatalf("original model response missing: %s", reply.Content)
	}
	if err := json.Unmarshal([]byte(originalJSON), &original); err != nil || original != string(raw) {
		t.Fatalf("original model response was not retained: original=%q err=%v", original, err)
	}
	stored, err := eng.store.GetMessage(t.Context(), reply.Metadata["backend_message_id"])
	if err != nil {
		t.Fatalf("read SQLite assistant message: %v", err)
	}
	if stored.Content != reply.Content {
		t.Fatalf("SQLite lost verification response: %s", stored.Content)
	}
	var meta struct {
		ToolCalls []adapter.ToolCall `json:"tool_calls"`
	}
	if err := json.Unmarshal([]byte(stored.Metadata), &meta); err != nil {
		t.Fatalf("decode SQLite tool evidence: %v", err)
	}
	if len(meta.ToolCalls) != 1 || meta.ToolCalls[0].Name != codeExecToolName || meta.ToolCalls[0].Status != "success" ||
		!strings.HasPrefix(meta.ToolCalls[0].Result, "COMPUTED: 42张\n") {
		t.Fatalf("SQLite lost actual tool output: %+v", meta.ToolCalls)
	}
	var args struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(meta.ToolCalls[0].Arguments), &args); err != nil || args.Code != program.Program {
		t.Fatalf("persisted program does not match executed response: code=%q err=%v", args.Code, err)
	}
}

func standaloneVerifierTestProgram(scope string, valid bool) verificationProgram {
	return verificationProgram{
		Program: "boxes = 7\ncards_per_box = 6\nprint(f'COMPUTED: {boxes * cards_per_box}张')",
		Scope:   scope,
		Checks:  []verificationStep{{Step: "6×7=42张", Valid: &valid, Reason: "每盒数量应乘盒数。"}},
		Note:    "检查完整解法和课程范围。",
	}
}

func standaloneVerifierTestReceipt(task, stdout string) *CodeExecutionReceipt {
	return &CodeExecutionReceipt{
		InputDigest: executionInputDigest(task), RunID: "verification-fixture", Status: "success",
		StdoutBytes: int64(len(stdout)), Stdout: stdout,
	}
}

type standaloneVerifierCountingCodeExec struct {
	*builtin.CodeExecSkill
	calls      atomic.Int32
	lastResult atomic.Pointer[skill.Result]
}

func (s *standaloneVerifierCountingCodeExec) Execute(ctx context.Context, args map[string]any) (*skill.Result, error) {
	s.calls.Add(1)
	result, err := s.CodeExecSkill.Execute(ctx, args)
	s.lastResult.Store(result)
	return result, err
}

type standaloneVerifierTestProvider struct {
	mu          sync.Mutex
	response    string
	responses   []string
	requests    []hexagon.CompletionRequest
	streamCalls int
}

func (*standaloneVerifierTestProvider) Name() string { return "standalone-verifier-fixture" }

func (p *standaloneVerifierTestProvider) Complete(_ context.Context, req hexagon.CompletionRequest) (*hexagon.CompletionResponse, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	response := p.response
	if len(p.responses) > 0 {
		index := len(p.requests) - 1
		if index >= len(p.responses) {
			index = len(p.responses) - 1
		}
		response = p.responses[index]
	}
	p.mu.Unlock()
	return &hexagon.CompletionResponse{Content: response, FinishReason: "stop"}, nil
}

func (p *standaloneVerifierTestProvider) Stream(context.Context, hexagon.CompletionRequest) (*llm.Stream, error) {
	p.mu.Lock()
	p.streamCalls++
	p.mu.Unlock()
	return nil, fmt.Errorf("unexpected streaming request")
}

func (*standaloneVerifierTestProvider) Models() []llm.ModelInfo {
	return []llm.ModelInfo{{ID: "mock-model"}}
}

func (*standaloneVerifierTestProvider) CountTokens([]hexagon.Message) (int, error) { return 0, nil }
