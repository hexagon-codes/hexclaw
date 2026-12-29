package usecase

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/hexagon-codes/hexclaw/egress"
	"github.com/hexagon-codes/hexclaw/scenarios/k12"
	"github.com/hexagon-codes/hexclaw/skill"
)

// 只认答案段对计算本身的明确否定。缺独立核验、推导中的中间状态或只要求列式均不足以否定答案。
var incompleteCalculation = regexp.MustCompile(
	`(?i)(?:具体数值|最终数值|计算结果|计算数值|数值计算|计算)(?:[及和与](?:实际)?代回(?:核验|验算))?` +
		`(?:因(?:缺少|无法使用)[^，。；\n]{1,32})?\s*(?:尚未|仍未|暂未|未|暂不)(?:完成|给出|算出|填写|计算)` +
		`|(?:无法|未能|尚未)(?:实际)?(?:计算出|算出|得出)(?:最终|具体)?(?:数值|结果)` +
		`|(?:numerical result|calculation) (?:is )?(?:not (?:yet )?(?:computed|completed)|incomplete)`)

func incompletePhotoReference(req GradeRequest, solved SolveHomeworkResult) bool {
	if req.Subject != "数学" || req.StudentAnswer != "" || solved.AnswerSource != nil || solved.OutOfScope || solved.ProblemIssue != "" ||
		solved.Evidence.Verdict != VerdictUnverifiable ||
		(solved.Evidence.EvidenceType != EvidenceNone && solved.Evidence.EvidenceType != EvidenceHeuristic) {
		return false
	}
	if tutorQueryContains(req.Problem, "只列式", "仅列式", "不计算", "不用计算", "不必计算", "无需计算") {
		return false
	}
	answer, explicit := explicitVerifiedAnswerScope(solved.Solution)
	if !explicit {
		if solved.Generation != nil && solved.Generation.ParentGuideCandidate != nil {
			answer = solved.Generation.ParentGuideCandidate.Answer
		} else if !strings.Contains(strings.TrimSpace(solved.Solution), "\n") {
			answer = solved.Solution
		}
	}
	return incompleteCalculation.MatchString(answer)
}

// 原回复仍保存在物理调用回执中，不把未完成的算式投影为答案或题库资产。
func (item *PhotoGradeItem) markIncompleteQuantity() {
	item.Status = PhotoUntrusted
	item.Warning = "The calculation did not produce a final numerical answer."
	item.assetPublication = nil
	item.Solve = SolveHomeworkResult{
		Evidence: item.Solve.Evidence, ProblemIssue: k12.IncompleteQuantityIssue,
		ReportUnavailableReason: "本题计算未完成，尚无可核实的数值答案。",
	}
}

// QuantityAnswerCompletenessChecker 是求解器可选的只读数量完整性能力，不等同于答案正确性验证。
type QuantityAnswerCompletenessChecker interface {
	QuantityAnswerCompleteness(problem, answer string) (required, complete bool)
}

func validateVisualQuantitySolveResult(ctx context.Context, deps Deps, req GradeRequest, solved SolveHomeworkResult) error {
	snapshot, found := k12.GradingModelSnapshotFromContext(ctx)
	if !found || (snapshot.QuantityAnswerPolicy != k12.QuantityAnswerPolicySlotV1 && !k12.UsesWorksheetQuantities(snapshot.QuantityAnswerPolicy)) ||
		req.Subject != "数学" || len(skill.InputImages(ctx)) == 0 || solved.OutOfScope {
		return nil
	}
	checker, ok := deps.Solver.(QuantityAnswerCompletenessChecker)
	if !ok {
		return nil
	}
	answer := solved.Solution
	if solved.Generation != nil && solved.Generation.ParentGuideCandidate != nil {
		answer = solved.Generation.ParentGuideCandidate.Answer
	} else if scope, explicit := explicitVerifiedAnswerScope(solved.Solution); explicit {
		answer, _, _ = strings.Cut(scope, "\n\n")
	}
	required, complete := checker.QuantityAnswerCompleteness(req.Problem, answer)
	if instruction := skill.InputInstruction(ctx); !required && instruction != "" {
		required, complete = checker.QuantityAnswerCompleteness(req.Problem+"\n\n"+instruction, answer)
	}
	if required && !complete {
		return errors.Join(egress.ErrProviderResponseProcessed, ErrSolveFailed,
			errors.New("the numerical answer required by the current quantity slot is incomplete"))
	}
	return nil
}
