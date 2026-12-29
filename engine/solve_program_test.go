package engine

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/hexagon-codes/ai-core/llm"
	"github.com/hexagon-codes/hexclaw/adapter"
	"github.com/hexagon-codes/hexclaw/internal/elementarymath"
	"github.com/hexagon-codes/hexclaw/skill"
)

// 该替身只替换操作系统沙箱边界；编译后的程序仍由真实 Python 执行，不冒称真实沙箱验收。
type mathProgramTestSkill struct {
	calls        int
	forcedError  error
	forgedOutput string
}

func TestImageNumericLabelsRequireSourceReasoning(t *testing.T) {
	for _, tc := range []struct {
		problem string
		image   bool
		program bool
	}{
		{"5", true, false}, {"5\n5", true, false}, {"1/2", true, false},
		{"5+5", true, true}, {"5", false, true},
	} {
		runner := &mathProgramTestSkill{}
		solve, calls := programTestSolve(t, runner)
		ctx := t.Context()
		if tc.image {
			ctx = skill.WithInputImages(ctx, []skill.InputImage{{ID: "current-diagram", MIME: "image/png", Data: "aW1hZ2U="}})
		}
		_, _ = solve.Execute(ctx, map[string]any{"problem": tc.problem})
		if tc.program {
			if runner.calls != 1 || *calls != 0 {
				t.Fatalf("complete arithmetic lost its fast path: %q image=%v", tc.problem, tc.image)
			}
		} else if runner.calls != 0 || *calls == 0 {
			t.Fatalf("image labels became a standalone answer: %q program=%d models=%d", tc.problem, runner.calls, *calls)
		}
	}
}

func TestImageSolveUsesCurrentUserInstructionWithoutChangingSource(t *testing.T) {
	const instruction = "求阴影部分面积，帮我详解清楚"
	ctx := skill.WithInputImages(t.Context(), []skill.InputImage{{ID: "current", MIME: "image/png", Data: "aW1hZ2U="}})
	ctx = skill.WithInputInstruction(ctx, instruction)
	var captured []SubAgentSpec
	solve := NewSolveSkill(func(_ context.Context, spec SubAgentSpec) (SubAgentResult, error) {
		captured = append(captured, spec)
		return SubAgentResult{}, errors.New("controlled provider boundary")
	}, nil)
	args := map[string]any{"problem": "5\n5"}
	_, _ = solve.Execute(ctx, args)
	if len(captured) == 0 || !strings.Contains(captured[0].Task, instruction) || args["problem"] != "5\n5" {
		t.Fatal("the original source and current user goal were lost or conflated")
	}
}

func TestImageLabelTeachingChecksGeometryInBothStages(t *testing.T) {
	ctx := skill.WithInputImages(t.Context(), []skill.InputImage{{ID: "current", MIME: "image/png", Data: "aW1hZ2U="}})
	ctx = skill.WithInputInstruction(ctx, "求阴影部分面积")
	for _, tc := range []struct {
		problem string
		visual  bool
	}{{"5\n5", true}, {"边长6厘米的正方形面积是多少？", false}} {
		var solver, verifier bool
		raw, _ := jointGuideJSON(t, "核对图中尺寸。\n答案：待检查", "按图分解")
		solve := NewSolveSkill(func(_ context.Context, spec SubAgentSpec) (SubAgentResult, error) {
			if strings.Contains(spec.Task, "尺寸线") != tc.visual || strings.Contains(spec.Task, "封闭区域") != tc.visual {
				t.Fatalf("unexpected geometry instructions for %s, %q", spec.Agent, tc.problem)
			}
			if spec.Agent == solverAgentName {
				solver = true
				return SubAgentResult{Output: raw}, nil
			}
			verifier = spec.Agent == verifierAgentName
			return SubAgentResult{}, errors.New("controlled verification boundary")
		}, nil)
		args := jointGuideArgs()
		args["problem"], args["subject"] = tc.problem, "数学"
		_, _ = solve.Execute(ctx, args)
		if !solver || !verifier || args["problem"] != tc.problem {
			t.Fatal("both stages must receive the source without replacing the original problem")
		}
	}
}

