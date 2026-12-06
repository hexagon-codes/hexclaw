package k12

import (
	"encoding/json"
	"time"
)

// ImageTaskProviderRejection 只保存明确拒绝的调度事实，不包含供应商正文或凭据。
type ImageTaskProviderRejection struct {
	Format       string `json:"format"`
	StatusCode   int    `json:"status_code"`
	RetryAtMilli int64  `json:"retry_at_millis"`
}

const ImageTaskProviderRejectionFormat = "provider_rejection_v1"

// ClassificationAutomaticRetryAt 将领域恢复资格投影给执行者和渠道。
// 旧失败、未知结果和耗尽窗口均不能据当前默认策略增加一次发送。
func (i ImageTaskInvocation) ClassificationAutomaticRetryAt(d ImageTaskDispatch, now int64) int64 {
	if d.Status != ImageTaskStatusFailed || !d.RetrySafe || d.TargetObjectID != "" ||
		d.FailureKind != "classification_rate_limited" || i.ErrorKind != d.FailureKind ||
		i.DispatchID != d.DispatchID || i.AgentName != d.AgentName ||
		i.Operation != ImageTaskOperationClassification || i.Status != ImageTaskInvocationFailed ||
		!i.RetrySafe || i.Attempt != 1 || d.AutomaticDeadlineAt <= now ||
		i.DeadlineAt != d.AutomaticDeadlineAt {
		return 0
	}
	var receipt ImageTaskProviderRejection
	if json.Unmarshal([]byte(i.ResultJSON), &receipt) != nil ||
		receipt.Format != ImageTaskProviderRejectionFormat || receipt.StatusCode != 429 ||
		receipt.RetryAtMilli <= 0 || receipt.RetryAtMilli >= d.AutomaticDeadlineAt*int64(time.Second/time.Millisecond) {
		return 0
	}
	return receipt.RetryAtMilli
}
