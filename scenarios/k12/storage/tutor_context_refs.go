package k12storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hexagon-codes/hexclaw/records"
	"github.com/hexagon-codes/hexclaw/scenarios/k12"
	"github.com/hexagon-codes/hexclaw/storage"
)

// TutorContextRef 指向一次真实作答；原题快照不包含可变评分。
type TutorContextRef struct {
	OwnerScope, AgentName, ConversationKey, MessageID string
	Kind, JobID, ProblemID                            string
	InputRevision                                     int
	ResultDigest, PrintedNumber, QuestionJSON         string
	RequestDigest                                     string
	CreatedAt                                         int64
}

var ErrTutorContextConflict = errors.New("tutor context message identity conflict")

const tutorContextColumns = `owner_scope,agent_name,conversation_key,message_id,kind,job_id,problem_id,input_revision,result_digest,printed_number,question_json,request_digest,created_at`

// TutorConversationKey 显式包含物理实例，避免不同 IM 机器人的相同会话 ID 串联。
func TutorConversationKey(platform, instance, session string) string {
	value, _ := json.Marshal([]string{platform, instance, session})
	return string(value)
}

func scanTutorContext(row rowScanner) (TutorContextRef, error) {
	var ref TutorContextRef
	err := row.Scan(&ref.OwnerScope, &ref.AgentName, &ref.ConversationKey, &ref.MessageID,
		&ref.Kind, &ref.JobID, &ref.ProblemID, &ref.InputRevision, &ref.ResultDigest,
		&ref.PrintedNumber, &ref.QuestionJSON, &ref.RequestDigest, &ref.CreatedAt)
	return ref, err
}

// UnconfirmedPhotoStage 只读已经送达的未确认通知与仍未确认的原任务。
// 未引用时先确定最近的收件再校验状态，不能跳过较新的作业去找旧失败。
func (s *Store) UnconfirmedPhotoStage(ctx context.Context, receipt InboundPhotoReceipt, sender, alias, replyTo string) (string, error) {
	id := receipt.Identity
	if id.Platform != "dingtalk" || id.InstanceID == "" || id.ChatID == "" || sender == "" ||
		receipt.AgentName == "" || receipt.OwnerScope == "" || receipt.BindingID == "" {
		return "", nil
	}
	const query = `WITH inbox AS (
		SELECT i.provider_message_id, i.received_at_ms, i.route_json, i.page_count,
			dense_rank() OVER (ORDER BY i.received_at_ms DESC) AS recency,
			count(*) OVER (PARTITION BY i.received_at_ms) AS ties
		FROM im_photo_intakes i
		WHERE i.platform=?1 AND i.instance_id=?2 AND i.chat_id=?3 AND i.sender_id=?4
	)
	SELECT CASE WHEN h.dispatch_id IS NULL THEN 'classification' ELSE j.failed_stage END, dr.updated_at
	FROM inbox i JOIN k12_im_inbound_receipts r
		ON r.platform=?1 AND r.instance_id=?2 AND r.chat_id=?3 AND r.provider_message_id=i.provider_message_id
	JOIN k12_im_inbound_pages p ON p.source_receipt_id=r.receipt_id
	JOIN k12_im_inbound_dispatches d ON d.receipt_id=p.receipt_id
	JOIN k12_delivery_receipts dr ON dr.agent_name=r.agent_name AND dr.binding_id=r.binding_id
		AND dr.platform=r.platform AND dr.instance_id=r.instance_id AND dr.chat_id=r.chat_id
		AND dr.object_kind='dingtalk_photo_status_notice' AND dr.object_id=p.receipt_id||':outcome_unknown'
		AND dr.status='delivered' AND dr.part_kind='markdown'
	LEFT JOIN k12_homework_submissions h ON h.agent_name=r.agent_name AND h.dispatch_id=d.image_task_id
	LEFT JOIN k12_grading_jobs j ON j.agent_name=h.agent_name AND j.record_id=h.grading_job_id
	WHERE r.owner_scope=?5 AND r.agent_name=?6 AND r.binding_id=?7 AND r.page_count=i.page_count
		AND json_extract(i.route_json,'$.AgentName')=r.agent_name AND json_extract(i.route_json,'$.BindingID')=r.binding_id
		AND d.final_artifact_id='' AND (
			(j.status='outcome_unknown' AND (j.failure_kind='provider_outcome_unknown' OR
				(j.failed_stage='assessing' AND j.failure_kind='item_invocation_outcome_unknown')))
			OR (h.dispatch_id IS NULL AND EXISTS (
				SELECT 1 FROM k12_image_task_dispatches t
				WHERE t.agent_name=r.agent_name AND t.dispatch_id=d.image_task_id
					AND t.status IN ('routing','failed') AND t.classification_invocation_id <> ''
					AND t.target_object_id=''
					AND (SELECT v.status FROM k12_image_task_invocations v
						WHERE v.agent_name=t.agent_name AND v.dispatch_id=t.dispatch_id AND v.operation='classification'
						ORDER BY v.attempt DESC,v.created_at DESC LIMIT 1)='outcome_unknown'
			)))
		AND ((?8='' AND i.recency=1 AND i.ties=1 AND i.page_count=1)
		  OR (?8<>'' AND (dr.external_message_id=?8 OR (i.page_count=1 AND r.provider_message_id=?8))))
	LIMIT 2`
	// 通知、任务与普通会话在同一读快照上判定，避免并发新图切换来源。
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, query, id.Platform, id.InstanceID, id.ChatID, sender, receipt.OwnerScope, receipt.AgentName, receipt.BindingID, replyTo)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var stage string
	var sent int64
	if !rows.Next() {
		return "", rows.Err()
	}
	if err = rows.Scan(&stage, &sent); err != nil {
		return "", err
	}
	if rows.Next() || rows.Err() != nil {
		return "", rows.Err()
	}
	if replyTo == "" {
		// 普通聊天晚于图片通知时，裸追问没有可靠指向。旧会话名仅用于否决，
		// 不能作为选中作业的正证据。
		var last time.Time
		err = tx.QueryRowContext(ctx, `SELECT m.created_at FROM messages m JOIN sessions s ON s.id=m.session_id
			WHERE s.user_id=? AND s.platform=? AND s.instance_id IN (?,?) AND s.chat_id=? AND m.role IN ('user','assistant')
			ORDER BY m.created_at DESC LIMIT 1`, sender, id.Platform, id.InstanceID, alias, id.ChatID).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if last.Unix() >= sent {
			return "", nil
		}
	}
	return stage, nil
}

