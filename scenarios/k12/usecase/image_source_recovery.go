package usecase

import (
	"context"
	"regexp"
	"strings"

	"github.com/hexagon-codes/hexclaw/scenarios/k12"
	k12storage "github.com/hexagon-codes/hexclaw/scenarios/k12/storage"
)

var imageSolveActionPattern = regexp.MustCompile(`(?i)解题|解答|求解|详解|讲解|讲清楚|\bsolve\b`)
var imageGradeActionPattern = regexp.MustCompile(`(?i)批改|批阅|检查作业|\bgrade\b|\bmark\b`)
var imageNegatedSolvePattern = regexp.MustCompile(`(?i)(不要|不用|无需|不需要|不必|别|do not|don't).{0,6}(解题|解答|求解|详解|讲解|讲清楚|solve)`)
var imageNegatedGradePattern = regexp.MustCompile(`(?i)(不要|不用|无需|不需要|不必|别|do not|don't).{0,6}(批改|批阅|检查作业|grade|mark)`)

// 只冻结明确动作；冲突或未提供动作时保留原图片分类，不从笔迹反推用户目的。
func explicitImageHomeworkAction(message string) string {
	solve, grade := false, false
	for _, clause := range strings.FieldsFunc(message, func(r rune) bool { return strings.ContainsRune("，,。；;！!？?\n", r) }) {
		solve = solve || imageSolveActionPattern.MatchString(clause) && !imageNegatedSolvePattern.MatchString(clause) || k12.ExplicitDiagramGoal(clause)
		grade = grade || imageGradeActionPattern.MatchString(clause) && !imageNegatedGradePattern.MatchString(clause)
	}
	if solve && !grade {
		return "solve"
	}
	if grade && !solve {
		return "grade"
	}
	return ""
}

// 新版会把分类推断的 grade 也冻结到执行范围中，只有用户明确要求批改时才与整页空白冲突。
func explicitGradingOnly(scope *k12.RecognitionImageScopeInputV1) bool {
	return scope != nil && scope.Action == "grade" && (scope.SourceComparisonPolicy != k12.RecognitionImageSourceComparisonPolicyV3 ||
		explicitImageHomeworkAction(scope.MessageIntent) == "grade")
}

// 可选来源端口只返回已核验的派生材料，不覆盖 OCR 或学生作答。
type ImageSourceRecovery interface {
	RecoverImageSource(context.Context, GroundingSnapshot, k12.RecognitionImageSourceGapV1) (k12.RecognitionImageSourceRecoveryV1, error)
}

type ImageSourceLibraryLookup interface {
	FindImageSourceCandidate(context.Context, string, string, string, string, k12.RecognitionImageSourceGapV1) (k12.RecognitionImageSourceRecoveryV1, error)
}

