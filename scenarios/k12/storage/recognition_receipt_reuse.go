package k12storage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/hexagon-codes/hexclaw/internal/sqliteutil"
	"github.com/hexagon-codes/hexclaw/records"
	"github.com/hexagon-codes/hexclaw/scenarios/k12"
)

// 只证明观察字段的唯一值错层可派生投影，完整识题和复核仍由原适配器负责。
func recognitionInitialObservationProjectionReplayable(content string) bool {
	entries, err := k12.CanonicalRecognitionLayoutInitialReadEntriesV1(content)
	if err != nil {
		return false
	}
	moved := false
	refs, orders, owners := map[string]bool{}, map[int]bool{}, map[string]bool{}
	for _, entry := range entries {
		manifestJSON, readJSON, changed, err := k12.ProjectRecognitionLayoutInitialObservationV1(entry)
		if err != nil {
			return false
		}
		var manifestFields, read map[string]json.RawMessage
		var target k12.RecognitionLayoutManifestTargetV2
		if json.Unmarshal(manifestJSON, &manifestFields) != nil || len(manifestFields) != 7 ||
			json.Unmarshal(manifestJSON, &target) != nil || target.ManifestRef == "" || refs[target.ManifestRef] ||
			target.ManifestOrder < 1 || target.ManifestOrder > len(entries) || orders[target.ManifestOrder] ||
			target.SourceNumberPath == nil || target.SourceSectionPath == nil ||
			target.Region.X < 0 || target.Region.Y < 0 || target.Region.Width <= 0 || target.Region.Height <= 0 ||
			json.Unmarshal(readJSON, &read) != nil || len(read) != 4 {
			return false
		}
		for _, key := range []string{"manifest_ref", "manifest_order", "source_number_path", "display_label", "source_section_path", "source_section_label", "region"} {
			if _, exists := manifestFields[key]; !exists {
				return false
			}
		}
		for _, key := range []string{"shared_conditions", "answer_ownership"} {
			var value string
			if bytes.Equal(bytes.TrimSpace(read[key]), []byte("null")) || json.Unmarshal(read[key], &value) != nil {
				return false
			}
		}
		var kind string
		if json.Unmarshal(read["kind"], &kind) != nil {
			return false
		}
		switch kind {
		case "question":
			var recognition map[string]json.RawMessage
			if json.Unmarshal(read["recognition"], &recognition) != nil || len(recognition) != 7 {
				return false
			}
			for _, key := range []string{"question", "subject", "answer_state", "student_answer", "recognition_confidence", "ocr_signals", "answer_bbox"} {
				if _, exists := recognition[key]; !exists {
					return false
				}
			}
		case "non_question":
			if !bytes.Equal(bytes.TrimSpace(read["recognition"]), []byte("null")) {
				return false
			}
		default:
			return false
		}
		refs[target.ManifestRef], orders[target.ManifestOrder] = true, true
		if len(target.SourceNumberPath) != 0 {
			key := strings.Join(target.SourceSectionPath, "\x00") + "|" + strings.Join(target.SourceNumberPath, "\x00")
			if owners[key] {
				return false
			}
			owners[key] = true
		}
		moved = moved || changed
	}
	return moved
}

// 两次授权各自绑定所属父任务，不能直接比较授权 ID。只比较发送给模型的
// 不变输入，仍由当前计划重新分类、验证和结算原响应。
func sameReviewInputsForRecovery(left, right k12.RecognitionLayoutPlanRuntimeV2, child k12.ModelPhysicalInvocation) bool {
	find := func(rt k12.RecognitionLayoutPlanRuntimeV2) *k12.RecognitionLayoutReviewBatchAuthorizationV1 {
		var found *k12.RecognitionLayoutReviewBatchAuthorizationV1
		for i := range rt.ReviewBatches {
			b := &rt.ReviewBatches[i]
			if b.PhysicalUnit != child.PhysicalUnit {
				continue
			}
			if found != nil || rt.AuthorizedPlan == nil || rt.AuthorizedPlan.AuthorizedPlanDigest != b.PlanDigest ||
				b.ExactSetDigest != child.CandidateExactSetDigest || !validPrefixedSHA256DigestV2(b.ImageDigest) ||
				!validPrefixedSHA256DigestV2(b.PromptDigest) || b.ImageWidth <= 0 || b.ImageHeight <= 0 || b.RecognitionFormat != k12.RecognitionLayoutCompactV4 ||
				len(b.OrderedTargetIDs) == 0 || b.ReviewRound != 1 {
				return nil
			}
			found = b
		}
		return found
	}
	a, b := find(left), find(right)
	return a != nil && b != nil && a.ImageDigest == b.ImageDigest && a.ImageWidth == b.ImageWidth && a.ImageHeight == b.ImageHeight &&
		a.RecognitionFormat == b.RecognitionFormat && a.PromptDigest == b.PromptDigest && reflect.DeepEqual(a.OrderedTargetIDs, b.OrderedTargetIDs)
}