// TutorSourceIdentity 只投影已存在的任务入站身份，不从展示文本猜测消息或 owner。
func (s *Store) TutorSourceIdentity(ctx context.Context, dispatch k12.ImageTaskDispatch) (TutorContextRef, error) {
	return tutorSourceIdentityVia(ctx, s.db, dispatch)
}

// TutorHomeworkDispatchForMessage 只从同作用域的明确消息关联读取作业，不按时间选择来源。
// 多份作业共享该消息时返回歧义；无当前有效来源时返回 ErrNotFound。
func (s *Store) TutorHomeworkDispatchForMessage(ctx context.Context, scope TutorContextRef, messageID string) (string, bool, error) {
	if scope.OwnerScope == "" || scope.AgentName == "" || scope.ConversationKey == "" || messageID == "" {
		return "", false, records.ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT h.dispatch_id
		FROM k12_tutor_context_refs r JOIN k12_homework_submissions h
		ON h.agent_name=r.agent_name AND h.grading_job_id=r.job_id
		WHERE r.owner_scope=? AND r.agent_name=? AND r.conversation_key=? AND r.message_id=?
		AND r.input_revision=(SELECT a.input_revision FROM k12_grading_assessment_items a
			WHERE a.agent_name=r.agent_name AND a.job_id=r.job_id AND a.problem_id=r.problem_id AND a.current_disposition='current')`,
		scope.OwnerScope, scope.AgentName, scope.ConversationKey, messageID)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	var dispatches []string
	for rows.Next() {
		var dispatchID string
		if err := rows.Scan(&dispatchID); err != nil {
			return "", false, err
		}
		dispatches = append(dispatches, dispatchID)
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	if len(dispatches) == 0 {
		return "", false, records.ErrNotFound
	}
	if len(dispatches) != 1 {
		return "", true, nil
	}
	return dispatches[0], false, nil
}

// TutorHomeworkReferences 从明确任务编号读取同一物理会话内已登记的原题。
func (s *Store) TutorHomeworkReferences(ctx context.Context, scope TutorContextRef, dispatchID string) ([]TutorContextRef, error) {
	if scope.OwnerScope == "" || scope.AgentName == "" || scope.ConversationKey == "" || dispatchID == "" {
		return nil, records.ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+tutorContextColumns+` FROM k12_tutor_context_refs r
		WHERE owner_scope=? AND agent_name=? AND conversation_key=? AND kind='source'
		AND job_id IN (SELECT grading_job_id FROM k12_homework_submissions WHERE agent_name=? AND dispatch_id=?)
		AND input_revision=(SELECT input_revision FROM k12_grading_assessment_items a
			WHERE a.agent_name=r.agent_name AND a.job_id=r.job_id AND a.problem_id=r.problem_id AND a.current_disposition='current')
		ORDER BY rowid`, scope.OwnerScope, scope.AgentName, scope.ConversationKey, scope.AgentName, dispatchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []TutorContextRef
	seen := make(map[string]bool)
	for rows.Next() {
		ref, err := scanTutorContext(rows)
		if err != nil {
			return nil, err
		}
		key := ref.JobID + "\x00" + ref.ProblemID
		if !seen[key] {
			seen[key] = true
			refs = append(refs, ref)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, records.ErrNotFound
	}
	return refs, nil
}

func tutorSourceIdentityVia(ctx context.Context, q dbQueryer, dispatch k12.ImageTaskDispatch) (TutorContextRef, error) {
	var owner string
	err := q.QueryRowContext(ctx, `SELECT owner_scope FROM k12_image_task_owner_scopes WHERE agent_name=? AND dispatch_id=?`, dispatch.AgentName, dispatch.DispatchID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return TutorContextRef{}, records.ErrNotFound
	}
	if err != nil {
		return TutorContextRef{}, err
	}
	ref := TutorContextRef{OwnerScope: owner, AgentName: dispatch.AgentName, MessageID: dispatch.SourceRef, Kind: "source"}
	switch dispatch.SourceKind {
	case k12.ImageTaskSourceDesktop:
		if dispatch.SourceSessionID == "" {
			return ref, records.ErrNotFound
		}
		ref.ConversationKey = TutorConversationKey("desktop", "", dispatch.SourceSessionID)
	case k12.ImageTaskSourceIM:
		var platform, instance, chat string
		err = q.QueryRowContext(ctx, `SELECT r.platform,r.instance_id,r.chat_id,r.provider_message_id
			FROM k12_im_inbound_receipts r JOIN k12_im_inbound_pages p ON p.source_receipt_id=r.receipt_id
			JOIN k12_im_inbound_dispatches d ON d.receipt_id=p.receipt_id
			WHERE d.image_task_id=? AND r.owner_scope=? AND r.agent_name=?`,
			dispatch.DispatchID, owner, dispatch.AgentName).Scan(&platform, &instance, &chat, &ref.MessageID)
		if errors.Is(err, sql.ErrNoRows) {
			return ref, records.ErrNotFound
		}
		if err != nil {
			return ref, err
		}
		ref.ConversationKey = TutorConversationKey(platform, instance, chat)
	default:
		return ref, records.ErrNotFound
	}
	return ref, nil
}

// SaveTutorSourceRefs 在结果交付时登记已确认原题，重复读取不增加记录。
func (s *Store) SaveTutorSourceRefs(ctx context.Context, refs []TutorContextRef) error {
	if len(refs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveTutorSourceRefsTx(ctx, tx, refs); err != nil {
		return err
	}
	return tx.Commit()
}

func saveTutorSourceRefsTx(ctx context.Context, tx *sql.Tx, refs []TutorContextRef) error {
	for _, ref := range refs {
		if ref.Kind != "source" || ref.OwnerScope == "" || ref.AgentName == "" || ref.ConversationKey == "" || ref.MessageID == "" || !json.Valid([]byte(ref.QuestionJSON)) {
			return fmt.Errorf("tutor source identity is incomplete")
		}
		item, err := getGradingAssessmentItemVia(ctx, tx, ref.AgentName, ref.JobID, ref.ProblemID)
		if err != nil {
			return err
		}
		if item.InputRevision != ref.InputRevision || item.ResultDigest != ref.ResultDigest {
			return ErrTutorContextConflict
		}
		ref.CreatedAt = time.Now().Unix()
		if err := insertTutorRef(ctx, tx, ref); err != nil {
			return err
		}
		stored, err := scanTutorContext(tx.QueryRowContext(ctx, `SELECT `+tutorContextColumns+` FROM k12_tutor_context_refs
			WHERE owner_scope=? AND agent_name=? AND conversation_key=? AND message_id=? AND job_id=? AND problem_id=? AND input_revision=?`,
			ref.OwnerScope, ref.AgentName, ref.ConversationKey, ref.MessageID, ref.JobID, ref.ProblemID, ref.InputRevision))
		if err != nil {
			return err
		}
		if stored.Kind != ref.Kind || stored.QuestionJSON != ref.QuestionJSON || stored.PrintedNumber != ref.PrintedNumber || stored.ResultDigest != ref.ResultDigest {
			return ErrTutorContextConflict
		}
	}
	return nil
}

func insertTutorRef(ctx context.Context, tx *sql.Tx, ref TutorContextRef) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO k12_tutor_context_refs (`+tutorContextColumns+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		ref.OwnerScope, ref.AgentName, ref.ConversationKey, ref.MessageID, ref.Kind, ref.JobID,
		ref.ProblemID, ref.InputRevision, ref.ResultDigest, ref.PrintedNumber, ref.QuestionJSON, ref.RequestDigest, ref.CreatedAt)
	return err
}