func (o *GradingOrchestrator) recoverImageSourceMaterials(ctx context.Context, run *gradingRun, job GradingJobView) {
	if run.req.ImageScope == nil || o.deps.Records == nil {
		return
	}
	lookup, supported := o.deps.Grounding.(ImageSourceRecovery)
	freezer, canFreeze := o.deps.Grounding.(SnapshotGrounding)
	if !supported || !canFreeze {
		return
	}
	owner, err := resolveGradingGroundingTextbookOwner(ctx, o.deps, job)
	if err != nil {
		return
	}
	for i := range run.questions {
		source := run.questions[i].ImageSourceContext
		if source == nil {
			continue
		}
		ensureUnlocalizedImageSourceGap(&run.questions[i])
		if len(source.Recoveries) == 0 {
			continue
		}
		subject := imageSourceTextbookSubject(run.questions[i].Subject)
		if subject == "" {
			continue
		}
		scope, found, scopeErr := o.deps.Records.GetActiveTextbookGroundingScopeReadOnly(ctx, k12storage.TextbookScope{OwnerID: owner, AgentName: run.agentName, Subject: subject})
		if scopeErr != nil || !found {
			for n := range source.Recoveries {
				if source.Recoveries[n].State == "unresolved" {
					source.Recoveries[n].State = "no_verified_bound_textbook"
					if library, ok := o.deps.Grounding.(ImageSourceLibraryLookup); ok && source.Recoveries[n].Gap.Kind != "handwriting" {
						candidate, queryErr := library.FindImageSourceCandidate(ctx, run.agentName, run.questions[i].Subject, run.req.Grade, run.questions[i].RawTranscription, source.Recoveries[n].Gap)
						if queryErr == nil {
							source.Recoveries[n] = candidate
						}
					}
				}
			}
			continue
		}
		snapshot := groundingSnapshotFromScope(owner, run.agentName, scope)
		snapshot.Subject = run.questions[i].Subject
		snapshot, err = freezer.FreezeGroundingSnapshot(ctx, snapshot)
		if err != nil {
			if library, ok := o.deps.Grounding.(ImageSourceLibraryLookup); ok {
				for n, recovery := range source.Recoveries {
					if recovery.State == "unresolved" && recovery.Gap.Kind != "handwriting" {
						result, queryErr := library.FindImageSourceCandidate(ctx, run.agentName, run.questions[i].Subject, run.req.Grade, run.questions[i].RawTranscription, recovery.Gap)
						if queryErr == nil {
							source.Recoveries[n] = result
						}
					}
				}
			}
			continue
		}
		for n, recovery := range source.Recoveries {
			if recovery.State != "unresolved" {
				continue
			}
			result, lookupErr := lookup.RecoverImageSource(ctx, snapshot, recovery.Gap)
			if lookupErr != nil {
				source.Recoveries[n].State = "source_lookup_failed"
				continue
			}
			source.Recoveries[n] = result
			if result.State != "verified" && recovery.Gap.Kind != "handwriting" {
				if library, ok := o.deps.Grounding.(ImageSourceLibraryLookup); ok {
					candidate, queryErr := library.FindImageSourceCandidate(ctx, run.agentName, run.questions[i].Subject, run.req.Grade, run.questions[i].RawTranscription, recovery.Gap)
					if queryErr == nil {
						source.Recoveries[n] = candidate
					}
				}
			}
		}
	}
}

// 独立复读后来才发现题干裁切时仍查来源；位置不明不猜锚点，也不改冻结的选题计划。
func ensureUnlocalizedImageSourceGap(q *RecognizedQuestion) {
	if q.ImageSourceContext == nil || q.ImageSourceContext.Version != k12.RecognitionImageScopeVersionV1 || len(q.ImageSourceContext.Recoveries) != 0 {
		return
	}
	for _, signal := range q.OCRSignals {
		text := strings.ToLower(signal)
		printed := strings.Contains(text, "题干") || strings.Contains(text, "题面") || strings.Contains(text, "印刷") || strings.Contains(text, "printed") || strings.Contains(text, "instruction") || strings.HasPrefix(text, "source_gap_")
		if !printed || !(recognitionSignalIndicatesSourceOcclusion(text) || strings.HasPrefix(text, "source_gap_")) {
			continue
		}
		anchor := []rune(strings.TrimSpace(q.RawTranscription))
		if len(anchor) > 80 {
			anchor = anchor[:80]
		}
		if len(anchor) == 0 {
			return
		}
		q.ImageSourceContext.Recoveries = []k12.RecognitionImageSourceRecoveryV1{{Gap: k12.RecognitionImageSourceGapV1{Kind: "unlocalized", Before: string(anchor)}, State: "unresolved"}}
		return
	}
}

func imageSourceTextbookSubject(subject string) string {
	switch strings.TrimSpace(subject) {
	case "语文", "chinese":
		return "chinese"
	case "数学", "math":
		return "math"
	case "英语", "english":
		return "english"
	case "科学", "science":
		return "science"
	default:
		return ""
	}
}