// ReuseSucceededRecognitionPhysicalInvocation 在同任务可恢复失败后复用成功清单、主批次、已授权复核或独立裁决。
// 读取不可变输入证明后，事务内再次确认当前所有权及成功载荷；不进入模型发送边界。
func (s *Store) ReuseSucceededRecognitionPhysicalInvocation(
	ctx context.Context, agentName, physicalID string,
) (k12.ModelPhysicalInvocation, bool, error) {
	current, err := s.GetModelPhysicalInvocation(ctx, agentName, physicalID)
	if err != nil {
		return current, false, err
	}
	if current.Status == k12.ModelInvocationSucceeded && current.ReusedFromPhysicalInvocationID != "" {
		return current, true, nil
	}
	isRepair := strings.HasPrefix(string(current.PhysicalUnit), "layout_repair_")
	isAdjudication := strings.HasPrefix(string(current.PhysicalUnit), "layout_adjudicate_")
	isReview := strings.HasPrefix(string(current.PhysicalUnit), "layout_review_batch_")
	if current.Status != k12.ModelInvocationPrepared || current.RecognitionPlanVersion != k12.RecognitionPlanVersionV2 ||
		(current.PhysicalUnit != k12.RecognitionPhysicalUnitWholePage && !strings.HasPrefix(string(current.PhysicalUnit), "layout_batch_") && !isRepair && !isAdjudication && !isReview) {
		return current, false, nil
	}
	parent, err := s.getModelInvocationByID(ctx, current.ParentInvocationID)
	if err != nil || parent.Attempt <= 1 {
		return current, false, err
	}
	recovery, recoveryErr := s.GetRecognitionRecoveryByParent(ctx, agentName, parent.InvocationID)
	if recoveryErr != nil && !errors.Is(recoveryErr, records.ErrNotFound) {
		return current, false, recoveryErr
	}
	recoveryParents := map[string]bool{}
	if recoveryErr == nil {
		parents, err := recognitionRecoverySourceParents(ctx, s.db, agentName, recovery.SourceParentID)
		if err != nil {
			return current, false, err
		}
		for _, id := range parents {
			recoveryParents[id] = true
		}
	}
	children, err := s.ListModelPhysicalInvocations(ctx, agentName, current.JobID)
	if err != nil {
		return current, false, err
	}
	if isAdjudication {
		for _, source := range children {
			if source.ParentInvocationID == parent.InvocationID || source.PhysicalUnit != current.PhysicalUnit || (source.Status != k12.ModelInvocationOutcomeUnknown && source.Status != k12.ModelInvocationSent) {
				continue
			}
			prior, err := s.getModelInvocationByID(ctx, source.ParentInvocationID)
			if err != nil {
				return current, false, err
			}
			if prior.Attempt < parent.Attempt && prior.RequestDigest == parent.RequestDigest {
				return current, false, fmt.Errorf("%w: prior adjudication outcome is unknown", ErrModelPhysicalInvocationConflict)
			}
		}
	}
	for _, source := range children {
		if source.ParentInvocationID == parent.InvocationID || source.PhysicalUnit != current.PhysicalUnit ||
			source.RecognitionPlanVersion != k12.RecognitionPlanVersionV2 || source.Status != k12.ModelInvocationSucceeded {
			continue
		}
		if isReview && (current.CandidateExactSetDigest == "" || source.CandidateExactSetDigest != current.CandidateExactSetDigest) {
			continue
		}
		prior, getErr := s.getModelInvocationByID(ctx, source.ParentInvocationID)
		if getErr != nil {
			return current, false, getErr
		}
		partial := prior.Status == k12.ModelInvocationReconciled && prior.FailureKind == "reconciled_partial_succeeded"
		// 明确恢复只复用其授权来源链，不把其他历史 unknown 变成可重试来源。
		partial = partial || (recoveryParents[prior.InvocationID] && prior.Status == k12.ModelInvocationOutcomeUnknown)
		if (prior.Status != k12.ModelInvocationFailed && !partial) || prior.Attempt >= parent.Attempt {
			continue
		}
		if prior.AgentName != parent.AgentName || prior.JobID != parent.JobID || prior.Stage != parent.Stage ||
			prior.RequestDigest != parent.RequestDigest ||
			!reflect.DeepEqual(prior.RouteSnapshot, parent.RouteSnapshot) ||
			!reflect.DeepEqual(prior.RequestPolicySnapshot, parent.RequestPolicySnapshot) ||
			!reflect.DeepEqual(source.RouteSnapshot, current.RouteSnapshot) ||
			!reflect.DeepEqual(source.RequestPolicySnapshot, current.RequestPolicySnapshot) {
			if partial {
				return current, false, fmt.Errorf("%w: partial recognition replay identity changed", ErrModelPhysicalInvocationConflict)
			}
			continue
		}
		currentPlan, loadErr := s.LoadRecognitionLayoutPlanRuntimeV2(ctx, agentName, parent.InvocationID)
		if loadErr != nil {
			return current, false, loadErr
		}
		priorPlan, loadErr := s.LoadRecognitionLayoutPlanRuntimeV2(ctx, agentName, prior.InvocationID)
		if loadErr != nil {
			return current, false, loadErr
		}
		projectionReplay := false
		if priorPlan.AuthorizedPlan == nil && current.PhysicalUnit == k12.RecognitionPhysicalUnitWholePage &&
			prior.Attempt == parent.Attempt-1 && prior.FailureKind == "recognize_failed" &&
			priorPlan.Header.InitialReadMode == k12.RecognitionLayoutManifestWithContentV1 {
			content, loadErr := s.LoadSucceededModelPhysicalInvocationResultContent(ctx, agentName, source.PhysicalInvocationID, source.ResultDigest)
			if loadErr != nil {
				return current, false, loadErr
			}
			projectionReplay = recognitionInitialObservationProjectionReplayable(content)
		}
		if currentPlan.Header.PageDigest != priorPlan.Header.PageDigest || (priorPlan.AuthorizedPlan == nil && !projectionReplay) {
			if partial || isRepair || isAdjudication {
				return current, false, fmt.Errorf("%w: recognition replay page or authority changed", ErrModelPhysicalInvocationConflict)
			}
			continue
		}
		if current.PhysicalUnit == k12.RecognitionPhysicalUnitWholePage {
			if currentPlan.ManifestPhysicalInvocationID != current.PhysicalInvocationID ||
				priorPlan.ManifestPhysicalInvocationID != source.PhysicalInvocationID ||
				currentPlan.HeaderDigest != current.PlanDigest || priorPlan.HeaderDigest != source.PlanDigest {
				if partial {
					return current, false, fmt.Errorf("%w: partial recognition replay manifest changed", ErrModelPhysicalInvocationConflict)
				}
				continue
			}
		} else if !isRepair && !isAdjudication {
			var classified bool
			if queryErr := s.db.QueryRowContext(ctx, `SELECT EXISTS(
                SELECT 1 FROM k12_recognition_layout_batch_settlements
                WHERE source_physical_invocation_id=? AND source_physical_result_digest=? AND classification='classified')`,
				source.PhysicalInvocationID, source.ResultDigest).Scan(&classified); queryErr != nil {
				return current, false, queryErr
			}
			if !classified {
				// 只为确定的末项单括号缺失复用原字节，新 attempt 仍须完成全部解析与结算。
				var content string
				err := s.db.QueryRowContext(ctx, `SELECT p.result_content
                        FROM k12_model_physical_invocations p
                        JOIN k12_recognition_layout_batch_settlements b ON b.source_physical_invocation_id=p.physical_invocation_id
                        WHERE p.physical_invocation_id=? AND p.agent_name=? AND p.job_id=?
                          AND p.status='succeeded' AND p.result_digest=? AND b.source_physical_result_digest=p.result_digest
                          AND b.classification='terminal_ambiguous' AND b.ambiguity_kind='unattributable'`,
					source.PhysicalInvocationID, agentName, current.JobID, source.ResultDigest).Scan(&content)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return current, false, err
				}
				if err == nil && physicalInvocationResultDigest(content) == source.ResultDigest {
					_, classified = k12.CompleteRecognitionLayoutBatchJSON(content)
				}
			}
			if !classified && isReview && prior.Status == k12.ModelInvocationReconciled && prior.FailureKind == "reconciled_partial_succeeded" &&
				sameReviewInputsForRecovery(priorPlan, currentPlan, current) {
				// 响应已入账、本地提交中断。已有不通过的结算不能当成未结算。
				var settled bool
				if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM k12_recognition_layout_batch_settlements WHERE source_physical_invocation_id=?)`, source.PhysicalInvocationID).Scan(&settled); err != nil {
					return current, false, err
				}
				classified = !settled
			}
			if !classified {
				if partial {
					return current, false, fmt.Errorf("%w: partial recognition replay batch is unsettled", ErrModelPhysicalInvocationConflict)
				}
				continue
			}
		}
		if current.PhysicalUnit != k12.RecognitionPhysicalUnitWholePage {
			if currentPlan.AuthorizedPlan == nil || priorPlan.AuthorizedPlan == nil ||
				current.PlanDigest != currentPlan.AuthorizedPlan.AuthorizedPlanDigest ||
				source.PlanDigest != priorPlan.AuthorizedPlan.AuthorizedPlanDigest {
				if partial || isRepair || isAdjudication {
					return current, false, fmt.Errorf("%w: recognition replay plan authority changed", ErrModelPhysicalInvocationConflict)
				}
				continue
			}
			left, right := *currentPlan.AuthorizedPlan, *priorPlan.AuthorizedPlan
			// 父回执身份不同导致计划摘要不同；模型实际消费的格式、像素、题目和顺序必须全同。
			left.ManifestInvocationID, right.ManifestInvocationID = "", ""
			left.AuthorizedPlanDigest, right.AuthorizedPlanDigest = "", ""
			if !reflect.DeepEqual(left, right) {
				if partial {
					return current, false, fmt.Errorf("%w: partial recognition replay plan changed", ErrModelPhysicalInvocationConflict)
				}
				// 已明确失败的旧计划不命中复用；当前完整授权计划继续执行自己的物理调用。
				continue
			}
			if isAdjudication {
				if err := validateRecognitionAdjudicationReuse(ctx, s.db, parent, current, prior, source); err != nil {
					return current, false, err
				}
			}
			if isRepair {
				if source.CandidateExactSetDigest != current.CandidateExactSetDigest {
					return current, false, fmt.Errorf("%w: repair replay target changed", ErrModelPhysicalInvocationConflict)
				}
				for _, pair := range []struct {
					parent k12.ModelInvocation
					child  k12.ModelPhysicalInvocation
				}{{parent, current}, {prior, source}} {
					var planID string
					if err := s.db.QueryRowContext(ctx, `SELECT plan_id FROM k12_recognition_layout_plans WHERE parent_invocation_id=? AND agent_name=?`, pair.parent.InvocationID, agentName).Scan(&planID); err != nil {
						return current, false, err
					}
					// 复用同一单轮授权的原图复读，不要求旧回执已完成本地结算。
					if err := validateRecognitionLayoutRepairAuthorizationEvidenceVia(ctx, s.db, pair.parent, pair.child, planID, pair.child.PlanDigest, false); err != nil {
						return current, false, err
					}
				}
			}
		}
		var reused k12.ModelPhysicalInvocation
		err = sqliteutil.RetryOnBusy(ctx, func() error {
			var reuseErr error
			reused, reuseErr = s.reuseRecognitionReceiptOnce(ctx, current, source)
			return reuseErr
		})
		return reused, err == nil, err
	}
	return current, false, nil
}

func (s *Store) reuseRecognitionReceiptOnce(
	ctx context.Context, current, source k12.ModelPhysicalInvocation,
) (k12.ModelPhysicalInvocation, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return k12.ModelPhysicalInvocation{}, err
	}
	defer func() { _ = tx.Rollback() }()
	stored, err := getModelPhysicalInvocationByIDVia(ctx, tx, current.AgentName, current.PhysicalInvocationID)
	if err != nil {
		return stored, err
	}
	if stored.Status == k12.ModelInvocationSucceeded && stored.ReusedFromPhysicalInvocationID == source.PhysicalInvocationID {
		return stored, nil
	}
	parent, err := getModelInvocationByIDVia(ctx, tx, current.ParentInvocationID)
	if err != nil {
		return stored, err
	}
	if stored.Status != k12.ModelInvocationPrepared || parent.Status != k12.ModelInvocationSent {
		return stored, fmt.Errorf("%w: recognition reuse requires prepared child and sent parent", records.ErrIllegalTransition)
	}
	if strings.HasPrefix(string(current.PhysicalUnit), "layout_adjudicate_") {
		prior, err := getModelInvocationByIDVia(ctx, tx, source.ParentInvocationID)
		if err != nil {
			return stored, err
		}
		if err := validateRecognitionAdjudicationReuse(ctx, tx, parent, stored, prior, source); err != nil {
			return stored, err
		}
	}
	var content sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT result_content FROM k12_model_physical_invocations
        WHERE physical_invocation_id=? AND agent_name=? AND job_id=? AND status='succeeded' AND result_digest=?`,
		source.PhysicalInvocationID, current.AgentName, current.JobID, source.ResultDigest).Scan(&content)
	if err != nil {
		return stored, err
	}
	if !content.Valid || content.String == "" || physicalInvocationResultDigest(content.String) != source.ResultDigest {
		return stored, fmt.Errorf("%w: recognition reuse source content is invalid", ErrModelPhysicalInvocationConflict)
	}
	result, err := tx.ExecContext(ctx, `UPDATE k12_model_physical_invocations
        SET status='succeeded',result_digest=?,result_content=?,external_request_id='',failure_kind='',
            reused_from_physical_invocation_id=?,updated_at=?
        WHERE physical_invocation_id=? AND agent_name=? AND status='prepared'`,
		source.ResultDigest, content.String, source.PhysicalInvocationID, nowUnix(), current.PhysicalInvocationID, current.AgentName)
	if err != nil {
		return stored, err
	}
	if count, _ := result.RowsAffected(); count != 1 {
		return stored, fmt.Errorf("%w: recognition reuse lost prepared child", records.ErrIllegalTransition)
	}
	if current.PhysicalUnit == k12.RecognitionPhysicalUnitWholePage {
		result, err = tx.ExecContext(ctx, `UPDATE k12_recognition_layout_plans
            SET status='manifest_succeeded',manifest_result_digest=?,updated_at=?
            WHERE parent_invocation_id=? AND agent_name=? AND manifest_physical_invocation_id=?
              AND header_digest=? AND status='prepared_manifest'`,
			source.ResultDigest, nowUnix(), current.ParentInvocationID, current.AgentName, current.PhysicalInvocationID, current.PlanDigest)
		if err != nil {
			return stored, err
		}
		if count, _ := result.RowsAffected(); count != 1 {
			return stored, fmt.Errorf("%w: recognition reuse lost prepared manifest", records.ErrIllegalTransition)
		}
	} else if err = advanceRecognitionLayoutPlanAfterClaim(ctx, tx, current); err != nil {
		return stored, err
	}
	stored, err = getModelPhysicalInvocationByIDVia(ctx, tx, current.AgentName, current.PhysicalInvocationID)
	if err != nil {
		return stored, err
	}
	if err = tx.Commit(); err != nil {
		return stored, err
	}
	return stored, nil
}