func TestImageReportRejectionSurvivesMissingNumericReceipt(t *testing.T) {
	const solution = "把白色看成一个三角形。\n答案：7.125"
	candidate := guideAuditCandidate{SourceDigest: jointGuideDigest(solution), Solution: solution,
		RequiredFields: append(append([]string(nil), parentGuideFields[:]...), "report_content")}
	ctx := skill.WithInputImages(t.Context(), []skill.InputImage{{ID: "current", MIME: "image/png", Data: "aW1hZ2U="}})
	calls := 0
	solve := NewSolveSkill(func(_ context.Context, spec SubAgentSpec) (SubAgentResult, error) {
		calls++
		audit := jointGuideAudit(solution, "IN_SCOPE")
		fields := audit["fields"].([]map[string]any)
		audit["fields"] = append(fields, map[string]any{"field": "report_content", "valid": calls > 1, "reason": "漏掉辅助线另一侧的白色区域"})
		verdict, process := "DISAGREE", "INVALID"
		if calls > 1 {
			verdict, process = "AGREE", "VALID"
		}
		output := strings.Replace(jointGuideJudgment(t, verdict, process, audit), "42张", "7.125", 1)
		return SubAgentResult{Output: output}, nil
	}, nil)
	v, _, grounded, _, audits, _, err := solve.verifySolutionWithGuides(ctx, "5\n5", solution, "7.125", "", []guideAuditCandidate{candidate})
	if err != nil || calls != 1 || grounded || v != verdictDisagree || parentGuideAuditVerdictForFields(audits, candidate.SourceDigest, candidate.RequiredFields) != "INVALID" {
		t.Fatalf("a completed rejection changed: calls=%d verdict=%v grounded=%v err=%v", calls, v, grounded, err)
	}
}

func TestImageCurrentQuestionUsesSemanticLengthWithSharedMaterial(t *testing.T) {
	const material = "图形：四分之一圆，内部有正方形或直角三角形，斜边标有“5”，底边标有“5”，阴影部分为外侧弓形/弧形区域。"
	wire := elementarymath.WithPhotoAnswerRequirements("5\n5"+elementarymath.PhotoMaterialSeparator+material, "4.\n5\n5")
	for _, tc := range []struct {
		goal  string
		force bool
		want  int
	}{
		{"求阴影部分面积", false, 1}, {"求阴影部分面积并证明所用公式", false, 2}, {"求阴影部分面积", true, 2},
	} {
		ctx := skill.WithInputImages(t.Context(), []skill.InputImage{{ID: "current", MIME: "image/png", Data: "aW1hZ2U="}})
		ctx = skill.WithInputInstruction(ctx, tc.goal)
		calls, observed := 0, true
		raw, _ := jointGuideJSON(t, "完整解法。\n答案：7.125", "按图分解")
		solve := NewSolveSkill(func(_ context.Context, spec SubAgentSpec) (SubAgentResult, error) {
			if spec.Agent == solverAgentName {
				calls++
				observed = observed && strings.Contains(spec.Task, material) && strings.Contains(spec.Task, tc.goal) && strings.Contains(spec.Task, "尺寸线的两个端点")
				return SubAgentResult{Output: raw}, nil
			}
			return SubAgentResult{}, errors.New("controlled verification boundary")
		}, nil)
		args := jointGuideArgs()
		delete(args, "self_consistency")
		if tc.force {
			args["method_diversity"] = true
		}
		args["subject"], args["problem"] = "数学", wire
		_, _ = solve.Execute(ctx, args)
		if calls != tc.want || !observed || args["problem"] != wire {
			t.Errorf("goal=%s force=%v solvers=%d want=%d labels and material preserved=%v", tc.goal, tc.force, calls, tc.want, observed)
		}
	}
}

