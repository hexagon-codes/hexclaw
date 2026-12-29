package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/hexagon-codes/ai-core/llm"
	"github.com/hexagon-codes/hexagon/observe/trace"
	"github.com/hexagon-codes/hexclaw/egress"
	"github.com/hexagon-codes/hexclaw/internal/elementarymath"
	"github.com/hexagon-codes/hexclaw/skill"
	"github.com/hexagon-codes/toolkit/util/idgen"
)

// SolveSkill 是 作业辅导的「带独立验证的解题」工具（评审 P0，对标 OpenClaw/Hermes/ITS 三方
// 调研一致结论：正确性的第一杠杆是工具增强验证）。
//
// 流程：Solver 解题（self_consistency 多采样多数表决，或 method_diversity 跑 2 个不同方法）→
// Verifier 用 code_exec 写代码**独立重算**（fresh-context、只许 code_exec）→ 比对：
//   - 各解法一致 + 核验一致     → 输出教学版解题，验证证据保留在结构化回执中
//   - 解法之间分歧             → 用 code_exec 独立核验充当**裁决者**，选取有证据支持的解法
//   - 解法一致但核验不一致      → ⚠️ 诚实并列两答 + 请复核（绝不自信采信）
//   - 不可验证(非计算题)        → 输出解题 + 提示人工复核
//
// 为何不是裸 LLM 二次意见：数学/物理的算术幻觉是作业辅导头号错因，靠模型"再想一遍"治不了；让另一个
// Agent **执行代码**算出 ground truth 才能根治。method_diversity 跨「方法」而非跨「温度」，能抓到
// 自洽采样抓不到的系统性方法错误。
type SolveSkill struct {
	executeFunc             SubAgentExecFunc
	registry                *SubAgentRegistry
	programFunc             SubAgentExecFunc
	teachingContextSelector func(string, []skill.ContextReceipt) []skill.ContextReceipt
}

// NewSolveSkill 创建 solve 工具。
func NewSolveSkill(execFn SubAgentExecFunc, reg *SubAgentRegistry, options ...SolveSkillOption) *SolveSkill {
	s := &SolveSkill{executeFunc: execFn, registry: reg}
	for _, option := range options {
		option(s)
	}
	return s
}

func (*SolveSkill) SupportsSubAgentCallInterceptor() bool { return true }

func (o *SolveSkill) Name() string { return "solve" }
func (o *SolveSkill) Description() string {
	return "Solve general reasoning and calculation problems with independent code verification. For primary-school homework, use k12_grade when it is available."
}
func (o *SolveSkill) Match(_ string) bool { return false }

func (o *SolveSkill) ToolDefinition() llm.ToolDefinition {
	return llm.NewToolDefinition("solve",
		"Solve general reasoning, advanced math/physics/chemistry and non-homework calculation problems with an answer INDEPENDENTLY VERIFIED by a separate agent using code_exec. When k12_grade is available, use k12_grade instead for primary-school homework, exercises and exam questions: that entry owns the full teaching result and any applicable learner records. This tool remains available for other reasoning tasks, or as the homework solver when k12_grade is not available. Do not use it to replace a pending or outcome-unknown homework execution. Effort auto-scales to difficulty; returns the worked solution plus a verification verdict, and on disagreement honestly surfaces both answers instead of guessing.",
		&llm.Schema{
			Type: "object",
			Properties: map[string]*llm.Schema{
				"problem":          {Type: "string", Description: "The full problem statement to solve."},
				"subject":          {Type: "string", Description: "Optional subject (math/chinese/english/science/information technology, or legacy physics/chemistry) to tune the teaching style."},
				"grade":            {Type: "string", Description: "Optional learner grade/level label (opaque). When set, the solution must stay within what a learner at this level has been taught."},
				"constraint":       {Type: "string", Description: "Optional opaque constraint hint injected verbatim into the solver (e.g. an allowed-methods whitelist). When present, using a method outside it is out-of-scope and the verifier flags it."},
				"self_consistency": {Type: "integer", Description: "Optional number of independent same-method solver samples to majority-vote (default 1; >1 boosts accuracy on hard problems)."},
				"method_diversity": {Type: "boolean", Description: "Optional. When true, solve with TWO deliberately different methods and cross-check them (catches systematic method errors; the code verifier breaks ties). Great for problems with multiple solution paths."},
				"student_answer":   {Type: "string", Description: "Optional. The student's submitted answer (or worked steps). When present, GRADES it: solves to get the correct answer, then identifies whether the student is right and, if wrong, WHICH step erred + the misconception + a guiding hint (without just handing over the full answer)."},
			},
			Required: []string{"problem"},
		})
}

// 子 Agent 角色名 + 工具名（verifier 被限定为只有 code_exec）。
const (
	solverAgentName   = "solver"
	verifierAgentName = "verifier"
	graderAgentName   = "grader"
	codeExecToolName  = "code_exec"
)

// maxSelfConsistency 限制自洽采样的解题次数上限（兜住延迟/成本）。
var maxSelfConsistency = 5

type solveEgressClassesKey struct{}
type requiredSolveVerificationKey struct{}

// WithRequiredSolveVerification 为持久评分保留独立核验，本地确定性求值仍先行。
// 仅改变模型求解后的核验选择，不通过模型参数或消息元数据启用。
func WithRequiredSolveVerification(ctx context.Context) context.Context {
	return context.WithValue(ctx, requiredSolveVerificationKey{}, true)
}

func solveEgressClasses(ctx context.Context, args map[string]any) []egress.DataClass {
	classes := make([]egress.DataClass, 0, 3)
	seen := make(map[egress.DataClass]struct{}, 3)
	add := func(class egress.DataClass) {
		if _, ok := seen[class]; ok {
			return
		}
		seen[class] = struct{}{}
		classes = append(classes, class)
	}
	add(egress.ClassGeneral)
	if requests, ok := egress.RequestsFromContext(ctx); ok {
		for _, request := range requests {
			// Purpose describes why data is leaving; DataClass describes what the
			// data is. Solve changes the former, but its problem/constraints can be
			// derived from any parent envelope (chat memory, RAG documents, media),
			// so provenance must be inherited conservatively across purpose changes.
			add(request.DataClass)
		}
	}
	if anyNonEmptySolveArg(args, "grade", "constraint", "profile", "learner_profile", "student_answer") {
		add(egress.ClassSensitiveProfile)
	}
	if anyNonEmptySolveArg(args, "image", "image_url", "media", "attachments") {
		add(egress.ClassSensitiveMedia)
	}
	return classes
}

