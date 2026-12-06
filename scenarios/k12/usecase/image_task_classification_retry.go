package usecase

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/hexagon-codes/hexclaw/scenarios/k12"
	k12storage "github.com/hexagon-codes/hexclaw/scenarios/k12/storage"
)

// classificationProviderRejection 只承接适配器已核实的失败与调度事实。
type classificationProviderRejection interface {
	DefinitiveProviderResponse
	ProviderRetryAfter() time.Duration
	ProviderRetryAllowed() bool
}

func (c *ImageTaskCoordinator) failClassificationInvocation(
	ctx context.Context,
	dispatch k12.ImageTaskDispatch,
	invocation k12.ImageTaskInvocation,
	cause error,
	failureKind string,
	unknown, retrySafe bool,
) error {
	var upstream classificationProviderRejection
	if !unknown && errors.As(cause, &upstream) && upstream.ProviderResponseStatusCode() == 429 && upstream.ProviderRetryAllowed() {
		delay := upstream.ProviderRetryAfter()
		if delay <= 0 {
			// 缺少等待提示时使用有界抖动，不让多个接入任务同时再次请求。
			delay = time.Second + rand.N(time.Second)
		}
		now := time.Now()
		retryAt := time.Unix(dispatch.AutomaticDeadlineAt, 0)
		if delay < retryAt.Sub(now) {
			retryAt = now.Add(delay)
		}
		return c.Records.FailImageTaskClassificationRejection(ctx, dispatch.AgentName, invocation.InvocationID,
			k12.ImageTaskProviderRejection{Format: k12.ImageTaskProviderRejectionFormat, StatusCode: 429, RetryAtMilli: retryAt.UnixMilli()})
	}
	return c.Records.FailImageTaskInvocation(ctx, dispatch.AgentName, invocation.InvocationID, failureKind, unknown, retrySafe)
}

func (c *ImageTaskCoordinator) prepareAutomaticClassificationRetry(
	ctx context.Context,
	dispatch k12.ImageTaskDispatch,
) (k12.ImageTaskDispatch, error) {
	prior, err := c.Records.GetLatestImageTaskClassificationInvocation(ctx, dispatch.AgentName, dispatch.DispatchID)
	if err != nil {
		return dispatch, err
	}
	retryAt := prior.ClassificationAutomaticRetryAt(dispatch, c.now())
	if retryAt == 0 {
		return dispatch, k12storage.ErrImageTaskInvalidState
	}
	// 等待可取消，失败已落盘。进程退出后按同一拒绝回执恢复原等待时间。
	timer := time.NewTimer(max(0, time.Until(time.UnixMilli(retryAt))))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return dispatch, ctx.Err()
	case <-timer.C:
	}
	next, _, err := c.Records.PrepareImageTaskAutomaticClassificationRetry(
		ctx, dispatch.AgentName, dispatch.DispatchID, dispatch.Version, c.id("classification_retry"),
	)
	return next, err
}
