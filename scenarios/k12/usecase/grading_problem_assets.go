package usecase

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/hexagon-codes/toolkit/util/logger"

	"github.com/hexagon-codes/hexclaw/internal/elementarymath"
	"github.com/hexagon-codes/hexclaw/scenarios/k12"
	k12storage "github.com/hexagon-codes/hexclaw/scenarios/k12/storage"
	"github.com/hexagon-codes/hexclaw/skill"
)

const travelAnswerPolicyKey = "travel_quantity_policy"

func applyTravelAnswerPolicy(facts *k12.ProblemAssetFacts, policy string) {
	if k12.UsesWorksheetQuantities(policy) && facts.Subject == "数学" && elementarymath.IsTravelRateSource(facts.Stem) {
		facts.AnswerContext[travelAnswerPolicyKey] = policy
	}
}

// gradingProblemAssetFacts 为可靠冻结的完整求解输入建立精确身份。
// 子题须已实际合并清晰公共材料；图表依赖仍沿原求解链，不以相似片段复用答案。
func gradingProblemAssetFacts(q RecognizedQuestion, req GradeRequest) (k12.ProblemAssetFacts, bool) {
	facts, eligible := gradingProblemAssetBaseFacts(q, req)
	if !eligible {
		return facts, false
	}
	for _, marker := range []string{"如图", "下图", "上图", "图中", "图示", "表中", "下表", "上表", "![", "<img", "根据材料"} {
		if strings.Contains(req.Problem, marker) {
			return k12.ProblemAssetFacts{}, false
		}
	}
	return facts, true
}

func gradingProblemAssetBaseFacts(q RecognizedQuestion, req GradeRequest) (k12.ProblemAssetFacts, bool) {
	completeParent := q.assessmentSource != nil && q.assessmentSource.parentComplete
	if (q.ParentProblemID != "" && !completeParent) || q.ProblemKind == ProblemKindCompoundParent || q.parentSourceUnclear ||
		q.ConfirmationRequired || q.ConfirmedVersion < 1 || q.InputDigest == "" || req.Subject != "数学" ||
		strings.TrimSpace(req.Problem) == "" {
		return k12.ProblemAssetFacts{}, false
	}
	if q.PageAssetID != "" && elementarymath.IsNumericLabelSequence(req.Problem) {
		// 图上数值标注缺少完整题意，不能作为跨图片可复用的独立题干。
		return k12.ProblemAssetFacts{}, false
	}
	return k12.ProblemAssetFacts{Subject: req.Subject, Stem: req.Problem,
		AnswerContext: map[string]string{"grade_term": req.Grade}}, true
}

// gradingImageProblemAssetFacts 只采用服务端从当前冻结目标构建的完整来源图片。
// 对象身份保留真实像素，不用临时资产 ID 或图像相似度推断数学等价。
func gradingImageProblemAssetFacts(ctx context.Context, q RecognizedQuestion, req GradeRequest) (k12.ProblemAssetFacts, bool) {
	facts, eligible := gradingProblemAssetBaseFacts(q, req)
	if !eligible || q.PageAssetID == "" || q.SourceRegion == nil || q.ImageSourceContext == nil ||
		q.ImageSourceContext.SourceComparisonPolicy != k12.RecognitionImageSourceComparisonPolicyV3 {
		return k12.ProblemAssetFacts{}, false
	}
	images := skill.InputImages(ctx)
	if len(images) == 0 {
		return k12.ProblemAssetFacts{}, false
	}
	for index, image := range images {
		data, err := base64.StdEncoding.DecodeString(image.Data)
		if err != nil || len(data) == 0 || image.MIME != "image/png" || image.URL != "" {
			return k12.ProblemAssetFacts{}, false
		}
		digest := sha256.Sum256(data)
		facts.Objects = append(facts.Objects, k12.ProblemAssetObject{
			Role: fmt.Sprintf("solve-source-%d", index+1), Digest: "sha256:" + hex.EncodeToString(digest[:]),
		})
	}
	facts.AnswerContext["image_source_policy"] = "frozen-pixels-v1"
	facts.AnswerContext["source_comparison_policy"] = q.ImageSourceContext.SourceComparisonPolicy
	facts.AnswerContext["current_instruction"] = skill.InputInstruction(ctx)
	return facts, true
}