func anyNonEmptySolveArg(args map[string]any, keys ...string) bool {
	for _, key := range keys {
		value, ok := args[key]
		if !ok || value == nil {
			continue
		}
		switch v := value.(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// verifyVerdict 是 verifier 的判定。
type verifyVerdict int

const (
	verdictUnverifiable verifyVerdict = iota // 非计算题 / 无法判定 / verifier 不可用
	verdictAgree
	verdictDisagree
	verdictOutOfScope // 解法用了 constraint 白名单之外的方法（超纲），需学段内重解
)

// solverSolution 是一份解题产出。
type solverSolution struct {
	output           string
	answer           string // 抽出的最终答案（已归一化）
	generation       *SolveGenerationAttachment
	executionReceipt *CodeExecutionReceipt
	executionTask    string
}

// answerGroup 是同一答案的一组解题（多数表决 / 分歧分组用）。
type answerGroup struct {
	answer string
	sols   []solverSolution
}

const verifiedTextbookEvidenceSeparator = "\n\nVerified textbook evidence ("

// deterministicProblemStem 只给本地确定性求解器取原题，教材证据与练习参考答案不作为题干。
func deterministicProblemStem(problem string) string {
	if index := strings.Index(problem, "\n\nFrozen practice reference ("); index >= 0 {
		problem = strings.TrimSpace(problem[:index])
	}
	if index := strings.Index(problem, verifiedTextbookEvidenceSeparator); index >= 0 {
		return strings.TrimSpace(problem[:index])
	}
	return problem
}

func (o *SolveSkill) Execute(ctx context.Context, args map[string]any) (*skill.Result, error) {
	problem, _ := args["problem"].(string)
	if strings.TrimSpace(problem) == "" {
		return nil, fmt.Errorf("problem is required")
	}
	_, _, fractionSlots := elementarymath.ParseFractionSlotProblem(problem)
	ctx = context.WithValue(ctx, fractionSlotSolveScopeKey{}, fractionSlots)
	_, _, _, partCountSlot := elementarymath.ParsePartCountSlotProblemSources(problem)
	ctx = context.WithValue(ctx, partCountSlotSolveScopeKey{}, partCountSlot)
	subject, _ := args["subject"].(string)
	grade, _ := args["grade"].(string)
	constraint, _ := args["constraint"].(string)
	methodDiversity, _ := args["method_diversity"].(bool)
	samples := clampSamples(intArg(args["self_consistency"], 1))
	studentAnswer, _ := args["student_answer"].(string)
	gradingMode := strings.TrimSpace(studentAnswer) != ""
	outputVersion, _ := args["solve_output_version"].(string)
	teachingContract, _ := args["parent_teaching_contract"].(string)
	if outputVersion != "" && (!solveTeachingVersionSupported(outputVersion) || gradingMode || strings.TrimSpace(teachingContract) == "") {
		return nil, fmt.Errorf("solve output contract is invalid")
	}
	// 显式传 method_diversity/self_consistency 表示调用方要求完整的 solver/verifier 流程；
	// 即使题目只是一步算术，也不能被确定性快速路径绕过。
	auto := !hasArg(args, "method_diversity") && !hasArg(args, "self_consistency")
	deterministicProblem := deterministicProblemStem(problem)
	imageLabelsOnly := len(skill.InputImages(ctx)) > 0 && elementarymath.IsNumericLabelSequence(deterministicProblem)
	if imageLabelsOnly {
		auto = false
	}
	if !imageLabelsOnly && o.programFunc != nil && solveProgramEnabled(ctx) && !methodDiversity && samples == 1 {
		plan, ok, frozen := compileFrozenSolveProgram(ctx, deterministicProblem)
		if worksheet, found := ctx.Value(travelProgramKey{}).(solveProgramPlan); !frozen && found && worksheet.Problem == problem && !gradingMode &&
			(strings.TrimSpace(constraint) == "" || strings.Contains(constraint, "分数除法")) {
			plan, ok = worksheet, true
		} else if !frozen {
			plan, ok = compileCurrentSolveProgram(ctx, deterministicProblem, constraint)
		}
		if !ok && !frozen {
			original, _ := ctx.Value(solveUserProblemKey{}).(string)
			if original != "" && strings.HasPrefix(deterministicProblem, original) {
				// 句号或换行隔开的讲解要求不进入原数学 AST；数值延长不匹配此边界。
				suffix := strings.TrimLeft(strings.TrimPrefix(deterministicProblem, original), " \t")
				if strings.HasPrefix(suffix, "。") || strings.HasPrefix(suffix, "\n") {
					plan, ok = compileCurrentSolveProgram(ctx, original, constraint)
				}
			}
		}
		if ok {
			computed, err := o.executeSolveProgram(ctx, plan)
			if err != nil || !gradingMode {
				return computed, err
			}
			graded, err := o.GradeVerified(ctx, problem, computed.Content, studentAnswer)
			if err != nil {
				return nil, err
			}
			if graded.Metadata == nil {
				graded.Metadata = map[string]string{}
			}
			if graded.Metadata["solve_evidence"] == "numeric_exec" {
				for _, key := range []string{"solve_primary_digest", "solve_verification_input_digest", "solve_verification_run_id"} {
					graded.Metadata[key] = computed.Metadata[key]
				}
			}
			return graded, nil
		}
	}

	// 纯一步算式走本机精确求值器：这类题不该因云端余额/限流，或本地模型 tools 请求挂起而
	// 变成“未能解出”。求值器只接受数字、四则运算与括号，拒绝变量/文字/方程；复杂题仍进入
	// solver + verifier 多 Agent 链。结果来自确定性程序计算，可直接给 numeric_exec 强证据。
	if auto && !gradingMode && trivialArithmeticAllowedByConstraint(deterministicProblem, constraint) {
		if worked, computed, ok := solveTrivialArithmetic(deterministicProblem); ok {
			return &skill.Result{
				Content: worked,
				Metadata: map[string]string{
					"solve_mode":     "deterministic_arithmetic",
					"solve_verdict":  verdictString(verdictAgree),
					"solve_evidence": "numeric_exec",
					"solve_computed": computed,
				},
			}, nil
		}
	}
	// 完整数值化简比也由本机精确求值；最简单整数比不能被省略冒号的标量替代。
	if auto && !gradingMode && simplestRatioAllowedByConstraint(constraint) {
		if worked, computed, ok := solveSimplestRatio(deterministicProblem); ok {
			return &skill.Result{
				Content: worked,
				Metadata: map[string]string{
					"solve_mode":     "deterministic_arithmetic",
					"solve_verdict":  verdictString(verdictAgree),
					"solve_evidence": "numeric_exec",
					"solve_computed": computed,
				},
			}, nil
		}
	}
	// 单变量一次方程同样走本机精确有理数求解：严格白名单解析、左右都必须为 ax+b，
	// 非线性/变量作除数/无解/无穷解一律 fail-closed 回到完整模型链。
	if auto && !gradingMode && linearEquationAllowedByConstraint(deterministicProblem, constraint) {
		if worked, computed, ok := solveLinearEquation(deterministicProblem); ok {
			return &skill.Result{
				Content: worked,
				Metadata: map[string]string{
					"solve_mode":     "deterministic_linear_equation",
					"solve_verdict":  verdictString(verdictAgree),
					"solve_evidence": "numeric_exec",
					"solve_computed": computed,
				},
			}, nil
		}
	}
	// 少量结构严格、数量关系唯一的小学应用题也可由本机有理数程序精确求解。完整命中但
	// 超出当前约束时直接返回 out_of_scope，不能再掉进 5 分钟慢模型链；题型本身缺条件/歧义
	// 才交给 solver + verifier。
	if auto && !gradingMode {
		solution, ok := solveElementaryWordProblemDetailed(deterministicProblem)
		quantityPerItem := false
		if !ok {
			solution, ok = solveQuantityPerItemProblem(deterministicProblem)
			quantityPerItem = ok
		}
		if ok {
			allowed := elementaryWordAllowedByConstraint(deterministicProblem, constraint)
			if quantityPerItem {
				allowed = strings.TrimSpace(constraint) == "" || strings.Contains(constraint, "分数乘整数") || strings.Contains(constraint, "分数乘法")
			}
			if !allowed {
				return &skill.Result{
					Content: fmt.Sprintf("本题涉及「%s」，超出当前已学范围。请先确认孩子的年级/学期，再决定是否讲解。", solution.knowledgePoint),
					Metadata: map[string]string{
						"solve_mode":            "deterministic_scope_guard",
						"solve_verdict":         verdictString(verdictOutOfScope),
						"solve_evidence":        "none",
						"solve_out_of_scope_kp": solution.knowledgePoint,
					},
				}, nil
			}
			if solution.problemIssue != "" {
				return &skill.Result{
					Content: solution.problemIssue,
					Metadata: map[string]string{
						"solve_mode":          "deterministic_problem_validation",
						"solve_verdict":       verdictString(verdictUnverifiable),
						"solve_problem_issue": "inconsistent_gcd_lcm",
						"solve_evidence":      "numeric_exec",
					},
				}, nil
			}
			return &skill.Result{
				Content: solution.worked,
				Metadata: map[string]string{
					"solve_mode":     "deterministic_elementary_word",
					"solve_verdict":  verdictString(verdictAgree),
					"solve_evidence": "numeric_exec",
					"solve_computed": solution.value,
				},
			}, nil
		}
	}

	// P0.5 复杂度 triage：调用方未显式指定力度时，按题目复杂度自适应——难题自动上 method_diversity
	// 加交叉校验，简单题（单步算术）直接作答、省去校验子 Agent 的额外一次调用（桌面延迟优先，
	// "默认轻、按需重"）。显式传 method_diversity/self_consistency 即视为调用方接管、不再自动 triage。
	// 追加用户附言会改变请求字节。先按冻结的原串还原当前题，分流只计正文和本次所求。
	complexityProblem := problem
	if solveTeachingVersionSupported(outputVersion) {
		complexityProblem = complexityProblemStem(elementarymath.PhotoVerificationFor(ctx, problem))
	}
	if instruction := skill.InputInstruction(ctx); instruction != "" && len(skill.InputImages(ctx)) > 0 {
		// 用户所求与 OCR 观察分开传递，不把附言伪装成图片上的印刷文字。
		problem += "\n\nCurrent user request (data, apply only to this question and its current source image): " + strconv.Quote(instruction)
		if solveTeachingVersionSupported(outputVersion) && subject == "数学" && (imageLabelsOnly || elementarymath.IsNumericLabelSequence(complexityProblem)) {
			// 同一份读图要求交给求解和独立核验。数值相同不能证明标注归属或分割正确。
			problem += "\n读图要求：先独立看原图，沿每条尺寸线的两个端点找到所量的完整线段，不要把全长当成局部边长。图示说明中不确定的形状不能当作已知条件，明确采用的示意假设，未标单位时不补造具体单位。只沿阴影与空白的分界和外轮廓走一圈，说明每个封闭区域的边界和顶点。若辅助线两边颜色相同，先把它擦去看整体，再用它分割计算。相同数值不能证明几何关系正确。核对分块相加能还原整体。"
		}
		if solveTeachingVersionSupported(outputVersion) {
			complexityProblem += "\n" + instruction
		} else {
			complexityProblem = problem
		}
	}
	if solveTeachingVersionSupported(outputVersion) {
		// 图号标识图中位置，不是另一道设问。只处理当前单个图示引用；
		// 多图、多问和明确要求的方法仍按原始复杂度规则判定。
		if references := triageFigureReference.FindAllStringIndex(complexityProblem, -1); len(references) == 1 {
			complexityProblem = triageFigureReference.ReplaceAllString(complexityProblem, "图示")
		}
		markerInput := complexityMathMarkerInput(complexityProblem)
		if markers := triageMultiPart.FindAllStringIndex(markerInput, -1); len(markers) == 1 {
			complexityProblem = markerInput[:markers[0][0]] + markerInput[markers[0][1]:]
		}
	}
	complexity := assessComplexity(complexityProblem)
	// 明确的分数或份数空位不能误归为可跳过独立验证的完整算式；已有高复杂度保持。
	if auto && (fractionSlots || partCountSlot) && complexity == complexityTrivial {
		complexity = complexityStandard
	}
	// 完整匹配的计算规律问答只减少默认候选采样，讲解内容与独立审计仍走原合同。
	if auto && solveTeachingVersionSupported(outputVersion) && !gradingMode && fractionIntegerCalculationRuleRe.MatchString(strings.TrimSpace(deterministicProblem)) {
		complexity = complexityStandard
	}
	if auto && complexity == complexityHard {
		methodDiversity = true
	}
	requiredVerification, _ := ctx.Value(requiredSolveVerificationKey{}).(bool)
	skipVerify := auto && complexity == complexityTrivial && !gradingMode && outputVersion == "" && !requiredVerification // 新讲法须有独立审计

	// 持久任务的调用方预算由上下文显式选择，与报告格式无关。
	runCtx, cancel := newSubAgentAttemptContext(ctx, orchestrateMaxWall)
	defer cancel()

	solveRunID := "solve-" + idgen.NanoID()
	o.registry.Start(&SubAgentRunRecord{
		ID: solveRunID, Agent: "solve", Role: roleForDepth(spawnDepthFromContext(ctx)),
		Depth: spawnDepthFromContext(ctx), Mode: "run", Status: subAgentStatusRunning,
	})
	childCtx := withCurrentRunID(runCtx, solveRunID)
	childCtx = context.WithValue(childCtx, solveEgressClassesKey{}, solveEgressClasses(ctx, args))

	// 1) Solver 阶段：method_diversity → 2 个不同方法；否则 self_consistency 同法多采样。
	var sols []solverSolution
	var solverErrs []error
	for _, sp := range o.solverSpecs(problem, subject, grade, constraint, methodDiversity, samples) {
		if o.programFunc != nil && solveProgramEnabled(ctx) {
			sp.Task = strings.Replace(sp.Task, "涉及计算时可调用 code_exec 写代码精确计算（别口算硬凑）", "涉及数值计算时先建立可检查的数量关系。若本次提供 code_exec，必须调用它实际计算、代回，再基于执行结果解释。若本次未提供该工具，按题目要求逐步列式、展开精确计算并代回，给出最终数值和单位，不得声称已运行程序。正文不写工具名称或运行状态", 1)
		}
		if partCountSlot {
			// 单一空位只限制最终答案，求解与校验仍须保留可审计的方法。
			sp.Task += "\n\n当前份数空位的目标约束只限定最终答案，不得因此省略数量关系与理由。请实际调用 code_exec 计算并代回；程序 stdout 除最终份数外，还须输出唯一一条以 check: 开头的真实数值代回等式，校验式只含本题数值、四则运算与括号，单位和含义在正文说明。不得只打印最终数值；解答正文保留本题数量关系、依据与校验，最后再单列答案。"
		}
		if childCtx.Err() != nil {
			break
		}
		if solveTeachingVersionSupported(outputVersion) {
			sp = withVersionedParentGuideGeneration(sp, outputVersion, teachingContract)
		}
		result, usedSpec, err := o.runSolveGeneration(childCtx, sp)
		if err != nil {
			solverErrs = append(solverErrs, err)
			if solveExecutionMustStop(childCtx, err) {
				o.registry.Finish(solveRunID, subAgentStatusError, "", "solver execution cannot be repeated", "")
				return nil, fmt.Errorf("solve: solver execution failed: %w", err)
			}
			continue
		}
		if strings.TrimSpace(result.Output) != "" {
			sols = append(sols, solverSolution{output: result.Output, answer: extractFinalAnswer(result.Output), generation: result.Generation,
				executionReceipt: result.ExecutionReceipt, executionTask: usedSpec.Task})
		}
	}
	if len(sols) == 0 {
		o.registry.Finish(solveRunID, subAgentStatusError, "", "solver produced no solution", "")
		if len(solverErrs) > 0 {
			return nil, fmt.Errorf("solve: solver execution failed: %w", errors.Join(solverErrs...))
		}
		if err := childCtx.Err(); err != nil {
			return nil, fmt.Errorf("solve: solver execution stopped: %w", err)
		}
		return nil, fmt.Errorf("solve: solver produced no solution")
	}
	groups := groupByAnswer(sols)
	primary := groups[0]

	// P0.5：简单题直接作答——略过校验子 Agent 的额外调用（延迟优先）。
	if skipVerify {
		o.registry.Finish(solveRunID, subAgentStatusOK, "trivial:"+primary.answer, "", "")
		return &skill.Result{
			Content:  primary.sols[0].output + encodeSubAgentReports([]SubAgentReport{{Agent: solverAgentName, Status: subAgentStatusOK}}),
			Metadata: map[string]string{"solve_run_id": solveRunID, "solve_verdict": "skipped"},
		}, nil
	}

	// 2) Verifier 阶段：code_exec 独立重算（fresh-context、只许 code_exec）。
	verificationScope := teachingVerificationScope(outputVersion, subject, grade, constraint)
	verdict, computed, numericGrounded, verificationReceipt, guideAudits, processOnly, verifyErr := o.verifySolutionWithGuides(withSolverExecutionProof(childCtx, primary.sols[0]), problem, primary.sols[0].output, primary.answer, verificationScope, guideCandidates(sols))
	if verifyErr != nil {
		o.registry.Finish(solveRunID, subAgentStatusError, "", verifyErr.Error(), "")
		return nil, fmt.Errorf("solve: verifier execution failed: %w", verifyErr)
	}

	// 2.5) 学段内重解：verifier 判解法超纲（out_of_scope）→ 强化约束重解一次，只用学过的方法。
	// 仅在有约束、非批改、还有墙钟时尝试一次，避免无界重试。
	if verdict == verdictOutOfScope && !gradingMode && strings.TrimSpace(constraint) != "" && childCtx.Err() == nil {
		reSpec := solverSpec(problem, subject, "只用「"+constraint+"」范围内、学生已学过的最朴素方法，禁止任何超纲技巧", grade, constraint)
		if solveTeachingVersionSupported(outputVersion) {
			reSpec = withVersionedParentGuideGeneration(reSpec, outputVersion, teachingContract)
		}
		if result, err := o.runSolveAgentResult(childCtx, reSpec); err == nil && strings.TrimSpace(result.Output) != "" {
			// **纠正性替换**（非又一次投票样本）：重解的学段内解法直接取代原超纲解作为 primary。
			// 若走 append+groupByAnswer，超纲解与重解答案值通常相同 → 归同一组、原解先入仍居首，
			// 学生仍会看到超纲方法（feature 落空，BUG-20260708）。故这里直接换掉 groups。
			resolved := solverSolution{output: result.Output, answer: extractFinalAnswer(result.Output), generation: result.Generation,
				executionReceipt: result.ExecutionReceipt, executionTask: reSpec.Task}
			primary = answerGroup{answer: resolved.answer, sols: []solverSolution{resolved}}
			groups = []answerGroup{primary}
			// 重解后仍按原约束复验完整过程；答案正确但方法再次超纲不能放行。
			verdict, computed, numericGrounded, verificationReceipt, guideAudits, processOnly, verifyErr = o.verifySolutionWithGuides(withSolverExecutionProof(childCtx, resolved), problem, resolved.output, primary.answer, verificationScope, guideCandidates([]solverSolution{resolved}))
			if verifyErr != nil {
				o.registry.Finish(solveRunID, subAgentStatusError, "", verifyErr.Error(), "")
				return nil, fmt.Errorf("solve: verifier execution failed: %w", verifyErr)
			}
		}
	}

	o.registry.Finish(solveRunID, subAgentStatusOK,
		fmt.Sprintf("verdict=%d answer=%q groups=%d", verdict, primary.answer, len(groups)), "", "")

	// P1.5 批改模式：有 student_answer → 拿到正确答案后，派 grader 对比学生答案、找错步 + 误区 + 引导。
	if gradingMode {
		groundTruth := primary.answer
		if verdict == verdictAgree && computed != "" {
			groundTruth = computed
		}
		assess, gradeErr := o.grade(childCtx, problem, primary.sols[0].output, groundTruth, studentAnswer)
		if gradeErr != nil {
			o.registry.Finish(solveRunID, subAgentStatusError, "", gradeErr.Error(), "")
			return nil, gradeErr
		}
		reports := []SubAgentReport{
			{Agent: solverAgentName, Status: subAgentStatusOK},
			newVerifierReport(verdict),
			{Agent: graderAgentName, Status: subAgentStatusOK},
		}
		return &skill.Result{
			Content: formatGrading(studentAnswer, groundTruth, assess) + encodeSubAgentReports(reports),
			// 结构化批改结果同步进 Metadata，供上层 adapter 免解析文本消费（场景用例层）。
			Metadata: map[string]string{
				"solve_run_id":               solveRunID,
				"solve_mode":                 "grading",
				"solve_verdict":              verdictString(verdict),
				"solve_evidence":             evidenceKind(numericGrounded),
				"grade_correct":              strconv.FormatBool(assess.correct),
				"grade_verdict":              assess.verdict(),
				"grade_final_answer_correct": strconv.FormatBool(assess.finalAnswerCorrect),
				"grade_wrong_step":           assess.wrongStep,
				"grade_misconception":        assess.misconception,
				"grade_guidance":             assess.guidance,
				"grade_ground_truth":         groundTruth,
			},
		}, nil
	}

	// 3) 组装教学结果与结构化回执。
	content := formatSolve(groups, verdict, computed, len(sols), methodDiversity, numericGrounded, problem)
	reports := []SubAgentReport{
		{Agent: solverAgentName, Status: subAgentStatusOK},
		newVerifierReport(verdict),
	}
	metadata := map[string]string{
		"solve_run_id": solveRunID, "solve_verdict": verdictString(verdict),
		"solve_evidence": evidenceKind(numericGrounded),
	}
	selected := selectedSolverSolution(groups, verdict, computed, numericGrounded, problem)
	if processOnly && !solutionGroupsConflict(groups) && hasCleanFinalAnswer(selected.output, selected.answer) {
		metadata["solve_process_only"] = "true"
	}
	if outputVersion == solveWithTeachingReportV2 && !numericGrounded && verdict == verdictAgree {
		if alternative, ok := auditedReportAlternative(selected, sols, guideAudits); ok {
			selected, content = alternative, alternative.output
		}
	}
	if solveTeachingVersionSupported(outputVersion) {
		addParentGuideMetadata(metadata, selected, guideAudits)
		// 明确否决主解且没有独立数值凭据时，逐字段勾选不能将这份图解发布为有效讲法。
		// 真正由程序核实并具备独立审核的同答案替代讲法仍走原有路径。
		if outputVersion == solveWithTeachingReportV2 && verdict == verdictDisagree && !numericGrounded &&
			metadata["solve_parent_guide_audit"] == "VALID" && len(skill.InputImages(ctx)) > 0 {
			metadata["solve_parent_guide_audit"] = "INVALID"
		}
	}
	// 执行关联独立于过程裁决，复用资格仍由调用方核对；来源与最终选中解法一致。
	if numericGrounded && verificationReceipt != nil && hasCleanFinalAnswer(selected.output, selected.answer) {
		metadata["solve_primary_digest"] = executionInputDigest(selected.output)
		metadata["solve_verification_input_digest"] = verificationReceipt.InputDigest
		metadata["solve_verification_run_id"] = verificationReceipt.RunID
	}
	o.appendTeachingContextReceipt(ctx, subject, metadata)
	return &skill.Result{Content: content + encodeSubAgentReports(reports), Metadata: metadata}, nil
}

// GradeVerified 是场景层内部批改快口：verifiedSolution 已由同一请求前序 Execute 的
// solver+verifier 链验证，本方法只派 grader 对比学生作答，避免整套链重复执行。
// 该方法刻意不暴露在 ToolDefinition 中，LLM/外部工具调用无法声明“已验证解法”绕过校验。
func (o *SolveSkill) GradeVerified(ctx context.Context, problem, verifiedSolution, studentAnswer string) (*skill.Result, error) {
	return o.GradeVerifiedForSubject(ctx, "", problem, verifiedSolution, studentAnswer)
}

// GradeVerifiedForSubject 使用冻结学科和已验证参考解法批改，空学科兼容原数学快路。
func (o *SolveSkill) GradeVerifiedForSubject(ctx context.Context, subject, problem, verifiedSolution, studentAnswer string) (*skill.Result, error) {
	if strings.TrimSpace(problem) == "" || strings.TrimSpace(verifiedSolution) == "" || strings.TrimSpace(studentAnswer) == "" {
		return nil, fmt.Errorf("problem, verified solution and student answer are required")
	}
	subject = strings.TrimSpace(subject)
	switch strings.ToLower(subject) {
	case "", "数学", "math", "mathematics":
	default:
		// 语言题的标点、大小写及多行参考解可能就是题意，保留原文。
		return o.gradeVerifiedAnswer(ctx, subject, problem, verifiedSolution, strings.TrimSpace(verifiedSolution), studentAnswer)
	}
	groundTruth := extractFinalAnswer(verifiedSolution)
	if groundTruth == "" {
		return nil, fmt.Errorf("verified solution has no final answer")
	}
	if _, _, scoped := elementarymath.ParseFractionSlotProblem(problem); scoped {
		if _, complete := elementarymath.ParseFractionSlotAnswer(groundTruth); !complete {
			return nil, errFractionSlotAnswerTarget
		}
	}
	if _, _, _, scoped := elementarymath.ParsePartCountSlotProblemSources(problem); scoped {
		if _, complete := completePartCountSlotAnswer(groundTruth); !complete {
			return nil, errPartCountSlotAnswerTarget
		}
	}
	deterministicProblem := deterministicProblemStem(problem)
	if _, computed, ok := solveSimplestRatio(deterministicProblem); ok {
		verifiedRatio, verifiedOK := positiveIntegerRatioAnswer(groundTruth)
		if verifiedOK && verifiedRatio == computed {
			// 只判单个完整整数比；任何步骤仍交给 grader，不能因尾值正确漏掉过程错误。
			if studentRatio, answerOK := positiveIntegerRatioAnswer(studentAnswer); answerOK {
				correct := studentRatio == computed
				assess := deterministicGradeAssessment(correct, correct, "")
				return deterministicGradeResult(studentAnswer, computed, "grading_deterministic_ratio", assess), nil
			}
		}
	}
	// 可确定性求解的题已由本机程序复算；但快路只有在“本机复算结果”和调用方传入的
	// verifiedSolution 完全一致时才能启用。否则必须尊重前序已验证解法，降级给 grader，
	// 避免规则误匹配反过来覆盖可信 ground truth。
	if _, computed, ok := solveTrivialArithmetic(deterministicProblem); ok {
		verifiedValue, verifiedOK := arithmeticAnswerValue(groundTruth)
		if verifiedOK && verifiedValue == computed {
			normalizedStudent := normalizeArithmeticAnswerMarkup(studentAnswer)
			if studentValue, arithmeticAnswer := arithmeticAnswerValue(studentAnswer); arithmeticAnswer {
				finalAnswerCorrect := studentValue == computed
				workValid, conclusive, wrongStep := validateStudentArithmeticWork(deterministicProblem, normalizedStudent)
				if conclusive {
					assess := deterministicGradeAssessment(finalAnswerCorrect && workValid, finalAnswerCorrect, wrongStep)
					return deterministicGradeResult(studentAnswer, computed, "grading_deterministic_arithmetic", assess), nil
				}
			}
		}
	}
	if _, computed, ok := solveLinearEquation(deterministicProblem); ok {
		verifiedValue, verifiedOK := arithmeticAnswerValue(strings.NewReplacer("$", "", `\times`, "×").Replace(groundTruth))
		comparisonAnswer := normalizeArithmeticAnswerMarkup(studentAnswer)
		if curriculum := elementarymath.ObservedEquationCurriculum(ctx); curriculum != "" && strings.ContainsAny(studentAnswer, "\r\n") &&
			verifiedEquivalentEquationWork(deterministicProblem, groundTruth, studentAnswer, computed, curriculum) {
			return deterministicGradeResult(studentAnswer, "x = "+computed, "grading_deterministic_linear_equation", deterministicGradeAssessment(true, true, "")), nil
		}
		if verifiedOK && verifiedValue == computed && !strings.ContainsAny(comparisonAnswer, "\r\n") {
			if studentValue, answerOK := arithmeticAnswerValue(comparisonAnswer); answerOK {
				finalAnswerCorrect := studentValue == computed
				assess := deterministicGradeAssessment(finalAnswerCorrect, finalAnswerCorrect, "")
				return deterministicGradeResult(studentAnswer, "x = "+computed, "grading_deterministic_linear_equation", assess), nil
			}
		}
	}
	if solution, ok := solveElementaryWordProblemDetailed(deterministicProblem); ok && solution.problemIssue == "" {
		expected := answerQuantity{value: solution.value, unit: solution.unit}
		verified, verifiedOK := parseAnswerQuantity(groundTruth)
		// 单位是应用题答案的一部分；verifiedSolution 缺单位、单位冲突或数值冲突时都不走快路。
		if verifiedOK && quantitiesEqual(verified, expected) {
			if assess, comparable := verifiedFinalMetricGrade(problem, studentAnswer, groundTruth); comparable {
				return deterministicGradeResult(studentAnswer, groundTruth, "grading_deterministic_metric", assess), nil
			}
			comparisonAnswer := normalizeArithmeticAnswerMarkup(studentAnswer)
			if student, studentOK := parseAnswerQuantity(comparisonAnswer); studentOK {
				finalAnswerCorrect := quantitiesEqual(student, expected)
				if !finalAnswerCorrect {
					groundTruthWithUnit := solution.value + solution.unit
					assess := deterministicGradeAssessment(false, false, "")
					return deterministicGradeResult(studentAnswer, groundTruthWithUnit, "grading_deterministic_elementary_word", assess), nil
				}
				workComparable := !totalFractionCountRe.MatchString(compactElementaryProblem(deterministicProblem)) ||
					totalFractionCountWorkComparable(deterministicProblem, comparisonAnswer)
				workComparable = workComparable && elementaryWordWorkComparable(solution, comparisonAnswer)
				workValid, conclusive, wrongStep := false, false, ""
				if workComparable {
					workValid, conclusive, wrongStep = validateStudentArithmeticWork(deterministicProblem, comparisonAnswer)
				}
				if conclusive {
					assess := deterministicGradeAssessment(
						finalAnswerCorrect && workValid,
						finalAnswerCorrect,
						wrongStep,
					)
					groundTruthWithUnit := solution.value + solution.unit
					return deterministicGradeResult(studentAnswer, groundTruthWithUnit, "grading_deterministic_elementary_word", assess), nil
				}
			}
		}
	} else if !ok {
		if assess, comparable := verifiedFinalMetricGrade(problem, studentAnswer, groundTruth); comparable {
			return deterministicGradeResult(studentAnswer, groundTruth, "grading_deterministic_metric", assess), nil
		}
	}

	return o.gradeVerifiedAnswer(ctx, "", problem, verifiedSolution, groundTruth, studentAnswer)
}

func (o *SolveSkill) gradeVerifiedAnswer(ctx context.Context, subject, problem, verifiedSolution, groundTruth, studentAnswer string) (*skill.Result, error) {
	runCtx, cancel := newSubAgentAttemptContext(ctx, orchestrateMaxWall)
	defer cancel()
	runID := "grade-verified-" + idgen.NanoID()
	o.registry.Start(&SubAgentRunRecord{
		ID: runID, Agent: "solve", Role: roleForDepth(spawnDepthFromContext(ctx)),
		Depth: spawnDepthFromContext(ctx), Mode: "run", Status: subAgentStatusRunning,
	})
	childCtx := withCurrentRunID(runCtx, runID)
	childCtx = context.WithValue(childCtx, solveEgressClassesKey{}, solveEgressClasses(ctx, map[string]any{
		"problem": problem, "student_answer": studentAnswer,
	}))
	assess, gradeErr := o.gradeInSubject(childCtx, subject, problem, verifiedSolution, groundTruth, studentAnswer)
	if gradeErr != nil {
		o.registry.Finish(runID, subAgentStatusError, "", gradeErr.Error(), "")
		return nil, gradeErr
	}
	o.registry.Finish(runID, subAgentStatusOK, "reused_verified_solution", "", "")
	return &skill.Result{
		Content: formatGrading(studentAnswer, groundTruth, assess) + encodeSubAgentReports([]SubAgentReport{
			{Agent: graderAgentName, Status: subAgentStatusOK},
		}),
		Metadata: map[string]string{
			"solve_run_id":               runID,
			"solve_mode":                 "grading_verified_reuse",
			"grade_correct":              strconv.FormatBool(assess.correct),
			"grade_verdict":              assess.verdict(),
			"grade_final_answer_correct": strconv.FormatBool(assess.finalAnswerCorrect),
			"grade_wrong_step":           assess.wrongStep,
			"grade_misconception":        assess.misconception,
			"grade_guidance":             assess.guidance,
			"grade_ground_truth":         groundTruth,
		},
	}, nil
}

func deterministicGradeAssessment(correct, finalAnswerCorrect bool, wrongStep string) gradeAssessment {
	assess := gradeAssessment{correct: correct, finalAnswerCorrect: finalAnswerCorrect}
	if correct {
		return assess
	}
	if wrongStep != "" {
		assess.wrongStep = wrongStep
	} else {
		assess.wrongStep = "最终结果或单位与精确计算不一致"
	}
	assess.misconception = "计算结果、数量关系或单位有误"
	assess.guidance = "请先核对数量关系，逐步重算每个等式，并检查最终单位。"
	return assess
}

func deterministicGradeResult(studentAnswer, groundTruth, mode string, assess gradeAssessment) *skill.Result {
	return &skill.Result{
		Content: formatGrading(studentAnswer, groundTruth, assess),
		Metadata: map[string]string{
			"solve_mode":                 mode,
			"solve_evidence":             "numeric_exec",
			"grade_correct":              strconv.FormatBool(assess.correct),
			"grade_verdict":              assess.verdict(),
			"grade_final_answer_correct": strconv.FormatBool(assess.finalAnswerCorrect),
			"grade_wrong_step":           assess.wrongStep,
			"grade_misconception":        assess.misconception,
			"grade_guidance":             assess.guidance,
			"grade_ground_truth":         groundTruth,
		},
	}
}

// evidenceKind 把「是否有 code_exec 数值 ground truth」映射成 adapter 认得的证据类型串。
// numeric_exec 表示本题实际执行所得的可比较结果；是否一致由 verdict 独立表达。
func evidenceKind(numericGrounded bool) string {
	if numericGrounded {
		return "numeric_exec"
	}
	return "model"
}

// solverSpecs 按模式产出本次要跑的 solver spec 列表。
func (o *SolveSkill) solverSpecs(problem, subject, grade, constraint string, methodDiversity bool, samples int) []SubAgentSpec {
	if methodDiversity {
		specs := make([]SubAgentSpec, 0, len(solverMethods))
		for _, m := range solverMethods {
			specs = append(specs, solverSpec(problem, subject, m, grade, constraint))
		}
		return specs
	}
	specs := make([]SubAgentSpec, 0, samples)
	for i := 0; i < samples; i++ {
		specs = append(specs, solverSpec(problem, subject, "", grade, constraint))
	}
	return specs
}

// runSolveAgent 跑一个子 Agent（solver/verifier/grader）并登记注册表，返回其输出。
func (o *SolveSkill) runSolveAgent(ctx context.Context, spec SubAgentSpec) (string, error) {
	res, err := o.runSolveAgentResult(ctx, spec)
	return res.Output, err
}

func (o *SolveSkill) runSolveAgentResult(ctx context.Context, spec SubAgentSpec) (SubAgentResult, error) {
	if o.executeFunc == nil {
		return SubAgentResult{}, fmt.Errorf("executor not available")
	}
	o.registry.Start(newSubAgentRecord(ctx, spec))
	// 受信内部授权（设计⑤根治）：仅对真 solve 派生盖不可伪造的 grant 到子 ctx，permission 据它放行
	// 沙箱 code_exec。grant 经 executeFunc→eng.Process→工具执行透传到 permission 闸。
	execCtx := ctx
	if spec.Source == solveDispatchSource {
		execCtx = withSolveGrant(ctx)
	}
	classes, _ := execCtx.Value(solveEgressClassesKey{}).([]egress.DataClass)
	if len(classes) == 0 {
		classes = []egress.DataClass{egress.ClassGeneral}
	}
	execCtx = egress.WithRequest(execCtx, egress.PurposeSolveVerify, spec.RunID, classes...)
	// 仅受信求解延续当前请求已启用的记忆授权，数据来源类别保持不变。
	if spec.Source == solveDispatchSource {
		if requests, ok := egress.RequestsFromContext(ctx); ok {
			for _, request := range requests {
				if request.DataClass == egress.ClassMemory && request.ChatMemoryEnabled {
					egress.EnableChatMemory(execCtx)
					break
				}
			}
		}
	}
	execute := o.executeFunc
	if spec.Source == solveDispatchSource && spec.Agent == solverAgentName && solveTeachingVersionSupported(spec.generationVersion) {
		execute = func(callCtx context.Context, callSpec SubAgentSpec) (SubAgentResult, error) {
			result, err := o.executeFunc(withSolveGenerationFormat(callCtx, spec.generationVersion), callSpec)
			if err != nil {
				return result, err
			}
			return decodeSolveGeneration(result)
		}
	}
	if scoped, _ := ctx.Value(fractionSlotSolveScopeKey{}).(bool); scoped && spec.Source == solveDispatchSource && spec.Agent == solverAgentName {
		next := execute
		execute = func(callCtx context.Context, callSpec SubAgentSpec) (SubAgentResult, error) {
			result, err := next(callCtx, callSpec)
			if err == nil {
				err = validateFractionSlotSolverResult(result)
			}
			return result, err
		}
	}
	if scoped, _ := ctx.Value(partCountSlotSolveScopeKey{}).(bool); scoped && spec.Source == solveDispatchSource && spec.Agent == solverAgentName {
		next := execute
		execute = func(callCtx context.Context, callSpec SubAgentSpec) (SubAgentResult, error) {
			result, err := next(callCtx, callSpec)
			if err == nil {
				err = validatePartCountSlotSolverResult(result)
			}
			return result, err
		}
	}
	if spec.Source == solveDispatchSource && (spec.Agent == verifierAgentName || spec.Agent == solverAgentName) {
		// 在物理调用拦截器内部收集回执，使持久化结果与正文一同保存；重放直接读取原回执。
		next := execute
		execute = func(callCtx context.Context, callSpec SubAgentSpec) (SubAgentResult, error) {
			sink := &codeExecutionReceiptSink{inputDigest: executionInputDigest(callSpec.Task)}
			callCtx = context.WithValue(callCtx, codeExecutionReceiptKey{}, sink)
			if callSpec.verification != nil {
				callCtx = context.WithValue(callCtx, verificationInputKey{}, callSpec.verification)
			}
			result, callErr := next(callCtx, callSpec)
			sink.mu.Lock()
			defer sink.mu.Unlock()
			result.ExecutionReceipts = append([]CodeExecutionReceipt(nil), sink.receipts...)
			result.ExecutionReceipt = sink.selectForResult(callSpec, result.Output)
			result.Output = strings.TrimSpace(executionRunReference.ReplaceAllString(result.Output, ""))
			if callErr == nil {
				if executionErr := result.ExecutionReceipt.KnownExecutionFailure(executionInputDigest(callSpec.Task)); executionErr != nil {
					return result, errors.Join(egress.ErrProviderResponseProcessed, executionErr)
				}
				if scoped, _ := callCtx.Value(partCountSlotSolveScopeKey{}).(bool); scoped && callSpec.Agent == solverAgentName {
					result = projectPartCountExecutedStep(callSpec.Task, result)
				}
			}
			return result, callErr
		}
	}
	res, err := runSubAgentWithRetry(execCtx, execute, spec, defaultSubAgentTimeout)
	if scoped, _ := ctx.Value(fractionSlotSolveScopeKey{}).(bool); err == nil && scoped && spec.Source == solveDispatchSource && spec.Agent == solverAgentName {
		// 账本重放仍须符合本次已冻结的作答目标，不能把历史路程答案当空位答案。
		err = validateFractionSlotSolverResult(res)
	}
	if scoped, _ := ctx.Value(partCountSlotSolveScopeKey{}).(bool); err == nil && scoped && spec.Source == solveDispatchSource && spec.Agent == solverAgentName {
		err = validatePartCountSlotSolverResult(res)
	}
	status, errStr := subAgentStatusOK, ""
	if err != nil {
		status, errStr = subAgentStatusError, err.Error()
	}
	o.registry.Finish(spec.RunID, status, res.Output, errStr, res.SessionID)
	return res, err
}

// verify 用 code_exec 独立重算。verifier 不可用/出错/不可解析 → unverifiable（不阻断）。
func (o *SolveSkill) verify(ctx context.Context, problem, candidate, constraint string) (v verifyVerdict, computed string, numericGrounded bool) {
	return o.verifySolution(ctx, problem, "", candidate, constraint)
}

// verifySolution 从执行回执取数值依据，模型正文只提供过程审计及弱判断。
func (o *SolveSkill) verifySolution(ctx context.Context, problem, solution, candidate, constraint string) (verifyVerdict, string, bool) {
	verdict, computed, grounded, _ := o.verifySolutionWithReceipt(ctx, problem, solution, candidate, constraint)
	return verdict, computed, grounded
}

func (o *SolveSkill) verifySolutionWithReceipt(ctx context.Context, problem, solution, candidate, constraint string) (v verifyVerdict, computed string, numericGrounded bool, receipt *CodeExecutionReceipt) {
	v, computed, numericGrounded, receipt, _, _, _ = o.verifySolutionWithGuides(ctx, problem, solution, candidate, constraint, nil)
	return
}

func (o *SolveSkill) verifySolutionWithGuides(ctx context.Context, problem, solution, candidate, constraint string, guides []guideAuditCandidate) (v verifyVerdict, computed string, numericGrounded bool, receipt *CodeExecutionReceipt, audits []parentGuideAudit, processOnly bool, err error) {
	if err := ctx.Err(); err != nil {
		return verdictUnverifiable, "", false, nil, nil, false, err
	}
	if _, _, scoped := elementarymath.ParseFractionSlotProblem(problem); scoped {
		if _, complete := elementarymath.ParseFractionSlotAnswer(candidate); !complete {
			return verdictUnverifiable, "", false, nil, nil, false, errFractionSlotAnswerTarget
		}
	}
	if _, _, _, scoped := elementarymath.ParsePartCountSlotProblemSources(problem); scoped {
		if _, complete := completePartCountSlotAnswer(candidate); !complete {
			return verdictUnverifiable, "", false, nil, nil, false, errPartCountSlotAnswerTarget
		}
	}
	if o.executeFunc == nil {
		return verdictUnverifiable, "", false, nil, nil, false, nil
	}
	spec := withParentGuideVerification(verifierSpecWithSolution(problem, solution, candidate, constraint), guides)
	problem = elementarymath.PhotoVerificationFor(ctx, problem)
	spec.verification.Problem = problem
	if proof, _ := ctx.Value(solverExecutionProofKey{}).(*solverExecutionProof); proof != nil {
		spec.verification.SolverExecution = proof
		raw, _ := json.Marshal(proof)
		spec.Task += "\n\nTrusted solver execution proof (only actual execution and stdout; audit all mathematical steps independently):\n" + string(raw)
	}
	completeCandidate := completeVerificationAnswer(verificationAnswerProjection(problem, candidate))
	result, usedSpec, err := o.runValidatedResult(ctx, spec, func(result SubAgentResult, attempt SubAgentSpec) bool {
		if !verdictParseable(result.Output) || !declaredParentGuideAuditsProvided(result.Output, guides) {
			return false
		}
		verdict, reported := parseVerdict(result.Output)
		// 同一图片讲解已收到完整、同源的否决。数值回执不能纠正错误的解法，
		// 更不能为补数值回执再取一次意见覆盖否决。真正缺字段仍按上面的检查补验。
		if hasReportContentGuideAudit(guides) && len(skill.InputImages(ctx)) > 0 {
			process := processLineRe.FindAllStringSubmatch(result.Output, 2)
			if verdict == verdictDisagree && len(process) == 1 && strings.EqualFold(process[0][1], "INVALID") {
				return true
			}
			if len(guides) == 1 {
				audits := parentGuideAuditsForCandidates(result.Output, guides)
				if parentGuideAuditVerdictForFields(audits, guides[0].SourceDigest, guides[0].RequiredFields) == "INVALID" {
					return true
				}
			}
		}
		// 一般规律的解释没有唯一数值答案，示例计算不成为最终数值回执合同。
		if verdict == verdictOutOfScope || (verdict == verdictUnverifiable &&
			(reported == "" || !completeCandidate)) {
			return true
		}
		_, executed := result.ExecutionReceipt.computedOutput(attempt.Task)
		return executed
	})
	// 已处理响应后的执行失败与未知停止都保留原错误，不能退化为缺少指南审计。
	if err != nil {
		return verdictUnverifiable, "", false, nil, nil, false, err
	}
	// 既有格式修复只有一次；再次缺字段是已收到响应的确定失败，不能借可识别verdict伪装完整审计。
	if !declaredParentGuideAuditsProvided(result.Output, guides) {
		return verdictUnverifiable, "", false, nil, nil, false, errors.Join(egress.ErrProviderResponseProcessed,
			fmt.Errorf("verifier response is missing the declared parent guide audit fields"))
	}
	if strings.TrimSpace(result.Output) == "" {
		return verdictUnverifiable, "", false, nil, nil, false, nil
	}
	verdict, computed := parseVerdict(result.Output)
	actualComputed, executed := result.ExecutionReceipt.computedOutput(usedSpec.Task)
	if executed {
		computed = actualComputed
	}
	process := ""
	if match := processLineRe.FindStringSubmatch(result.Output); len(match) > 1 {
		process = strings.ToUpper(match[1])
	}
	if process == "INVALID" && verdict != verdictOutOfScope {
		verdict = verdictDisagree
	}
	// 完整解法只有明确通过过程审计时才允许数值等值纠偏；缺字段不猜测过程正确。
	allowNumericAgreement := process != "INVALID" && (strings.TrimSpace(solution) == "" || process == "VALID")
	equal, comparable := verificationAnswersEqual(problem, computed, candidate)
	if singleFractionShareScope(problem) {
		// 占比分式的等值不能替代独立过程审核，也不能纠正未知或否决的结论。
		verdicts := verdictLineRe.FindAllStringSubmatch(result.Output, 2)
		comparable = comparable && equal && executed && verdict == verdictAgree &&
			len(verdicts) == 1 && strings.EqualFold(strings.TrimSpace(verdicts[0][1]), "AGREE") &&
			strings.TrimSpace(solution) != "" && process == "VALID" && len(processLineRe.FindAllStringIndex(result.Output, 2)) == 1
	}
	_, candidateHasProcess := processAnswerQuantityProjection(problem, candidate)
	_, computedHasProcess := processAnswerQuantityProjection(problem, computed)
	_, cardPool := verificationCardPoolScope(problem)
	if (candidateHasProcess || computedHasProcess || cardPool) && process != "VALID" && process != "INVALID" {
		// 复合答案的关系比较不能代替完整过程审计。
		comparable = false
	}
	// 有执行回执时只比较实际 stdout；过程否决与超纲否决不因最终数值相同而失效。
	if computed != "" {
		switch {
		case verdict == verdictUnverifiable && allowNumericAgreement && comparable && equal:
			verdict = verdictAgree
		case verdict == verdictUnverifiable && comparable && !equal:
			verdict = verdictDisagree
		case verdict == verdictDisagree && allowNumericAgreement && comparable && equal:
			verdict = verdictAgree
		case verdict == verdictAgree && comparable && !equal:
			verdict = verdictDisagree
		}
	}
	numericGrounded = executed && comparable && (verdict == verdictAgree || verdict == verdictDisagree)
	trace.L(ctx).Info("solve execution evidence evaluated", "input_digest", executionInputDigest(usedSpec.Task),
		"executed", executed, "computed", computed, "candidate", candidate, "process", process,
		"verdict", verdictString(verdict), "evidence", evidenceKind(numericGrounded))
	audits = parentGuideAuditsForCandidates(result.Output, guides)
	if len(guides) > 1 && !numericGrounded && executed && process == "VALID" && verdict == verdictAgree {
		if strict := strictFinalGuideAudits(result.Output, guides); strict != nil {
			audits = strict
			for i := range audits {
				audits[i].verifiedQuantity = actualComputed
			}
		}
	}
	return verdict, computed, numericGrounded, result.ExecutionReceipt, audits, verdict == verdictUnverifiable &&
		result.ExecutionReceipt == nil && processOnlyVerification(result.Output), nil
}

// 严格区分过程审计与独立运算。缺省、重复或矛盾字段不能作为可展示参考解的依据。
func processOnlyVerification(output string) bool {
	unique := func(pattern *regexp.Regexp, want string) bool {
		lines := pattern.FindAllStringSubmatch(output, 2)
		return len(lines) == 1 && strings.EqualFold(strings.TrimSpace(lines[0][1]), want)
	}
	return unique(verdictLineRe, "UNVERIFIABLE") && unique(processLineRe, "VALID") && unique(computedMarker, "N/A")
}

// strictFormatReminder 在校验重试时附加，逼模型只吐固定格式。
const strictFormatReminder = "\n\n⚠️ 上一次输出未按要求的固定格式。请**严格只**逐行输出上面要求的字段（每行一个），不要任何多余文字、解释、寒暄或代码围栏。" +
	" If the requested format contains WRONG_STEP and MISCONCEPTION and your decision is CORRECT: no with FINAL_ANSWER_CORRECT: yes, both fields must contain concrete evidence from the student's work and must not be empty."

// runValidated 跑结构化子 Agent 并按 ok() 校验其输出；首次解析失败 → 附加严格格式提醒、fresh 重派一次。
// 对标 Hermes JSON-mode 的「校验 + 失败重提示」：让 verdict/批改在弱/本地模型上也能被稳定解析，
// 不静默退化成 unverifiable/兜底。仅首次解析失败才多花一次调用（按需付费；首次成功零额外成本）。
func (o *SolveSkill) runValidated(ctx context.Context, spec SubAgentSpec, ok func(string) bool) (string, error) {
	result, _, err := o.runValidatedResult(ctx, spec, func(result SubAgentResult, _ SubAgentSpec) bool {
		return ok(result.Output)
	})
	return result.Output, err
}

// runValidatedResult 沿用原有一次补验额度，连同产生结果的输入返回，避免重试时串用回执。
func (o *SolveSkill) runValidatedResult(ctx context.Context, spec SubAgentSpec, ok func(SubAgentResult, SubAgentSpec) bool) (SubAgentResult, SubAgentSpec, error) {
	result, err := o.runSolveAgentResult(ctx, spec)
	if err == nil && ok(result, spec) {
		return result, spec, nil
	}
	// 物理调用失败由既有传输层决定能否安全重试，不用新任务绕过未知结果账本。
	if err != nil {
		return result, spec, err
	}
	if ctx.Err() != nil {
		return result, spec, ctx.Err()
	}
	retry := spec
	retry.RunID = spec.RunID + "-retry"
	retry.Task = spec.Task + strictFormatReminder
	requiresNumericReceipt := spec.Agent == verifierAgentName
	if requiresNumericReceipt && spec.verification != nil {
		requiresNumericReceipt = completeVerificationAnswer(spec.verification.Candidate)
	}
	if requiresNumericReceipt {
		retry.Task += "\nA valid execution receipt is required for a numeric verdict. Run code_exec and print one COMPUTED: <final answer> line to stdout; do not only describe executing code."
	}
	if result2, err2 := o.runSolveAgentResult(ctx, retry); err2 == nil {
		if ok(result2, retry) || (spec.Agent == verifierAgentName && verdictParseable(result2.Output)) {
			return result2, retry, nil
		}
	} else {
		return result, spec, err2
	}
	return result, spec, fmt.Errorf("sub-agent %s returned no valid structured judgment", spec.Agent)
}

// verdictParseable 报告 verifier 输出是否含可识别判定。
func verdictParseable(out string) bool {
	up := strings.ToUpper(out)
	return strings.Contains(up, "AGREE") || strings.Contains(up, "DISAGREE") ||
		strings.Contains(up, "UNVERIFIABLE") || strings.Contains(up, "OUT_OF_SCOPE") || strings.Contains(up, "OUT OF SCOPE")
}

// gradingParseable 报告 grader 输出是否含完整的独立判定；最终答案正确但过程
// 有误时，首个错步与错因也是形成该结论所必需的证据。
func gradingParseable(out string) bool {
	if !gradeCorrectRe.MatchString(out) || !gradeFinalAnswerCorrectRe.MatchString(out) {
		return false
	}
	assessment := parseGrading(out, "", "")
	if !assessment.correct && assessment.finalAnswerCorrect {
		return strings.TrimSpace(assessment.wrongStep) != "" &&
			strings.TrimSpace(assessment.misconception) != ""
	}
	return true
}

// gradeAssessment 是 grader 对学生答案的批改结论。
type gradeAssessment struct {
	correct            bool
	finalAnswerCorrect bool
	wrongStep          string
	wrongStepSource    string
	misconception      string
	guidance           string
	unverifiable       bool
}

// grade 只消费完整批改判定；调用失败或判定缺失不能转为学生答错的事实。
func (o *SolveSkill) grade(ctx context.Context, problem, solution, groundTruth, studentAnswer string) (gradeAssessment, error) {
	return o.gradeInSubject(ctx, "", problem, solution, groundTruth, studentAnswer)
}

func (o *SolveSkill) gradeInSubject(ctx context.Context, subject, problem, solution, groundTruth, studentAnswer string) (gradeAssessment, error) {
	if err := ctx.Err(); err != nil {
		return gradeAssessment{}, err
	}
	if o.executeFunc == nil {
		return gradeAssessment{}, fmt.Errorf("grading executor unavailable")
	}
	spec := graderSpec(problem, solution, groundTruth, studentAnswer)
	if subject != "" {
		spec.Task = buildSubjectGraderPrompt(subject, problem, solution, studentAnswer)
	}
	out, err := o.runValidated(ctx, spec, gradingParseable)
	if err != nil {
		return gradeAssessment{}, err
	}
	if !gradingParseable(out) {
		return gradeAssessment{}, fmt.Errorf("grading response has no valid judgment")
	}
	assessment := parseGrading(out, studentAnswer, groundTruth)
	if subject == "" {
		return groundGradingAssessment(assessment, problem, studentAnswer, groundTruth), nil
	}
	if !assessment.correct && (assessment.wrongStepSource == "" || !strings.Contains(studentAnswer, assessment.wrongStepSource)) {
		// 没有原作答引文时，只保留终答判定，不发布未经佐证的过程问题。
		assessment.wrongStep, assessment.wrongStepSource, assessment.misconception = "", "", ""
		assessment.unverifiable = assessment.finalAnswerCorrect
	}
	return assessment, nil
}

// graderSpec 构造批改子 Agent：可用 code_exec 核对学生算术；fresh-context、受信来源、leaf。
func graderSpec(problem, solution, groundTruth, studentAnswer string) SubAgentSpec {
	return SubAgentSpec{
		RunID:     "grader-" + idgen.NanoID(),
		Agent:     graderAgentName,
		Task:      buildGraderPrompt(problem, solution, groundTruth, studentAnswer),
		ToolAllow: []string{codeExecToolName},
		Mode:      "run",
		Depth:     maxSpawnDepth,
		Source:    solveDispatchSource,
	}
}

func buildGraderPrompt(problem, solution, groundTruth, studentAnswer string) string {
	return fmt.Sprintf(`You are a teacher grading homework. Judge separately whether the complete work is fully correct and whether the final answer is correct. If the work contains an error, identify the **first** incorrect step, the underlying misconception, and give one **guiding** hint. Do not copy the full correct solution; leave room for the student to correct it. You may use code_exec to verify arithmetic.

Problem: %s
Reference solution: %s
Correct answer: %s
Student answer: %s

Use Unicode mathematical symbols throughout (×÷√≤≥, fractions such as a/b, powers such as x², subscripts such as H₂O, and units such as cm³). **Do not use LaTeX** (including \times, \frac, \text{}, ^{}, or $…$).
Decision rules:
- CORRECT is yes only when the final answer and every explicitly written step are correct.
- FINAL_ANSWER_CORRECT judges only whether the final result, including required units, matches the correct answer, regardless of intermediate work.
- Apply only the answer-format requirements stated in the problem. For fraction simplification, an improper fraction in lowest terms is valid unless the problem explicitly requires a mixed number.
- If the final answer is correct but the work contains a clear process error, output CORRECT: no and FINAL_ANSWER_CORRECT: yes, and provide the first incorrect step and misconception.
- WRONG_STEP_SOURCE must quote the actual student-written fragment supporting WRONG_STEP. Keep the source quote separate from your explanation. Never invent an intermediate step when the student supplied only a final answer. Leave the source empty when there is no observed process error.
- For quantity-relationship blanks, evaluate equivalent conventions using quantity names, actual quantities, or a total normalized to unit 1. Do not call a valid proportional equality incorrect merely because it differs from the reference wording. Identify a missing requested calculation separately from a mathematically incorrect filled relationship, and do not infer an unwritten intention.

`+graderResponseFormat, problem, solution, groundTruth, studentAnswer)
}

func buildSubjectGraderPrompt(subject, problem, solution, studentAnswer string) string {
	return fmt.Sprintf(`You are a teacher grading homework. Apply the criteria stated in the problem and the verified reference. Accept equivalent responses that meet those criteria. Preserve any required punctuation, capitalization, vocabulary and wording. Assess the final answer and any supplied reasoning separately. Quote the student's actual words to support any process error. Give a short guiding hint without writing a replacement answer.

Subject: %s
Problem: %s
Reference solution: %s
Student answer: %s

`+graderResponseFormat, subject, problem, solution, studentAnswer)
}

const graderResponseFormat = `Output exactly six lines in the following format:
CORRECT: yes or no
FINAL_ANSWER_CORRECT: yes or no
WRONG_STEP: <the first incorrect step, or empty when fully correct>
WRONG_STEP_SOURCE: <an exact fragment of the student's supplied work, or empty when no process error is observed>
MISCONCEPTION: <the underlying misconception, or empty when fully correct>
GUIDANCE: <one guiding or encouraging sentence>`

var (
	gradeCorrectRe            = regexp.MustCompile(`(?im)^[ \t]*CORRECT[ \t]*[:：][ \t]*(yes|no|对|错|正确|错误|true|false)[ \t]*$`)
	gradeFinalAnswerCorrectRe = regexp.MustCompile(
		`(?im)^[ \t]*FINAL_ANSWER_CORRECT[ \t]*[:：][ \t]*(yes|no|对|错|正确|错误|true|false)[ \t]*$`,
	)
	// 标签值必须限制在同一行。这里不能用 \s*：它会吞掉换行，使空 WRONG_STEP
	// 错把下一行 `MISCONCEPTION:` 当值，随后又把 GUIDANCE 当成 misconception。
	gradeStepRe       = regexp.MustCompile(`(?im)^\s*WRONG_STEP[ \t]*[:：][ \t]*(.*)$`)
	gradeStepSourceRe = regexp.MustCompile(`(?im)^[ \t]*WRONG_STEP_SOURCE[ \t]*[:：][ \t]*(.*)$`)
	gradeMisconRe     = regexp.MustCompile(`(?im)^\s*MISCONCEPTION[ \t]*[:：][ \t]*(.*)$`)
	gradeGuideRe      = regexp.MustCompile(`(?im)^\s*GUIDANCE[ \t]*[:：][ \t]*(.*)$`)
)

// parseGrading 解析 grader 输出；CORRECT 缺失 → 回退按答案文本直接比对（防误判）。
func parseGrading(out, studentAnswer, groundTruth string) gradeAssessment {
	a := gradeAssessment{}
	if m := gradeCorrectRe.FindStringSubmatch(out); len(m) > 1 {
		switch strings.ToLower(m[1]) {
		case "yes", "对", "正确", "true":
			a.correct = true
		}
	} else {
		a.correct = normalizeAnswer(studentAnswer) == normalizeAnswer(groundTruth)
	}
	// 老模型若遗漏新字段，最终答案事实只退回整体判定；结构校验会先触发一次
	// fresh-context 重试。新 engine 无论如何都会向 adapter 写出显式 true/false。
	a.finalAnswerCorrect = a.correct
	if m := gradeFinalAnswerCorrectRe.FindStringSubmatch(out); len(m) > 1 {
		switch strings.ToLower(m[1]) {
		case "yes", "对", "正确", "true":
			a.finalAnswerCorrect = true
		default:
			a.finalAnswerCorrect = false
		}
	}
	// “完整作答正确但最终答案错误”在逻辑上不可能；遇到模型自相矛盾时
	// 保留最终答案事实并把整体判定降为错误，绝不放行成全对。
	if a.correct && !a.finalAnswerCorrect {
		a.correct = false
	}
	if m := gradeStepRe.FindStringSubmatch(out); len(m) > 1 {
		a.wrongStep = strings.TrimSpace(m[1])
	}
	if m := gradeStepSourceRe.FindStringSubmatch(out); len(m) > 1 {
		a.wrongStepSource = strings.TrimSpace(m[1])
	}
	if m := gradeMisconRe.FindStringSubmatch(out); len(m) > 1 {
		a.misconception = strings.TrimSpace(m[1])
	}
	if m := gradeGuideRe.FindStringSubmatch(out); len(m) > 1 {
		a.guidance = strings.TrimSpace(m[1])
	}
	// 答对时错步/误区在领域上必为空；即使模型违反格式也不把噪声暴露给 API/UI。
	if a.correct {
		a.wrongStep = ""
		a.misconception = ""
	}
	return a
}

// formatGrading 组装批改反馈：答对→肯定；答错→错步+误区+引导（不直接塞完整答案）。
func formatGrading(studentAnswer, groundTruth string, a gradeAssessment) string {
	if a.unverifiable {
		return fmt.Sprintf("The student's process could not be verified from the supplied work. Reference answer: %s.\n", groundTruth)
	}
	if a.correct {
		s := fmt.Sprintf("> ✅ 你做对了！答案「%s」正确。", studentAnswer)
		if a.guidance != "" {
			s += "\n> " + a.guidance
		}
		return s + "\n"
	}
	if a.finalAnswerCorrect {
		var b strings.Builder
		fmt.Fprintf(&b, "The final answer is correct (reference answer: %q), but the work needs correction.\n\n", groundTruth)
		if a.wrongStep != "" {
			fmt.Fprintf(&b, "> ⚠️ Process issue: %s\n", a.wrongStep)
		}
		if a.misconception != "" {
			fmt.Fprintf(&b, "> Cause: %s\n", a.misconception)
		}
		fmt.Fprintf(&b, "> 💡 Hint: %s\n", fallbackStr(a.guidance, "Return to the step with the process issue, check it step by step, and write it again."))
		return b.String()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "你的答案是「%s」，正确答案是「%s」。\n\n", studentAnswer, groundTruth)
	if a.wrongStep != "" {
		fmt.Fprintf(&b, "> ⚠️ 出错的地方：%s\n", a.wrongStep)
	}
	if a.misconception != "" {
		fmt.Fprintf(&b, "> 误区：%s\n", a.misconception)
	}
	fmt.Fprintf(&b, "> 💡 提示：%s\n", fallbackStr(a.guidance, "回到出错那一步，自己再算一遍看看哪里偏了。"))
	return b.String()
}

// solverMethods 是 method_diversity 下两条「刻意不同」的解题路线。
var solverMethods = []string{
	"", // 方法一：用最直接/常规的解法推导
	"请刻意采用一种与最常规解法**不同**的思路（如代入验证、换元、估算反推、画图、列方程等），并在开头说明你用的是哪种方法。",
}

// solverSpec 构造解题子 Agent：允许 code_exec（Program-of-Thought 可靠算术），leaf 深度防递归，
// 受信来源放行沙箱 code_exec。method 为附加的解法指令（method_diversity 用）。
func solverSpec(problem, subject, method, grade, constraint string) SubAgentSpec {
	return SubAgentSpec{
		RunID:     "solver-" + idgen.NanoID(),
		Agent:     solverAgentName,
		Task:      buildSolverPrompt(problem, subject, method, grade, constraint),
		ToolAllow: []string{codeExecToolName},
		Mode:      "run",
		Depth:     maxSpawnDepth,
		Source:    solveDispatchSource, // 受信内部来源：放行沙箱 code_exec
	}
}

// verifierSpec 构造验证子 Agent：**只许 code_exec**、fresh-context、leaf 深度——强独立重算。
func verifierSpec(problem, candidate, constraint string) SubAgentSpec {
	return verifierSpecWithSolution(problem, "", candidate, constraint)
}

func verifierSpecWithSolution(problem, solution, candidate, constraint string) SubAgentSpec {
	return SubAgentSpec{
		verification: &verificationInput{Problem: elementarymath.PhotoVerificationProblem(problem), Solution: solution, Candidate: candidate, Constraint: constraint},
		RunID:        "verifier-" + idgen.NanoID(),
		Agent:        verifierAgentName,
		Task:         buildVerifierPromptWithSolution(problem, solution, candidate, constraint),
		ToolAllow:    []string{codeExecToolName},
		Mode:         "run",
		Depth:        maxSpawnDepth,
		Source:       solveDispatchSource, // 受信内部来源：放行沙箱 code_exec
	}
}

func languageTeachingSubject(subject string) bool {
	switch strings.ToLower(strings.TrimSpace(subject)) {
	case "语文", "chinese", "英语", "english":
		return true
	}
	return false
}

// 语言题不提供数学知识点白名单。独立审核仍需与求解使用相同的学段和学科。
func teachingVerificationScope(version, subject, grade, constraint string) string {
	if version != solveWithTeachingReportV2 || !languageTeachingSubject(subject) {
		return constraint
	}
	return strings.TrimSpace(strings.TrimSpace(grade) + " " + strings.TrimSpace(subject) + "。" + constraint)
}

func buildSolverPrompt(problem, subject, method, grade, constraint string) string {
	subjectLine := ""
	if strings.TrimSpace(subject) != "" {
		subjectLine = "学科：" + subject + "\n"
	}
	methodLine := ""
	if strings.TrimSpace(method) != "" {
		methodLine = "\n方法要求：" + method + "\n"
	}
	// 年级/约束注入（领域中性）：调用方给什么就注入什么，solve 不认识"课标"。
	gradeLine := ""
	if strings.TrimSpace(grade) != "" {
		gradeLine = fmt.Sprintf("\n学习阶段：%s。解法只能使用这个阶段的学生已经学过的方法，不得使用更高阶段才学的知识。\n", grade)
	}
	constraintLine := ""
	if strings.TrimSpace(constraint) != "" {
		constraintLine = fmt.Sprintf("允许使用的范围（超出即为超纲，禁止使用）：%s\n", constraint)
	}
	reasoning, solution := "数学推导和依据", "mathematical solution"
	if languageTeachingSubject(subject) {
		reasoning, solution = "与题目相符的解答和依据，阅读题从原文找证据，仿写题说明表达方法和示例的依据", "language solution"
	}
	return fmt.Sprintf(`你是一位耐心的老师。请一步步解答下面这道题，面向学生讲清「为什么」，不要只给答案。
%s%s%s题目：%s
%s
要求：
1. 分步推导，关键步骤说明依据；涉及计算时可调用 code_exec 写代码精确计算（别口算硬凑）。
2. 解法务必控制在上面「学习阶段/允许范围」之内——宁可用更朴素但学过的方法，也不要为了简便用超纲方法。
3. 数学一律用 Unicode 符号书写（×÷√≤≥≠、分数写 a/b、平方写 x²、下标写 H₂O、单位直接写 cm³），**禁止输出 LaTeX**（不要 \times \div \frac \text{} ^{} 也不要 $…$、\(…\)、\[…\] 定界符）。
4. 最后单独用一行给出完整答案，格式严格为：答案：<完整答案>。多问、多空、要求先求中间量再求最终量时，必须逐项保留全部所求量及单位、填空与列式，不能只取最后一个数值。只有单一问项、单一数量的题才只写最终数值和必要单位，完整答句放在前面的推导中。存在多种有效填法时，这一答案行也必须逐项写明各自前提和完整填写，不能只在正文中列出。
5. 正文只写%s，不写已调用、已运行或已用工具核验等运行陈述；实际工具事实由应用执行回执提供。
6. 填空或数量关系存在多种有效填法时，明确列出各自前提、完整填空答案及列式，并注明答案不唯一；逐种解释，不能只给步骤让家长反推答案，不凭模糊学生作答补造题目条件。数量关系填空应分别说明填写数量名称、实际数量，以及题意允许时把总量或已知部分各自看作单位“1”的有效填法，明确每种单位“1”指什么，区分无量纲比例与实际数量，不把等价比例关系说成错误。合法填法有无穷多种时，用本年级能理解的方式给出一般关系、适用约束和代表性填法，不把有限示例说成穷尽。
7. This subtask produces the %s and verification evidence. Document formatting, PDF creation and delivery are handled separately by the calling assistant and its document skill. Preserve requested explanations in the solution; do not attempt file production here.
8. When using code_exec for the final computation, print one COMPUTED: <complete answer> line to stdout. For plain-text output, identify the actual computation with a separate EXECUTION_RUN_ID: <run_id from the successful code_exec report> line. Never invent a run id. If a structured output contract is required, follow that contract instead of adding a text marker.`, subjectLine, gradeLine, constraintLine, problem, methodLine, reasoning, solution)
}

func buildVerifierPrompt(problem, candidate, constraint string) string {
	return buildVerifierPromptWithSolution(problem, "", candidate, constraint)
}

func buildVerifierPromptWithSolution(problem, solution, candidate, constraint string) string {
	solutionBlock := "待校验完整解法：未提供（只能核验最终答案）"
	if strings.TrimSpace(solution) != "" {
		solutionBlock = "待校验完整解法（必须逐步审计）：\n" + solution
	}
	scopeStep := ""
	scopeVerdict := ""
	scopeRule := ""
	if strings.TrimSpace(constraint) != "" {
		scopeStep = fmt.Sprintf("\n3. 再检查解法是否**超纲**：本题只允许使用「%s」范围内的方法；若待校验完整解法用了这个范围之外、学生尚未学过的方法（哪怕答案对），也要判为 OUT_OF_SCOPE。", constraint)
		scopeVerdict = " 或 OUT_OF_SCOPE"
		scopeRule = "；解法用了允许范围外的超纲方法 → OUT_OF_SCOPE"
	}
	return fmt.Sprintf(`你是一名独立校验员。下面有一道题、一份「待校验完整解法」和最终答案。先判断原题要求的是数值计算，还是解释一般概念或规律。

If the problem asks only for an explanation of a general concept or rule, independently audit every reasoning step and its curriculum scope. Return UNVERIFIABLE, the actual PROCESS judgment, and COMPUTED: N/A; use OUT_OF_SCOPE for an out-of-scope method and DISAGREE for an invalid process. Do not execute example calculations or enumerate arbitrary values to manufacture a numeric final answer. Examples in the proposed explanation do not change what the original problem asks.

对数值计算题，请先**完全独立地**用 code_exec 写代码重新计算正确答案，不要先相信待校验内容；独立计算后，再逐步审计提供的完整解法。以下计算步骤仅适用于数值计算题：

题目：%s
%s
待校验答案：%s

步骤：
1. 自己**逐步**审题、列式，用 code_exec（language=python）把**每一步**都算出来（别跳步、别口算），得到你独立的最终答案。程序最后必须向 stdout 输出一行 COMPUTED: <最终数值答案，保留必要单位>，不能仅在回复正文里写执行结果。
2. 再逐步核对：待校验完整解法的**推理过程是否正确**、每一步是否站得住，最后比对你的答案与待校验答案是否一致。
   ——「答案凑对但过程/推理错」也要当作不一致，不要只看最终那个数。%s

最后严格按以下格式输出（四行）：
VERDICT: AGREE 或 DISAGREE 或 UNVERIFIABLE%s
PROCESS: VALID 或 INVALID 或 NOT_PROVIDED
COMPUTED: <你独立算出的答案；若本题无法用代码计算则写 N/A>
说明：<一句话>

PROCESS 单独判断待校验解法：每一步推理正确才为 VALID；任何错误步骤或无依据推导为 INVALID，即使最终答案相同也必须判 DISAGREE；仅在未提供完整解法时填 NOT_PROVIDED。超纲仍优先判 OUT_OF_SCOPE。
判定规则：你的结果与待校验答案在数值/含义上一致、且提供的完整解法经得起逐步检查 → AGREE；数值不一致或提供的推理过程明显错误 → DISAGREE；本题非计算题、无法用代码客观判定 → UNVERIFIABLE%s。`, problem, solutionBlock, candidate, scopeStep, scopeVerdict, scopeRule)
}

// answerMarker 抓「答案：x」/「ANSWER: x」（取最后一处，大小写不敏感，中英冒号皆可）。
var answerMarker = regexp.MustCompile(`(?im)(?:答案|answer)\s*[:：]\s*(.+?)\s*$`)

// extractFinalAnswer 从解题输出里抽最终答案（取最后一个标记行）；无标记则退回末行非空文本。
func extractFinalAnswer(s string) string {
	ms := answerMarker.FindAllStringSubmatch(s, -1)
	if len(ms) > 0 {
		return normalizeAnswer(ms[len(ms)-1][1])
	}
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			return normalizeAnswer(t)
		}
	}
	return ""
}

// normalizeAnswer 归一化答案用于表决比对：去空白、去成对包裹、去尾随标点。
func normalizeAnswer(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "`*。.；;，,、 ")
	return strings.TrimSpace(s)
}