// commitTutorFinalReferences 将原题关联和终稿一起提交，重启不依赖页面再次读取。
func commitTutorFinalReferences(ctx context.Context, tx *sql.Tx, artifact k12.GradingFinalArtifact) error {
	var dispatchID string
	err := tx.QueryRowContext(ctx, `SELECT dispatch_id FROM k12_homework_submissions WHERE agent_name=? AND grading_job_id=?`, artifact.AgentName, artifact.JobID).Scan(&dispatchID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	dispatch, err := getImageTaskDispatch(ctx, tx, artifact.AgentName, dispatchID, "")
	if err != nil {
		return err
	}
	base, err := tutorSourceIdentityVia(ctx, tx, dispatch)
	if errors.Is(err, records.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT problem_id,input_revision,result_digest,result_json FROM k12_grading_assessment_items WHERE agent_name=? AND job_id=? AND current_disposition='current'`, artifact.AgentName, artifact.JobID)
	if err != nil {
		return err
	}
	var refs []TutorContextRef
	for rows.Next() {
		ref := base
		ref.JobID = artifact.JobID
		var result string
		if err := rows.Scan(&ref.ProblemID, &ref.InputRevision, &ref.ResultDigest, &result); err != nil {
			rows.Close()
			return err
		}
		var payload struct{ Recognized json.RawMessage }
		if err := json.Unmarshal([]byte(result), &payload); err != nil {
			rows.Close()
			return err
		}
		var question struct {
			ProblemID        string   `json:"problem_id"`
			SourceNumberPath []string `json:"source_number_path"`
		}
		if len(payload.Recognized) == 0 {
			continue
		}
		if err := json.Unmarshal(payload.Recognized, &question); err != nil {
			rows.Close()
			return err
		}
		if question.ProblemID != ref.ProblemID {
			continue
		}
		ref.QuestionJSON = string(payload.Recognized)
		if len(question.SourceNumberPath) > 0 {
			ref.PrintedNumber = NormalizeTutorPrintedNumber(question.SourceNumberPath[len(question.SourceNumberPath)-1])
		}
		refs = append(refs, ref)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	return saveTutorSourceRefsTx(ctx, tx, refs)
}

// ResolveTutorContext 重放保持同一作答；无明确引用时要求任务和原印刷题号均唯一。
func (s *Store) ResolveTutorContext(ctx context.Context, scope TutorContextRef, replyTo, number, query string) (TutorContextRef, bool, error) {
	if scope.OwnerScope == "" || scope.AgentName == "" || scope.ConversationKey == "" || scope.MessageID == "" {
		return TutorContextRef{}, false, records.ErrNotFound
	}
	sum := sha256.Sum256([]byte(replyTo + "\x00" + query))
	digest := hex.EncodeToString(sum[:])
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TutorContextRef{}, false, err
	}
	defer tx.Rollback()
	// 先取得同一数据库写事务，解析和绑定间不允许另一个来源改变候选集合。
	if _, err := tx.ExecContext(ctx, `UPDATE k12_tutor_context_refs SET created_at=created_at WHERE owner_scope=? AND agent_name=? AND conversation_key=? AND message_id=?`, scope.OwnerScope, scope.AgentName, scope.ConversationKey, scope.MessageID); err != nil {
		return TutorContextRef{}, false, err
	}
	ref, err := scanTutorContext(tx.QueryRowContext(ctx, `SELECT `+tutorContextColumns+` FROM k12_tutor_context_refs WHERE owner_scope=? AND agent_name=? AND conversation_key=? AND message_id=? AND kind='followup'`, scope.OwnerScope, scope.AgentName, scope.ConversationKey, scope.MessageID))
	if err == nil {
		if ref.RequestDigest != digest {
			return ref, false, ErrTutorContextConflict
		}
		return ref, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ref, false, err
	}
	filter := " AND kind='source'"
	args := []any{scope.OwnerScope, scope.AgentName, scope.ConversationKey}
	if strings.TrimSpace(replyTo) != "" {
		filter = " AND message_id=?"
		args = append(args, replyTo)
	} else {
		// 只有已明确绑定的追问可以延续当前题；新来源到达后重新消除歧义。
		// rowid 表示事务内登记次序，避免同秒消息依靠时间戳猜先后。
		last, lastErr := scanTutorContext(tx.QueryRowContext(ctx, `SELECT `+tutorContextColumns+` FROM k12_tutor_context_refs
			WHERE owner_scope=? AND agent_name=? AND conversation_key=? ORDER BY rowid DESC LIMIT 1`, args...))
		if lastErr != nil && !errors.Is(lastErr, sql.ErrNoRows) {
			return ref, false, lastErr
		}
		if lastErr == nil && number == "" {
			continued, err := tutorConversationContinuedAfter(ctx, tx, scope, last)
			if err != nil {
				return ref, false, err
			}
			if continued {
				return ref, false, records.ErrNotFound
			}
		}
		if lastErr == nil && last.Kind == "followup" {
			filter += " AND job_id=?"
			args = append(args, last.JobID)
			if number == "" {
				filter += " AND problem_id=? AND input_revision=?"
				args = append(args, last.ProblemID, last.InputRevision)
			}
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+tutorContextColumns+` FROM k12_tutor_context_refs WHERE owner_scope=? AND agent_name=? AND conversation_key=?`+filter, args...)
	if err != nil {
		return ref, false, err
	}
	var candidates []TutorContextRef
	jobs := map[string]bool{}
	seen := map[string]bool{}
	for rows.Next() {
		candidate, err := scanTutorContext(rows)
		if err != nil {
			rows.Close()
			return ref, false, err
		}
		jobs[candidate.JobID] = true
		key := fmt.Sprintf("%s\x00%s\x00%d", candidate.JobID, candidate.ProblemID, candidate.InputRevision)
		if !seen[key] && matchesTutorNumber(candidate, number) {
			seen[key] = true
			candidates = append(candidates, candidate)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return ref, false, err
	}
	if len(jobs) == 0 {
		return ref, false, records.ErrNotFound
	}
	if len(jobs) != 1 || len(candidates) != 1 {
		return ref, true, nil
	}
	ref = candidates[0]
	ref.Kind, ref.MessageID, ref.RequestDigest, ref.CreatedAt = "followup", scope.MessageID, digest, time.Now().Unix()
	if err := insertTutorRef(ctx, tx, ref); err != nil {
		return ref, false, err
	}
	return ref, false, tx.Commit()
}

// 普通文字话题继续后，裸指代由现有会话上下文处理，不能被旧图片索引接管。
// 这里只否决隐式关联，不选择另一份作业或读取历史图片。
func tutorConversationContinuedAfter(ctx context.Context, tx *sql.Tx, scope, source TutorContextRef) (bool, error) {
	var key []string
	if json.Unmarshal([]byte(scope.ConversationKey), &key) != nil || len(key) != 3 {
		return false, nil
	}
	filter := ""
	var args []any
	switch key[0] {
	case "desktop":
		filter, args = "s.id=?", []any{key[2]}
	case "dingtalk":
		filter, args = "s.platform=? AND s.instance_id=? AND s.chat_id=?", []any{key[0], key[1], key[2]}
	default:
		return false, nil
	}
	started := time.Unix(source.CreatedAt, 0)
	if source.Kind == "source" {
		var inputAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT min(COALESCE(NULLIF(i.received_at_ms,0),d.created_at*1000))
			FROM k12_homework_submissions h JOIN k12_image_task_dispatches d
				ON d.agent_name=h.agent_name AND d.dispatch_id=h.dispatch_id
			LEFT JOIN k12_im_inbound_dispatches inbound ON inbound.image_task_id=d.dispatch_id
			LEFT JOIN k12_im_inbound_pages page ON page.receipt_id=inbound.receipt_id
			LEFT JOIN k12_im_inbound_receipts receipt ON receipt.receipt_id=page.source_receipt_id
				AND receipt.owner_scope=? AND receipt.agent_name=?
			LEFT JOIN im_photo_intakes i ON i.platform=receipt.platform AND i.instance_id=receipt.instance_id
				AND i.chat_id=receipt.chat_id AND i.provider_message_id=receipt.provider_message_id
			WHERE h.agent_name=? AND h.grading_job_id=? AND (d.source_ref=? OR receipt.provider_message_id=?)`,
			scope.OwnerScope, scope.AgentName, scope.AgentName, source.JobID, source.MessageID, source.MessageID).Scan(&inputAt)
		if err != nil {
			return false, err
		}
		if inputAt.Valid && inputAt.Int64 > 0 {
			started = time.UnixMilli(inputAt.Int64)
		}
	}
	// 钉钉引用使用平台消息号，聊天消息使用按物理实例派生的请求号。
	currentID, sourceID := scope.MessageID, source.MessageID
	if key[0] == "dingtalk" {
		currentID = storage.IMRequestIDForEvent(key[0], key[1], scope.MessageID)
		sourceID = storage.IMRequestIDForEvent(key[0], key[1], source.MessageID)
	}
	args = append(args, scope.MessageID, source.MessageID, currentID, sourceID)
	rows, err := tx.QueryContext(ctx, `SELECT m.created_at FROM messages m JOIN sessions s ON s.id=m.session_id
		WHERE `+filter+` AND s.status=1 AND m.role='user' AND m.id NOT IN (?,?,?,?)
		ORDER BY m.rowid DESC`, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var last time.Time
		if err := rows.Scan(&last); err != nil {
			return false, err
		}
		// 原始收件优先于结果完成时间；旧记录只有秒级时间时，同秒不猜来源。
		if !last.Before(started) {
			return true, nil
		}
	}
	return false, rows.Err()
}