func executeDurableSolveOperation(ctx context.Context, o *GradingOrchestrator, deps Deps,
	job GradingJobView, q RecognizedQuestion, req GradeRequest,
) (SolveHomeworkResult, string, error) {
	solved, invocation, err := executeDurableSolveSource(ctx, o, deps, job, q, req)
	if err != nil {
		return solved, invocation, err
	}
	if req.SolveOutputVersion == SolveOutputWithTeachingReportV2 && solved.AnswerSource != nil {
		ctx = WithGradingPhysicalCallExecutor(k12.WithGradingModelSnapshot(ctx, job.Fields.ModelSnapshot), newDurableGradingPhysicalCallExecutor(o, job, q))
		solved, err = deps.adaptReusedReportTeaching(ctx, req, solved)
	}
	return solved, invocation, err
}

func executeDurableSolveSource(ctx context.Context, o *GradingOrchestrator, deps Deps,
	job GradingJobView, q RecognizedQuestion, req GradeRequest,
) (SolveHomeworkResult, string, error) {
	facts, eligible := gradingProblemAssetFacts(q, req)
	if q.ImageSourceContext != nil && q.ImageSourceContext.SourceComparisonPolicy == k12.RecognitionImageSourceComparisonPolicyV3 {
		var imageErr error
		ctx, imageErr = o.withGradingSolveSourceImages(ctx, job, q)
		if imageErr != nil {
			return SolveHomeworkResult{}, "", imageErr
		}
		// 新图片合同不能在缺少真实来源时回退为文字身份。
		facts, eligible = gradingImageProblemAssetFacts(ctx, q, req)
	}
	if eligible {
		applyTravelAnswerPolicy(&facts, job.Fields.ModelSnapshot.QuantityAnswerPolicy)
	}
	owner, ownerErr := resolveGradingGroundingTextbookOwner(ctx, deps, job)
	if !eligible || deps.Records == nil || ownerErr != nil || owner == "" {
		return executeUncachedDurableSolveOperation(ctx, o, deps, job, q, req)
	}
	identity, err := facts.ExactIdentity(owner)
	if err != nil {
		return SolveHomeworkResult{}, "", err
	}
	allowBlankTemplate := q.AnswerState == AnswerStateBlank && strings.TrimSpace(q.StudentAnswer) == "" && strings.TrimSpace(req.StudentAnswer) == ""
	adoption, priorErr := deps.Records.FindProblemAssetAdoption(ctx, owner, job.Record.RecordID, q.ProblemID, q.ConfirmedVersion)
	if priorErr == nil {
		if adoption.InputDigest != q.InputDigest {
			return SolveHomeworkResult{}, "", k12storage.ErrProblemAssetConflict
		}
		v, err := deps.Records.GetProblemAssetVersion(ctx, owner, adoption.AssetID, adoption.AssetVersion)
		if err != nil {
			return SolveHomeworkResult{}, "", err
		}
		if adoption.FactsDigest != identity.FactsDigest && !k12.EquivalentProblemAssetExpression(facts, v.Facts) &&
			!k12.EquivalentProblemAssetSourceFormat(facts, v.Facts, allowBlankTemplate) {
			return SolveHomeworkResult{}, "", k12storage.ErrProblemAssetConflict
		}
		if err := deps.Records.ValidateProblemAssetAdoption(ctx, owner, adoption.AdoptionID); err != nil {
			if !errors.Is(err, k12storage.ErrProblemAssetUnavailable) {
				return SolveHomeworkResult{}, "", err
			}
			// 采用尚未提交为评估时，失效答案退出当前求解；保留原采用作审计，
			// 沿现有调用账本取得新答案。已发送未定请求不能借答案变更绕过核实。
			calls, err := deps.Records.ListGradingItemInvocations(ctx, job.Record.AgentName, job.Record.RecordID)
			if err != nil {
				return SolveHomeworkResult{}, "", err
			}
			for _, call := range calls {
				if call.ProblemID != q.ProblemID || (call.InputRevision != q.ConfirmedVersion && call.InputRevision != 0) {
					continue
				}
				if call.Status == k12.ModelInvocationOutcomeUnknown || call.Status == k12.ModelInvocationReconciled ||
					(call.Status == k12.ModelInvocationSent && call.ExecutionKind != k12.GradingExecutionLocalDeterministic) {
					return SolveHomeworkResult{}, "", gradingPhysicalNoRetryError{cause: fmt.Errorf(
						"%w: invocation=%s status=%s", ErrModelInvocationRequiresReconciliation, call.InvocationID, call.Status)}
				}
			}
			return executeUncachedDurableSolveOperation(ctx, o, deps, job, q, req)
		}
		return adoptedSolveResult(v, adoption)
	}
	if priorErr != nil && !errors.Is(priorErr, sql.ErrNoRows) {
		return SolveHomeworkResult{}, "", priorErr
	}
	// 任一本次求解调用已建立时，沿用原账本恢复；未知请求不能被后来的资产命中掩盖。
	invocations, err := deps.Records.ListGradingItemInvocations(ctx, job.Record.AgentName, job.Record.RecordID)
	if err != nil {
		return SolveHomeworkResult{}, "", err
	}
	started := false
	for _, inv := range invocations {
		if inv.ProblemID == q.ProblemID && (inv.InputRevision == q.ConfirmedVersion || inv.InputRevision == 0) &&
			(inv.Operation == k12.GradingItemOperationSolve || inv.Operation == k12.GradingItemOperationSolveGenerate || inv.Operation == k12.GradingItemOperationSolveVerify) {
			started = true
		}
	}
	if !started {
		v, lookupErr := deps.Records.FindExactProblemAsset(ctx, owner, facts)
		if errors.Is(lookupErr, k12storage.ErrProblemAssetUnavailable) {
			v, lookupErr = findSourceFormatProblemAsset(ctx, deps.Records, owner, facts, allowBlankTemplate)
		}
		if errors.Is(lookupErr, k12storage.ErrProblemAssetUnavailable) {
			v, lookupErr = deps.Records.FindEquivalentProblemAsset(ctx, owner, facts)
		}
		if lookupErr == nil {
			a, _, adoptErr := deps.Records.AdoptProblemAsset(ctx, k12.ProblemAssetAdoption{
				OwnerID: owner, JobID: job.Record.RecordID, ProblemID: q.ProblemID, InputRevision: q.ConfirmedVersion,
				InputDigest: q.InputDigest, AssetID: v.AssetID, AssetVersion: v.Version, AssetRevision: v.Revision, FactsDigest: v.FactsDigest,
			})
			if adoptErr == nil {
				return adoptedSolveResult(v, a)
			}
			if !errors.Is(adoptErr, k12storage.ErrProblemAssetUnavailable) {
				return SolveHomeworkResult{}, "", adoptErr
			}
		} else if !errors.Is(lookupErr, k12storage.ErrProblemAssetUnavailable) {
			// 查询故障不阻断原求解；没有采用回执就不宣称命中。
			logger.Warn("Problem asset lookup failed", "error", lookupErr)
		}
	}
	solved, invocationID, err := executeUncachedDurableSolveOperation(ctx, o, deps, job, q, req)
	if err != nil || solved.OutOfScope || solved.Evidence.Verdict != VerdictAgree || solved.Evidence.EvidenceType != EvidenceNumericExec || invocationID == "" {
		return solved, invocationID, err
	}
	inv, err := deps.Records.GetGradingItemInvocation(context.WithoutCancel(ctx), job.Record.AgentName, invocationID)
	if err != nil {
		return solved, invocationID, err
	}
	proof := k12.ProblemAssetVerification{AgentName: job.Record.AgentName, InvocationID: invocationID, InputDigest: q.InputDigest,
		ResultDigest: inv.ResultDigest, FactsDigest: identity.FactsDigest, Kind: k12.ProblemAnswerDeterministic, Policy: "local-deterministic-v1"}
	answerJSON := inv.ResultJSON
	assetAnswer := solved.Solution
	if inv.ExecutionKind != k12.GradingExecutionLocalDeterministic || inv.Operation != k12.GradingItemOperationSolve {
		if inv.Operation != k12.GradingItemOperationSolveVerify || solved.Evidence.SolverOutputDigest == "" ||
			solved.Evidence.VerificationInputDigest == "" || solved.Evidence.VerificationRunID == "" {
			return solved, invocationID, nil
		}
		calls, err := deps.Records.ListGradingItemInvocations(context.WithoutCancel(ctx), job.Record.AgentName, job.Record.RecordID)
		if err != nil {
			return solved, invocationID, err
		}
		for _, call := range calls {
			if call.Operation != k12.GradingItemOperationSolveGenerate || call.Status != k12.ModelInvocationSucceeded ||
				call.ProblemID != q.ProblemID || call.InputRevision != q.ConfirmedVersion || call.InputDigest != q.InputDigest {
				continue
			}
			payload, _, _, err := decodeGroundedPhysicalPayload(call.ResultJSON, nil)
			var generated struct{ Output string }
			if err != nil || json.Unmarshal([]byte(payload), &generated) != nil {
				continue
			}
			digest := sha256.Sum256([]byte(generated.Output))
			if hex.EncodeToString(digest[:]) == solved.Evidence.SolverOutputDigest {
				proof.GenerationInvocationID, proof.GenerationResultDigest = call.InvocationID, call.ResultDigest
				assetAnswer = generated.Output
				break
			}
		}
		if proof.GenerationInvocationID == "" {
			return solved, invocationID, nil
		}
		proof.Kind, proof.Policy = k12.ProblemAnswerModel, "model-with-execution-v1"
		proof.SolverOutputDigest, proof.VerificationInputDigest, proof.VerificationRunID = solved.Evidence.SolverOutputDigest, solved.Evidence.VerificationInputDigest, solved.Evidence.VerificationRunID
		// 资产只保存实际核验的解法，不携带其他候选答案及本次采样说明。
		assetResult := solved
		assetResult.Solution = assetAnswer
		// 教学候选绑定本次冻结合同，不随可跨任务采用的数学答案资产传播。
		assetResult.Generation = nil
		raw, err := json.Marshal(assetResult)
		if err != nil {
			return solved, invocationID, err
		}
		answerJSON = string(raw)
	}
	solved.assetPublication = &k12.ProblemAssetPublication{
		OwnerID: owner, PublicationID: "solve:" + invocationID, Facts: facts, Answer: assetAnswer, AnswerResultJSON: answerJSON, Verification: proof,
	}
	return solved, invocationID, nil
}

