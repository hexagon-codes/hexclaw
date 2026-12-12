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
		i.ErrorKind != d.FailureKind || i.DispatchID != d.DispatchID || i.AgentName != d.AgentName ||
		d.AutomaticDeadlineAt <= now || i.DeadlineAt != d.AutomaticDeadlineAt {
		return 0
	}
	receipt, ok := i.InitialClassificationRateLimit()
	if !ok {
		return 0
	}
	return receipt.RetryAtMilli
}

// InitialClassificationRateLimit 只核对首次分类的拒绝回执和原窗口。
// 能否继续发送仍由 ClassificationAutomaticRetryAt 结合当前任务状态判断。
func (i ImageTaskInvocation) InitialClassificationRateLimit() (ImageTaskProviderRejection, bool) {
	var receipt ImageTaskProviderRejection
	if i.Operation != ImageTaskOperationClassification || i.Status != ImageTaskInvocationFailed ||
		i.ErrorKind != "classification_rate_limited" || !i.RetrySafe || i.Attempt != 1 ||
		json.Unmarshal([]byte(i.ResultJSON), &receipt) != nil ||
		receipt.Format != ImageTaskProviderRejectionFormat || receipt.StatusCode != 429 ||
		receipt.RetryAtMilli <= 0 || receipt.RetryAtMilli >= i.DeadlineAt*int64(time.Second/time.Millisecond) {
		return ImageTaskProviderRejection{}, false
	}
	return receipt, true
}