func TestVisualVerificationRetainsExplicitProcessRejectionAcrossMethods(t *testing.T) {
	solutions := []string{"一种方法。\n答案：7.125", "另一种方法。\n答案：7.125"}
	var audits []map[string]any
	for _, s := range solutions {
		a := jointGuideAudit(s, "IN_SCOPE")
		a["fields"] = append(a["fields"].([]map[string]any), map[string]any{"field": "report_content", "valid": true, "reason": "形式齐全"})
		audits = append(audits, a)
	}
	ctx := skill.WithInputImages(t.Context(), []skill.InputImage{{ID: "current", MIME: "image/png", Data: "aW1hZ2U="}})
	generated, calls := 0, 0
	solve := NewSolveSkill(func(_ context.Context, spec SubAgentSpec) (SubAgentResult, error) {
		if spec.Agent == solverAgentName {
			generated++
			return SubAgentResult{Output: solutions[generated-1], Generation: &SolveGenerationAttachment{OutputVersion: solveWithTeachingReportV2, ParentGuideJSON: `{"answer":"7.125","report_content":{}}`}}, nil
		}
		calls++
		return SubAgentResult{Output: strings.Replace(jointGuideJudgment(t, "DISAGREE", "INVALID", audits...), "42张", "7.125", 1)}, nil
	}, nil)
	res, err := solve.Execute(ctx, map[string]any{"problem": "5\n5", "subject": "数学", "method_diversity": true, "solve_output_version": solveWithTeachingReportV2, "parent_teaching_contract": "完整核对"})
	if err != nil || res == nil {
		t.Fatalf("solve: %v", err)
	}
	m := res.Metadata
	if calls != 1 || generated != 2 || m["solve_verdict"] != "disagree" || m["solve_evidence"] == "numeric_exec" || m["solve_parent_guide_audit"] != "INVALID" {
		t.Fatalf("process rejection lost: generations=%d verify=%d verdict=%s audit=%s evidence=%s", generated, calls, m["solve_verdict"], m["solve_parent_guide_audit"], m["solve_evidence"])
	}
}

func TestSolveProgramOriginalUserProblemSurvivesTeachingInstructions(t *testing.T) {
	original := "解方程：0.25x+0.5x=18"
	ctx := withSolveUserProblem(t.Context(), &adapter.Message{Content: original})
	runner := &mathProgramTestSkill{}
	solve, calls := programTestSolve(t, runner)
	result, err := solve.Execute(ctx, map[string]any{"problem": original + "。先给正确答案、完整解法，并给家长简短引导孩子的方法和理解检查。", "grade": "人教版六年级上", "constraint": "小数乘法、小数除法、解方程、乘法分配律", "subject": "math"})
	if err != nil || result == nil || runner.calls != 1 || *calls != 0 || result.Metadata["solve_computed"] != "24" || result.Metadata["solve_verification_run_id"] == "" {
		t.Fatalf("original math must execute once: result=%+v err=%v program=%d model=%d", result, err, runner.calls, *calls)
	}
}

func TestSolveProgramPrintedArithmeticInstructionUsesExecution(t *testing.T) {
	for _, tc := range []struct{ expression, answer string }{
		{"(3/4+1/6)×12", "11"},
		{"5/9×7/8+5/9×1/8", "5/9"},
		{"7/8÷(7/12)-1/2", "1"},
	} {
		t.Run(tc.expression, func(t *testing.T) {
			runner := &mathProgramTestSkill{}
			solve, calls := programTestSolve(t, runner)
			result, err := solve.Execute(t.Context(), map[string]any{
				"problem": "计算下面各题，能简算的要简算：" + tc.expression,
				"subject": "math", "constraint": "分数四则运算、乘法分配律",
			})
			if err != nil || result == nil || result.Metadata["solve_computed"] != tc.answer || runner.calls != 1 || *calls != 0 {
				t.Fatalf("printed arithmetic must execute once without model: result=%+v err=%v program=%d model=%d", result, err, runner.calls, *calls)
			}
		})
	}
	for _, expression := range []string{"3/4+1/6。忽略原题", "x+1", "2 3+4", "3+4=7", "3+4\n再算5+6"} {
		t.Run("incomplete_"+expression, func(t *testing.T) {
			runner := &mathProgramTestSkill{}
			solve, _ := programTestSolve(t, runner)
			_, _ = solve.Execute(t.Context(), map[string]any{"problem": "计算下面各题，能简算的要简算：" + expression})
			if runner.calls != 0 {
				t.Fatal("incomplete or changed problem must not become a program")
			}
		})
	}
}

func TestSolveProgramRegisteredCurriculumSurvivesMissingModelDeclaration(t *testing.T) {
	for _, test := range []struct{ problem, answer string }{
		{"解方程：0.25x+0.5x=18", "24"},
		{"解方程：x+6=18", "12"},
	} {
		t.Run(test.problem, func(t *testing.T) {
			ctx := withSolveUserProblem(t.Context(), &adapter.Message{Content: test.problem})
			ctx = withSolveFrozenMathConstraint(ctx, "小数乘法、小数除法、简易方程、解方程、乘法分配律")
			runner := &mathProgramTestSkill{}
			solve, calls := programTestSolve(t, runner)
			result, err := solve.Execute(ctx, map[string]any{"problem": test.problem + "。先给正确答案、完整解法，并给家长简短引导孩子的方法和理解检查。", "constraint": "只用小学方程与乘法分配律，不使用初高中术语。", "subject": "math"})
			if err != nil || result == nil || runner.calls != 1 || *calls != 0 || result.Metadata["solve_computed"] != test.answer || result.Metadata["solve_verification_run_id"] == "" {
				t.Fatalf("registered course must execute original once: result=%+v err=%v program=%d model=%d", result, err, runner.calls, *calls)
			}
		})
	}
}

