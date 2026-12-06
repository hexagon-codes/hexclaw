package k12storage

import (
	"context"
	"strings"

	"github.com/hexagon-codes/hexclaw/records"
)

// 仅显式开始了新分类尝试的旧已知失败可接续，原成功、取消及未知回执均不重开。
const inboundPhotoClassificationRetryReady = `d.terminal_status='failed' AND d.terminal_stage='image_task'
    AND d.failure_kind IN ('classification_provider_failed','classification_retry_failed','classification_rate_limited')
    AND d.processing_status='image_task_submitted' AND d.reply_status='pending'
    AND EXISTS (
        SELECT 1 FROM k12_im_inbound_pages page
        JOIN k12_im_inbound_receipts receipt ON receipt.receipt_id=page.source_receipt_id
        JOIN k12_image_task_dispatches task ON task.agent_name=receipt.agent_name AND task.dispatch_id=d.image_task_id
        JOIN k12_image_task_invocations latest ON latest.agent_name=task.agent_name AND latest.dispatch_id=task.dispatch_id
        WHERE page.receipt_id=d.receipt_id AND task.status IN ('routing','routed')
          AND latest.operation='classification' AND latest.attempt>1 AND latest.created_at>=d.updated_at
          AND latest.status IN ('prepared','sent','succeeded')
          AND NOT EXISTS (SELECT 1 FROM k12_image_task_invocations newer
              WHERE newer.agent_name=latest.agent_name AND newer.dispatch_id=latest.dispatch_id
                AND newer.operation='classification' AND newer.attempt>latest.attempt)
          AND EXISTS (SELECT 1 FROM k12_image_task_invocations prior
              WHERE prior.agent_name=latest.agent_name AND prior.dispatch_id=latest.dispatch_id
                AND prior.operation='classification' AND prior.attempt=latest.attempt-1
                AND prior.status='failed' AND prior.retry_safe=1)
    )`

// ResumeInboundPhotoAfterClassificationRetry 只接续原收条的投递生命周期，不调用模型。
func (s *Store) ResumeInboundPhotoAfterClassificationRetry(
	ctx context.Context, agentName, receiptID string, expectedVersion int64,
) (InboundPhotoBundle, bool, error) {
	agentName, receiptID = strings.TrimSpace(agentName), strings.TrimSpace(receiptID)
	current, err := s.GetInboundPhoto(ctx, agentName, receiptID)
	if err != nil {
		return current, false, err
	}
	if current.Dispatch.Version != expectedVersion {
		return current, false, records.ErrVersionConflict
	}
	result, err := s.db.ExecContext(ctx, `UPDATE k12_im_inbound_dispatches AS d
        SET terminal_status='',terminal_stage='',failure_kind='',updated_at=?,version=version+1
        WHERE d.receipt_id=? AND d.version=? AND (`+inboundPhotoClassificationRetryReady+`)
          AND EXISTS (SELECT 1 FROM k12_im_inbound_pages p
              JOIN k12_im_inbound_receipts r ON r.receipt_id=p.source_receipt_id
              WHERE p.receipt_id=d.receipt_id AND r.agent_name=?)`, nowUnix(), receiptID, expectedVersion, agentName)
	if err != nil {
		return current, false, err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return current, false, err
	}
	current, err = s.GetInboundPhoto(ctx, agentName, receiptID)
	return current, true, err
}