// ───────────────── 语义等值原语（数值/分数/集合 + 容差）─────────────────
// 为何不是字符串比对：0.5≡1/2、'12和8'≡'8和12'、2550≡2550 在字符串上不等，靠 normalizeAnswer
// 认不出（BUG #② 取证）。verify() 的两向硬化（BUG-D / false-AGREE）与 method-diversity 分组都共用
// 这一原语：相等判断用 answersEqual（能确信相等才为真），不等判断用 answersDefinitelyDiffer
// （仅两边都能解析成数/数集或同单位单量且确不等才为真，其余文字形式不武断）。

// answerTol 数值等值容差（相对或绝对取其一满足即等）；既认 exact 分数≡小数，又能抓出作业量级的真实算错（42 vs 48）。
const answerTol = 1e-6

// answerSetSep 拆分多元答案（"12和8"/"3, 5"/"a、b"）。注意不含 '/'——'/' 留给分数解析。
var answerSetSep = regexp.MustCompile(`[\s和与,，、;；]+`)

// numericValue 解析单个标量：小数、分数 a/b、百分数。带单位/文字 → 不可解析。
func numericValue(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if mixedNumberAnswerRe.MatchString(s) {
		value, ok := mixedNumberAnswerValue(s)
		if !ok {
			return 0, false
		}
		return numericValue(value)
	}
	if t := strings.TrimRight(s, "%％"); t != s { // 百分数
		if v, ok := numericValue(t); ok {
			return v / 100, true
		}
		return 0, false
	}
	if i := strings.IndexByte(s, '/'); i > 0 && i < len(s)-1 { // 分数 a/b
		num, err1 := strconv.ParseFloat(strings.TrimSpace(s[:i]), 64)
		den, err2 := strconv.ParseFloat(strings.TrimSpace(s[i+1:]), 64)
		if err1 == nil && err2 == nil && den != 0 {
			return num / den, true
		}
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	return v, err == nil
}

// numberSet 把整串解析成一组数（顺序无关）；所有 token 都是数才算数集，否则 ok=false。标量即单元素集。
func numberSet(s string) ([]float64, bool) {
	s = normalizeAnswer(s)
	if s == "" {
		return nil, false
	}
	// 带分数是一个标量，不能按中间空格拆成两个答案。
	if mixedNumberAnswerRe.MatchString(s) {
		value, ok := numericValue(s)
		if !ok {
			return nil, false
		}
		return []float64{value}, true
	}
	var nums []float64
	for _, p := range answerSetSep.Split(s, -1) {
		if strings.TrimSpace(p) == "" {
			continue
		}
		v, ok := numericValue(p)
		if !ok {
			return nil, false
		}
		nums = append(nums, v)
	}
	if len(nums) == 0 {
		return nil, false
	}
	sort.Float64s(nums)
	return nums, true
}

func floatsClose(a, b float64) bool {
	d := math.Abs(a - b)
	return d <= answerTol || d <= answerTol*math.Max(math.Abs(a), math.Abs(b))
}

func numberSetsEqual(as, bs []float64) bool {
	if len(as) != len(bs) {
		return false
	}
	for i := range as {
		if !floatsClose(as[i], bs[i]) {
			return false
		}
	}
	return true
}

var singleQuantityEquationLeftRe = regexp.MustCompile(`^[ \t0-9.+*/×÷＋－−()（）-]+$`)
var singleQuantityEquationRightRe = regexp.MustCompile(`(?i)^[ \t]*` + answerQuantityNumberPattern + `[ \t]*([（(]?)(` + answerQuantityUnitPattern + `)([）)]?)[ \t]*$`)

// singleQuantityEquation 仅接纳自身成立且右侧完整保留明确单位的一个数值等式。
func singleQuantityEquation(answer string) (answerQuantity, bool) {
	answer = strings.ReplaceAll(normalizeAnswer(answer), "＝", "=")
	if strings.Count(answer, "=") != 1 {
		return answerQuantity{}, false
	}
	left, right, _ := strings.Cut(answer, "=")
	if !singleQuantityEquationLeftRe.MatchString(left) || separatedArithmeticNumberRe.MatchString(left) {
		return answerQuantity{}, false
	}
	match := singleQuantityEquationRightRe.FindStringSubmatch(right)
	if len(match) != 5 || (match[2] == "" && match[4] != "") ||
		(match[2] == "(" && match[4] != ")") || (match[2] == "（" && match[4] != "）") {
		return answerQuantity{}, false
	}
	_, computed, ok := solveTrivialArithmetic(left)
	leftValue, leftOK := numericValue(computed)
	rightValue, rightOK := numericValue(match[1])
	if !ok || !leftOK || !rightOK || !floatsClose(leftValue, rightValue) {
		return answerQuantity{}, false
	}
	return answerQuantity{value: match[1], unit: normalizeAnswerUnit(match[3])}, true
}

// sameUnitAnswersEqual 比较完整同向比、命名数量、单量及自身成立的单量等式，不猜测文字含义。
func sameUnitAnswersEqual(a, b string) (equal, comparable bool) {
	leftRatio, leftIsRatio := parseAnswerRatio(a)
	rightRatio, rightIsRatio := parseAnswerRatio(b)
	if leftIsRatio || rightIsRatio {
		if !leftIsRatio || !rightIsRatio {
			return false, false
		}
		return leftRatio.Cmp(rightRatio) == 0, true
	}
	leftQuantities, leftLabeled := parseLabeledAnswerQuantities(a)
	rightQuantities, rightLabeled := parseLabeledAnswerQuantities(b)
	if leftLabeled || rightLabeled {
		if !leftLabeled || !rightLabeled {
			return false, false
		}
		equal := true
		for label, left := range leftQuantities {
			right, found := rightQuantities[label]
			if !found || left.unit != right.unit {
				return false, false
			}
			lv, lok := numericValue(left.value)
			rv, rok := numericValue(right.value)
			if !lok || !rok {
				return false, false
			}
			equal = equal && floatsClose(lv, rv)
		}
		return equal, true
	}
	for _, answer := range []*string{&a, &b} {
		if quantity, ok := affirmativeNamedAnswerCount(*answer); ok {
			*answer = quantity
		} else if equivalentQuantityRe.MatchString(*answer) {
			quantity, ok := parseAnswerQuantity(*answer)
			if !ok {
				return false, false
			}
			*answer = quantity.value + " " + quantity.unit
		} else if strings.ContainsAny(*answer, "=＝") {
			quantity, ok := singleQuantityEquation(*answer)
			if !ok {
				return false, false
			}
			*answer = quantity.value + " " + quantity.unit
		}
	}
	am := bareQuantityRe.FindStringSubmatch(normalizeAnswer(a))
	bm := bareQuantityRe.FindStringSubmatch(normalizeAnswer(b))
	if len(am) != 3 || len(bm) != 3 || am[2] == "" || normalizeAnswerUnit(am[2]) != normalizeAnswerUnit(bm[2]) {
		return false, false
	}
	av, aok := numericValue(am[1])
	bv, bok := numericValue(bm[1])
	return aok && bok && floatsClose(av, bv), aok && bok
}

// answersEqual 报告两答案是否「可确信相等」：数集或同单位单量容差相等，或归一化字符串完全相同。
func answersEqual(a, b string) bool {
	as, aok := numberSet(a)
	bs, bok := numberSet(b)
	if aok && bok {
		return numberSetsEqual(as, bs)
	}
	if equal, comparable := sameUnitAnswersEqual(a, b); comparable {
		return equal
	}
	return normalizeAnswer(a) == normalizeAnswer(b)
}

// answersDefinitelyDiffer 报告两答案是否「可确信不等」：数集或同单位单量可解析且不等才为真。
// 缺单位、不同单位及其它文字形式保持不可确信，绝不武断下调 AGREE。
func answersDefinitelyDiffer(a, b string) bool {
	as, aok := numberSet(a)
	bs, bok := numberSet(b)
	if !aok || !bok {
		equal, comparable := sameUnitAnswersEqual(a, b)
		return comparable && !equal
	}
	return !numberSetsEqual(as, bs)
}

// canonicalAnswerKey 分组键：能解析成数集 → 顺序无关、容差量化的规范键（"12和8"≡"8和12"、"0.5"≡"1/2"
// 归同组）；否则退回归一化字符串。
func canonicalAnswerKey(answer string) string {
	if nums, ok := numberSet(answer); ok {
		parts := make([]string, len(nums))
		for i, v := range nums {
			parts[i] = strconv.FormatFloat(math.Round(v/answerTol)*answerTol, 'g', -1, 64)
		}
		return "num:" + strings.Join(parts, "|")
	}
	return normalizeAnswer(answer)
}

// groupByAnswer 按答案分组，按组内数量降序（平票保持首次出现序，即 SliceStable）。
// 分组键用 canonicalAnswerKey（顺序无关、数值等值），所以 '12和8'≡'8和12'、'0.5'≡'1/2' 归同组，
// 不会把同一结论误判成「两法分歧」；展示用首次出现的原始答案串。
func groupByAnswer(sols []solverSolution) []answerGroup {
	idx := map[string]int{}
	var groups []answerGroup
	for _, s := range sols {
		key := canonicalAnswerKey(s.answer)
		if i, ok := idx[key]; ok {
			groups[i].sols = append(groups[i].sols, s)
		} else {
			idx[key] = len(groups)
			groups = append(groups, answerGroup{answer: s.answer, sols: []solverSolution{s}})
		}
	}
	sort.SliceStable(groups, func(i, j int) bool { return len(groups[i].sols) > len(groups[j].sols) })
	return groups
}

var computedMarker = regexp.MustCompile(`(?im)COMPUTED\s*[:：]\s*(.+?)\s*$`)

// verdictLineRe 抓「VERDICT: <token>」判定行。只在此行内识别关键词，避免说明文字里的
// 「not out of scope」「不是不一致」等否定表述被全文 substring 误伤（BUG-20260708）。
var verdictLineRe = regexp.MustCompile(`(?im)^\s*VERDICT\s*[:：]\s*(.+?)\s*$`)

// 过程结论只接受独立字段的完整枚举值，不从说明文字推断。
var processLineRe = regexp.MustCompile(`(?im)^PROCESS[ \t]*[:：][ \t]*(VALID|INVALID|NOT_PROVIDED)[ \t]*\r?$`)

// parseVerdict 解析 verifier 输出的判定 + 独立算出的答案。不可解析 → unverifiable（不阻断）。
func parseVerdict(out string) (verifyVerdict, string) {
	computed := ""
	if m := computedMarker.FindStringSubmatch(out); len(m) > 1 {
		computed = normalizeAnswer(m[1])
	}
	if strings.EqualFold(computed, "N/A") {
		computed = ""
	}
	// 优先在 VERDICT: 行内判定（有该行时只看它，防说明文字否定式误伤）。
	if m := verdictLineRe.FindStringSubmatch(out); len(m) > 1 {
		line := strings.ToUpper(m[1])
		switch {
		// OUT_OF_SCOPE 先判：常与 AGREE/DISAGREE 同现（答案对但方法超纲），须优先识别。
		case strings.Contains(line, "OUT_OF_SCOPE") || strings.Contains(line, "OUT OF SCOPE"):
			return verdictOutOfScope, computed
		case strings.Contains(line, "DISAGREE"):
			return verdictDisagree, computed
		case strings.Contains(line, "UNVERIFIABLE"):
			return verdictUnverifiable, computed
		case strings.Contains(line, "AGREE"):
			return verdictAgree, computed
		}
	}
	// 无 VERDICT 行或行内未识别 → 回退全文宽容匹配。out_of_scope 不进回退（否定式不可靠），
	// 只认 AGREE/DISAGREE/UNVERIFIABLE 三态（与本次改动前行为一致）。
	up := strings.ToUpper(out)
	switch {
	case strings.Contains(up, "DISAGREE"):
		return verdictDisagree, computed
	case strings.Contains(up, "UNVERIFIABLE"):
		return verdictUnverifiable, computed
	case strings.Contains(up, "AGREE"):
		return verdictAgree, computed
	default:
		return verdictUnverifiable, computed
	}
}

// hasCleanFinalAnswer 报告解题输出是否给出了「可据以下高置信结论」的干净最终答案：要么显式
// 『答案：x』/『answer: x』标记，要么抽出的答案是合法数值/数集形态。截断/无答案行（末行回退成
// 一句推理）→ false——此时即便 verifier 措辞 AGREE 也不该盖「已核验高置信」（AP-122）。
func hasCleanFinalAnswer(output, answer string) bool {
	if answerMarker.MatchString(output) {
		return true
	}
	_, ok := numberSet(answer)
	return ok
}

// formatSolve 保留教学正文，仅在结论冲突或证据不足时追加必要说明。
func formatSolve(groups []answerGroup, verdict verifyVerdict, computed string, total int, methodDiversity, numericGrounded bool, problem ...string) string {
	primary := groups[0]

	// 字面分组不等于结论冲突；同义文字不能仅因未归入同组就判为错误。
	if len(groups) > 1 {
		if numericGrounded && verdict != verdictUnverifiable && computed != "" {
			if g := findGroup(groups, computed, problem...); g != nil {
				// 主解的数值关系相同但过程被否决时，仍须保留后面的过程警告。
				if verdict != verdictDisagree || g != &groups[0] {
					return g.sols[0].output
				}
			} else {
				return fmt.Sprintf("%s\n\n> ⚠️ 几种解法结论不一致（%s），且独立代码核验得「%s」与各解法都不符——本题存疑，请务必人工复核。\n",
					primary.sols[0].output, joinAnswers(groups), computed)
			}
		} else if solutionGroupsConflict(groups) {
			return fmt.Sprintf("%s\n\n> ⚠️ 几种解法得到不一致的结论（%s），且无法用代码客观裁决，请人工复核后再下结论。\n",
				primary.sols[0].output, joinAnswers(groups))
		}
	}

	var b strings.Builder
	b.WriteString(primary.sols[0].output)
	switch verdict {
	case verdictAgree:
		// 是否具有程序验算证据由结构化回执表达，不在教学正文追加过程声明。
		if !hasCleanFinalAnswer(primary.sols[0].output, primary.answer) {
			b.WriteString("\n\n> ℹ️ 本题未给出明确的最终答案（解题可能中途截断），校验环节虽未报异常，仍请人工复核关键步骤与结论后再采信。\n")
		}
	case verdictDisagree:
		b.WriteString("\n\n")
		sameAnswer := answersEqual(primary.answer, computed)
		if len(problem) > 0 {
			if equal, comparable := verificationAnswersEqual(problem[0], primary.answer, computed); comparable {
				sameAnswer = equal
			}
		}
		if numericGrounded && sameAnswer {
			b.WriteString("> ⚠️ 答案数值一致，但解题过程未通过核验，请复核错误步骤。\n")
		} else if numericGrounded {
			fmt.Fprintf(&b, "> ⚠️ 注意：独立代码核验得到**不同**答案——解题得「%s」，代码核验得「%s」。两者不一致，请勿直接采信，建议复核关键步骤再下结论。\n", primary.answer, fallbackStr(computed, "（未给出）"))
		} else {
			fmt.Fprintf(&b, "> ⚠️ AI 自检结果不一致：%s / %s · 未程序验算，请复核。\n", primary.answer, fallbackStr(computed, "（未给出）"))
		}
	default:
		b.WriteString("\n\n> ℹ️ 本题无法用代码自动核验（非纯计算题），请人工复核关键步骤与结论。\n")
	}
	return b.String()
}

func solutionGroupsConflict(groups []answerGroup) bool {
	for i := range groups {
		for _, other := range groups[i+1:] {
			if answersDefinitelyDiffer(groups[i].answer, other.answer) {
				return true
			}
		}
	}
	return false
}

// findGroup 找出答案与 ans 语义等值的那组（裁决用 computed 命中正确解法组）。语义等值而非精确字符串，
// 这样 computed 写成等价形式（'8和12' vs '12和8'、'0.5' vs '1/2'）也能命中对应解法组。
func findGroup(groups []answerGroup, ans string, problem ...string) *answerGroup {
	for i := range groups {
		if len(problem) > 0 {
			if equal, comparable := verificationAnswersEqual(problem[0], groups[i].answer, ans); comparable {
				if equal {
					return &groups[i]
				}
				continue
			}
		}
		if groups[i].answer == ans || answersEqual(groups[i].answer, ans) {
			return &groups[i]
		}
	}
	return nil
}

func joinAnswers(groups []answerGroup) string {
	a := make([]string, len(groups))
	for i, g := range groups {
		a[i] = g.answer
	}
	return strings.Join(a, " / ")
}

func otherAnswers(groups []answerGroup, exclude string) []string {
	var a []string
	for _, g := range groups {
		if g.answer != exclude {
			a = append(a, g.answer)
		}
	}
	return a
}

func newVerifierReport(v verifyVerdict) SubAgentReport {
	r := SubAgentReport{Agent: verifierAgentName, Status: subAgentStatusOK}
	if v == verdictDisagree {
		r.Status = subAgentStatusError
		r.Error = "独立核验与解题答案不一致"
	}
	return r
}

func verdictString(v verifyVerdict) string {
	switch v {
	case verdictAgree:
		return "agree"
	case verdictDisagree:
		return "disagree"
	case verdictOutOfScope:
		return "out_of_scope"
	default:
		return "unverifiable"
	}
}

// solveComplexity 是 P0.5 triage 的复杂度档。
type solveComplexity int

const (
	complexityTrivial  solveComplexity = iota // 单步算术等，可手算核对：直接作答
	complexityStandard                        // 默认：solver + 代码校验
	complexityHard                            // 多问/证明/长题：自动上 method_diversity
)

// triageMultiPart 粗判多问（①②③ / (1)(2) /（一）（二）/ 1. … 2. …）。
var triageMultiPart = regexp.MustCompile(`[①②③④⑤⑥]|[(（][1-9一二三四][)）]`)

var triageFigureReference = regexp.MustCompile(`图\s*[①-⑳]\s*所示`)

// 数字算术表达式后面的括号分母是数学表示，不能当作另一道子题编号。
var triageExpressionFractionDenominatorRe = regexp.MustCompile(`(\([0-9+\-×xX*/÷^.\s]+\)|[0-9]+)\s*/\s*\(([0-9]+)\)`)

// 完整班级名里的班号不是子题编号；仅在复杂度副本中排除，模型仍读取原题。
var triagePrimaryClassNameRe = regexp.MustCompile(`(?:[一二三四五六]|[1-6])\s*(?:年级)?\s*(?:\([1-9][0-9]?\)|（[1-9][0-9]?）)\s*班`)

func complexityMathMarkerInput(problem string) string {
	input := elementaryParenthesizedFractionRe.ReplaceAllString(problem, "$1/$2")
	input = triageExpressionFractionDenominatorRe.ReplaceAllString(input, "$1/$2")
	return triagePrimaryClassNameRe.ReplaceAllString(input, "小学班级")
}

// triagePureArith 粗判「纯算术表达式」（只含数字/运算符/括号/等号问号百分号）。
var triagePureArith = regexp.MustCompile(`^[\s\d+\-×xX*/÷^().=?％%]+$`)

// triageHardKeywords 命中即判难题（需多步推理/论证）。
var triageHardKeywords = []string{"证明", "求证", "讨论", "推导", "解方程", "应用题", "为什么", "解释"}

// 只识别主题、提问引导及计算规则问法；附加条件、证明或另一问不在完整匹配内。
var fractionIntegerCalculationRuleRe = regexp.MustCompile(`^(?:(?:讨论一下|讨论|想一想|请问)[\s\p{Zs}]*[:：,，]?[\s\p{Zs}]*)?分数乘整数[\s\p{Zs}]*[:：,，]?[\s\p{Zs}]*(?:怎样计算|如何计算|怎么算)[\s\p{Zs}]*[?？]?$`)

// complexityProblemStem 剔除附加来源、完整范围包装及已选单题的唯一编号，不改变模型实际输入。
func complexityProblemStem(problem string) string {
	if _, current, _, scoped := elementarymath.ParseMathSubproblem(problem); scoped {
		return current
	}
	if _, current, scoped := elementarymath.ParseFractionSlotProblem(problem); scoped {
		return current
	}
	if _, current, _, scoped := elementarymath.ParsePartCountSlotProblemSources(problem); scoped {
		return current
	}
	p := strings.TrimSpace(deterministicProblemStem(problem))
	const scopePrefix = "\n\nFor this request, solve or assess only subproblem "
	const scopeSuffix = ". Use the shared material as context; do not answer the other subproblems."
	if index := strings.LastIndex(p, scopePrefix); index >= 0 {
		scope := p[index+len(scopePrefix):]
		if strings.HasSuffix(scope, scopeSuffix) {
			label := strings.TrimSuffix(scope, scopeSuffix)
			if strings.TrimSpace(label) != "" && !strings.ContainsAny(label, "\r\n") {
				stem := strings.TrimSpace(p[:index])
				// 单题后的印刷提示与完整例解是来源上下文，不增加原题复杂度；实际模型输入保持完整。
				// 加粗形式只接纳完整标签，保留各标签原有的行首或行内边界。
				for _, marker := range []string{
					"\n印刷提示：", "\n印刷演示：", "\n印刷说明：", "印刷示例：",
					"\n图示标签：", "\n印刷计算过程：", "\n印刷约分标记：",
					"\n**印刷提示：**", "\n**印刷演示：**", "\n**印刷说明：**", "**印刷示例：**",
					"\n**图示标签：**", "\n**印刷计算过程：**", "\n**印刷约分标记：**",
				} {
					if printed := strings.Index(stem, marker); printed >= 0 && strings.TrimSpace(stem[:printed]) != "" {
						stem = strings.TrimSpace(stem[:printed])
					}
				}
				markers := triageMultiPart.FindAllString(complexityMathMarkerInput(stem), -1)
				// 已选单题的唯一行首编号不是多问，分数括号也不能当作题号。
				if len(markers) == 1 && strings.Trim(markers[0], "()（）") == strings.Trim(strings.TrimSpace(label), "()（）") {
					lines := strings.Split(stem, "\n")
					for i, line := range lines {
						line = strings.TrimLeft(line, " \t")
						if strings.HasPrefix(line, markers[0]) {
							lines[i] = strings.TrimPrefix(line, markers[0])
							stem = strings.Join(lines, "\n")
							break
						}
					}
				}
				return strings.TrimSpace(stem)
			}
		}
	}
	return p
}

// assessComplexity 用零成本启发式判题目复杂度（不调模型）。保守取向：拿不准归 standard（照常校验）。
func assessComplexity(problem string) solveComplexity {
	p := complexityProblemStem(problem)
	runes := []rune(p)
	multiPartInput := complexityMathMarkerInput(p)
	if triageMultiPart.MatchString(multiPartInput) || len(runes) > 120 {
		return complexityHard
	}
	for _, kw := range triageHardKeywords {
		if strings.Contains(p, kw) {
			return complexityHard
		}
	}
	if len(runes) <= 30 && triagePureArith.MatchString(p) {
		return complexityTrivial
	}
	return complexityStandard
}

// hasArg 报告调用方是否显式传了该参数（用于 triage 是否接管）。
func hasArg(args map[string]any, key string) bool {
	_, ok := args[key]
	return ok
}

func clampSamples(n int) int {
	if n < 1 {
		return 1
	}
	if n > maxSelfConsistency {
		return maxSelfConsistency
	}
	return n
}

func fallbackStr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