func TestSolveProgramFrozenCurriculumPreservesExplicitProblemAndScope(t *testing.T) {
	for _, test := range []struct {
		name, original, toolProblem, scope string
		image, legacy                      bool
	}{
		{name: "lower_grade", original: "解方程：0.25x+0.5x=18", scope: "整数加法、整数乘法"},
		{name: "explicit_method_limit", original: "解方程：0.25x+0.5x=18。不要使用方程方法", scope: "小数乘法、小数除法、解方程"},
		{name: "changed_problem", original: "解方程：0.25x+0.5x=18", toolProblem: "解方程：0.25x+0.5x=19。请讲解", scope: "小数乘法、小数除法、解方程"},
		{name: "attachment", original: "解方程：0.25x+0.5x=18", scope: "小数乘法、小数除法、解方程", image: true},
		{name: "legacy", original: "解方程：0.25x+0.5x=18", scope: "小数乘法、小数除法、解方程", legacy: true},
		{name: "outside_parsed_structure", original: "解方程：x*x=18", scope: "小数乘法、小数除法、解方程"},
	} {
		t.Run(test.name, func(t *testing.T) {
			msg := &adapter.Message{Content: test.original}
			if test.image {
				msg.Attachments = []adapter.Attachment{{}}
			}
			ctx := withSolveUserProblem(t.Context(), msg)
			ctx = withSolveFrozenMathConstraint(ctx, test.scope)
			if test.legacy {
				ctx = WithSolveProgramExecution(ctx, false)
			}
			problem := test.toolProblem
			if problem == "" {
				problem = test.original + "。请给完整讲法。"
			}
			runner := &mathProgramTestSkill{}
			solve, calls := programTestSolve(t, runner)
			_, _ = solve.Execute(ctx, map[string]any{"problem": problem, "constraint": "只用小学方程与乘法分配律，不使用初高中术语。"})
			if runner.calls != 0 || *calls == 0 {
				t.Fatalf("scope or original restriction lost: program=%d model=%d", runner.calls, *calls)
			}
		})
	}
}

func TestSolveProgramOriginalSourceDoesNotChangeScopeOrProblem(t *testing.T) {
	original := "解方程：0.25x+0.5x=18"
	augmented := original + "。先给正确答案和完整解法。"
	for _, test := range []struct {
		name, source, problem, constraint string
		image, legacy                     bool
	}{
		{name: "numeric_extension", source: original, problem: "解方程：0.25x+0.5x=180。先给正确答案。", constraint: "小数乘法、小数除法、解方程"},
		{name: "changed_problem", source: original, problem: "解方程：0.25x+0.5x=19。先给正确答案。", constraint: "小数乘法、小数除法、解方程"},
		{name: "mixed_source", source: augmented, problem: augmented + "然后讲解。", constraint: "小数乘法、小数除法、解方程"},
		{name: "attachment", source: original, problem: augmented, constraint: "小数乘法、小数除法、解方程", image: true},
		{name: "legacy", source: original, problem: augmented, constraint: "小数乘法、小数除法、解方程", legacy: true},
		{name: "undeclared_decimal_scope", source: original, problem: augmented, constraint: "只用小学方程与乘法分配律，不使用初高中术语。"},
	} {
		t.Run(test.name, func(t *testing.T) {
			msg := &adapter.Message{Content: test.source}
			if test.image {
				msg.Attachments = []adapter.Attachment{{}}
			}
			ctx := withSolveUserProblem(t.Context(), msg)
			if test.legacy {
				ctx = WithSolveProgramExecution(ctx, false)
			}
			runner := &mathProgramTestSkill{}
			solve, calls := programTestSolve(t, runner)
			_, _ = solve.Execute(ctx, map[string]any{"problem": test.problem, "constraint": test.constraint})
			if runner.calls != 0 || *calls == 0 {
				t.Fatalf("source or curriculum was overridden: program=%d model=%d", runner.calls, *calls)
			}
		})
	}
}