func matchesTutorNumber(ref TutorContextRef, number string) bool {
	if number == "" || ref.PrintedNumber == number {
		return true
	}
	if !strings.Contains(number, ".") {
		return false
	}
	var q struct {
		SourceNumberPath []string `json:"source_number_path"`
	}
	if json.Unmarshal([]byte(ref.QuestionJSON), &q) != nil {
		return false
	}
	parts := strings.Split(number, ".")
	if len(q.SourceNumberPath) != len(parts) {
		return false
	}
	for i, v := range q.SourceNumberPath {
		if NormalizeTutorPrintedNumber(v) != parts[i] {
			return false
		}
	}
	return true
}

// NormalizeTutorPrintedNumber 只规范化原文中明确存在的题号。
func NormalizeTutorPrintedNumber(raw string) string {
	raw = strings.Trim(strings.TrimSpace(raw), "（）().、． ")
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return strconv.Itoa(n)
	}
	digits := map[rune]int{'一': 1, '二': 2, '三': 3, '四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9}
	n, last := 0, 0
	for _, r := range raw {
		if r == '十' || r == '百' {
			unit := 10
			if r == '百' {
				unit = 100
			}
			if last == 0 {
				last = 1
			}
			n += last * unit
			last = 0
		} else if v, ok := digits[r]; ok {
			last = v
		} else {
			return ""
		}
	}
	if n+last == 0 {
		return ""
	}
	return strconv.Itoa(n + last)
}