// findSourceFormatProblemAsset 只查询有限排版候选的精确键；完整原事实决定采用。
// 多个有效版本指向不同资产时保留正常求解，不从答案或排序选择来源。
func findSourceFormatProblemAsset(ctx context.Context, store *k12storage.Store, owner string,
	facts k12.ProblemAssetFacts, allowBlankTemplate bool,
) (k12.ProblemAssetVersion, error) {
	var selected k12.ProblemAssetVersion
	found := false
	for _, candidate := range k12.ProblemAssetSourceFormatCandidates(facts, allowBlankTemplate) {
		asset, err := store.FindExactProblemAsset(ctx, owner, candidate)
		if errors.Is(err, k12storage.ErrProblemAssetUnavailable) {
			continue
		}
		if err != nil {
			return k12.ProblemAssetVersion{}, err
		}
		if !k12.EquivalentProblemAssetSourceFormat(facts, asset.Facts, allowBlankTemplate) {
			return k12.ProblemAssetVersion{}, k12storage.ErrProblemAssetUnavailable
		}
		if found && (selected.AssetID != asset.AssetID || selected.Version != asset.Version || selected.FactsDigest != asset.FactsDigest) {
			return k12.ProblemAssetVersion{}, k12storage.ErrProblemAssetUnavailable
		}
		selected, found = asset, true
	}
	if !found {
		return k12.ProblemAssetVersion{}, k12storage.ErrProblemAssetUnavailable
	}
	return selected, nil
}

func adoptedSolveResult(v k12.ProblemAssetVersion, a k12.ProblemAssetAdoption) (SolveHomeworkResult, string, error) {
	var solved SolveHomeworkResult
	if err := json.Unmarshal([]byte(v.AnswerResultJSON), &solved); err != nil {
		return solved, "", err
	}
	if solved.Solution != v.Answer || solved.OutOfScope {
		return SolveHomeworkResult{}, "", k12storage.ErrProblemAssetEvidence
	}
	solved.reportLocalSource = solved.ReportContent != nil && solved.Generation == nil
	solved.AnswerSource = &k12.ProblemAnswerSource{Kind: k12.ProblemAnswerAsset, FactsDigest: a.FactsDigest,
		AssetID: a.AssetID, AssetVersion: a.AssetVersion, AssetRevision: a.AssetRevision, AdoptionID: a.AdoptionID}
	return solved, "", nil
}