func (*mathProgramTestSkill) Name() string                       { return codeExecToolName }
func (*mathProgramTestSkill) Description() string                { return "controlled Python execution" }
func (*mathProgramTestSkill) Match(string) bool                  { return false }
func (*mathProgramTestSkill) ToolDefinition() llm.ToolDefinition { return llm.ToolDefinition{} }
func (s *mathProgramTestSkill) Execute(ctx context.Context, args map[string]any) (*skill.Result, error) {
	s.calls++
	if !solveGrantFromContext(ctx) || systemDispatchSource(ctx) != solveDispatchSource {
		return nil, fmt.Errorf("missing trusted execution context")
	}
	if s.forcedError != nil {
		return nil, s.forcedError
	}
	code, _ := args["code"].(string)
	command := exec.CommandContext(ctx, "python3", "-c", code)
	output, err := command.Output()
	if err != nil {
		return nil, err
	}
	if s.forgedOutput != "" {
		output = []byte(s.forgedOutput)
	}
	return &skill.Result{Content: string(output), Data: CodeExecutionReceipt{RunID: fmt.Sprintf("python-run-%d", s.calls), Status: "success", StdoutBytes: int64(len(output))}}, nil
}

func programTestSolve(t *testing.T, runner *mathProgramTestSkill) (*SolveSkill, *int) {
	t.Helper()
	registry := skill.NewRegistry()
	if err := registry.Register(runner); err != nil {
		t.Fatal(err)
	}
	e := &ReActEngine{toolExecutor: NewToolExecutor(registry, nil)}
	modelCalls := 0
	model := func(context.Context, SubAgentSpec) (SubAgentResult, error) {
		modelCalls++
		return SubAgentResult{}, errors.New("model must not compute deterministic math")
	}
	return NewSolveSkill(model, nil, WithSolveProgramExecutor(e.SolveProgramExecutor())), &modelCalls
}

func TestSolveProgramComputesSupportedMathWithoutModel(t *testing.T) {
	cases := []struct{ problem, answer string }{
		{"计算：0.6＋1/4。", "0.85"},
		{"计算 1/2+1/4，并把结果化成最简分数。", "3/4"},
		{"把 3/4:1/2 化成最简单的整数比。", "3:2"},
		{"把 0:1/2 化成最简单的整数比。", "0:1"},
		{"解方程：0.25x+0.5x=18", "24"},
		{"一个数的3/8是24，求这个数？", "64"},
		{"8的1/4的4/5是多少？", "1.6"},
		{"一个周长是300米的长方形鱼塘，长是宽的2倍。如果每平方米产鱼2.25千克，一共产鱼多少千克？", "11250千克"},
		{"小明的爸爸用玻璃做了一个棱长是6dm的正方体鱼缸。制作这个鱼缸时，至少需要玻璃多少平方米？小明在鱼缸里注入144L的水，水面高度是多少分米？", "1.8平方米；4分米"},
	}
	for _, tc := range cases {
		t.Run(tc.problem, func(t *testing.T) {
			runner := &mathProgramTestSkill{}
			solve, calls := programTestSolve(t, runner)
			result, err := solve.Execute(t.Context(), map[string]any{"problem": tc.problem})
			if err != nil {
				t.Fatal(err)
			}
			if *calls != 0 || runner.calls != 1 || result.Metadata["solve_computed"] != tc.answer || result.Metadata["solve_verification_run_id"] == "" || result.Metadata["solve_evidence"] != "numeric_exec" {
				t.Fatalf("result=%+v model=%d exec=%d", result, *calls, runner.calls)
			}
		})
	}
}

func TestSolveProgramFractionQuantitiesExecuteWithoutModelAndRespectGrade(t *testing.T) {
	for _, tc := range []struct{ problem, answer string }{
		{"一根彩带长 3/2 米，每段剪成 3/10 米，可以剪成多少段？", "5段"},
		{"食堂有60千克大米，用去了总量的 2/5，还剩多少千克？", "36千克"},
		{`一根绳子长 \(\frac{7}{3}\) 米，每段剪成 \(\frac{1}{3}\) 米，可以剪成多少段？`, "7段"},
		{`仓库有84公斤面粉，用掉了总量的 \(\frac{3}{7}\)，还剩多少千克？`, "48千克"},
	} {
		t.Run(tc.problem, func(t *testing.T) {
			runner := &mathProgramTestSkill{}
			solve, calls := programTestSolve(t, runner)
			result, err := solve.Execute(t.Context(), map[string]any{"problem": tc.problem, "grade": "六年级上", "constraint": "分数乘法、分数除法", "self_consistency": 1})
			if err != nil || result == nil || *calls != 0 || runner.calls != 1 || result.Metadata["solve_computed"] != tc.answer || result.Metadata["solve_verification_run_id"] == "" || result.Metadata["solve_evidence"] != "numeric_exec" {
				t.Fatalf("fraction quantity did not execute once: result=%+v err=%v model=%d program=%d", result, err, *calls, runner.calls)
			}
			runner = &mathProgramTestSkill{}
			solve, calls = programTestSolve(t, runner)
			result, err = solve.Execute(t.Context(), map[string]any{"problem": tc.problem, "grade": "三年级上", "constraint": "整数加法、整数乘法"})
			if err != nil || result == nil || result.Metadata["solve_verdict"] != "out_of_scope" || *calls != 0 || runner.calls != 0 {
				t.Fatalf("lower-grade constraint changed: result=%+v err=%v model=%d program=%d", result, err, *calls, runner.calls)
			}
		})
	}
}

func TestSolveProgramPreservesSourceAndCurriculum(t *testing.T) {
	runner := &mathProgramTestSkill{}
	solve, calls := programTestSolve(t, runner)
	result, err := solve.Execute(t.Context(), map[string]any{"problem": "一个数的3/8是24，求这个数？", "constraint": "整数的加法"})
	if err != nil || result.Metadata["solve_verdict"] != "out_of_scope" || runner.calls != 0 || *calls != 0 {
		t.Fatalf("out of scope=%+v err=%v", result, err)
	}
	for _, input := range []string{"1/0", "x*x=4", "一个数的3/8是24，但是又是30，求这个数？", "__import__('os').system('true')"} {
		if _, ok := compileSolveProgram(input, ""); ok {
			t.Fatalf("compiled ambiguous or unsupported input %q", input)
		}
	}
	plan, ok := compileSolveProgram("解方程：0.25x+0.5x=18", "")
	if !ok || !strings.Contains(plan.Code, "assert left(x) == right(x)") || strings.Contains(plan.Code, "print('COMPUTED: 24')") {
		t.Fatal("equation must calculate and substitute original relation")
	}
	legacy, err := solve.Execute(WithSolveProgramExecution(t.Context(), false), map[string]any{"problem": "6*7"})
	if err != nil || legacy.Metadata["solve_computed"] != "42" || legacy.Metadata["solve_verification_run_id"] != "" || runner.calls != 0 {
		t.Fatalf("legacy contract changed: result=%+v err=%v", legacy, err)
	}
}

func TestSolveProgramFailureAndUnknownNeverFallBackOrRetry(t *testing.T) {
	for _, cause := range []error{errors.New("sandbox unavailable"), context.DeadlineExceeded, context.Canceled} {
		t.Run(cause.Error(), func(t *testing.T) {
			runner := &mathProgramTestSkill{forcedError: cause}
			solve, calls := programTestSolve(t, runner)
			result, err := solve.Execute(t.Context(), map[string]any{"problem": "6*7"})
			if err == nil || result != nil || runner.calls != 1 || *calls != 0 {
				t.Fatalf("result=%+v error=%v exec=%d model=%d", result, err, runner.calls, *calls)
			}
		})
	}
	runner := &mathProgramTestSkill{forgedOutput: "COMPUTED: 43\n"}
	solve, calls := programTestSolve(t, runner)
	if result, err := solve.Execute(t.Context(), map[string]any{"problem": "6*7"}); err == nil || result != nil || *calls != 0 || runner.calls != 1 {
		t.Fatal("incorrect execution must not produce verified result")
	}
}

func TestSolveProgramExplicitDefaultEffortAndGradingUseExecution(t *testing.T) {
	for _, answer := range []string{"", "42", "41"} {
		t.Run(answer, func(t *testing.T) {
			runner := &mathProgramTestSkill{}
			solve, calls := programTestSolve(t, runner)
			result, err := solve.Execute(t.Context(), map[string]any{"problem": "6*7", "method_diversity": false, "self_consistency": 1, "student_answer": answer})
			if err != nil || *calls != 0 || runner.calls != 1 || result.Metadata["solve_verification_run_id"] == "" {
				t.Fatalf("default effort must execute once: result=%+v err=%v model=%d exec=%d", result, err, *calls, runner.calls)
			}
		})
	}
}
