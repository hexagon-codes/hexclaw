package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hexagon-codes/ai-core/transport"
	"github.com/hexagon-codes/hexclaw/records"
	"github.com/hexagon-codes/hexclaw/scenarios/k12"
)

type rateLimitedClassification struct {
	calls    int
	failures int
	err      error
	onReject func()
}

func (f *rateLimitedClassification) ClassifyImageTask(context.Context, ImageTaskClassificationInput) (ImageTaskClassification, error) {
	f.calls++
	if f.calls <= f.failures {
		if f.onReject != nil {
			f.onReject()
		}
		return ImageTaskClassification{}, f.err
	}
	return ImageTaskClassification{Intent: k12.ImageTaskIntentBlankWorksheet, IntentEvidence: []string{"printed geometry without handwriting"}, Confidence: .99}, nil
}

type rejectedClassification struct{ *transport.ProviderError }

func (e rejectedClassification) ProviderResponseStatusCode() int   { return e.StatusCode }
func (e rejectedClassification) Unwrap() error                     { return e.ProviderError }
func (e rejectedClassification) ProviderRetryAfter() time.Duration { return e.RetryAfter }
func (e rejectedClassification) ProviderRetryAllowed() bool {
	return e.StatusCode == 429 && e.Body == ""
}

func TestClassificationRateLimitContinuesWithinOriginalWindow(t *testing.T) {
	c, grading := newImageTaskCoordinatorForTest(t, nil)
	c.Now = func() int64 { return time.Now().Unix() }
	classifier := &rateLimitedClassification{failures: 1, err: rejectedClassification{&transport.ProviderError{StatusCode: 429, RetryAfter: 40 * time.Millisecond}}}
	c.Classifier = classifier
	created, _, err := c.Create(t.Context(), testCreateImageTaskInput())
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	view, err := c.Run(t.Context(), "mingming", created.Dispatch.DispatchID)
	if err != nil || classifier.calls != 2 || grading.starts != 1 || time.Since(started) < 40*time.Millisecond {
		t.Fatalf("recovery calls=%d grading=%d elapsed=%s err=%v", classifier.calls, grading.starts, time.Since(started), err)
	}
	if view.Dispatch.AutomaticDeadlineAt != created.Dispatch.AutomaticDeadlineAt || view.Dispatch.AutomaticStartedAt != created.Dispatch.AutomaticStartedAt {
		t.Fatal("automatic retry extended the parent window")
	}
	prior, err := c.Records.GetImageTaskInvocation(t.Context(), "mingming", created.Dispatch.ClassificationInvocationID)
	if err != nil || prior.Status != k12.ImageTaskInvocationFailed || prior.ErrorKind != "classification_rate_limited" || prior.ResultDigest == "" {
		t.Fatalf("original rejection missing: %+v err=%v", prior, err)
	}
	latest, err := c.Records.GetLatestImageTaskClassificationInvocation(t.Context(), "mingming", created.Dispatch.DispatchID)
	if err != nil || latest.Attempt != 2 || latest.Status != k12.ImageTaskInvocationSucceeded || latest.DeadlineAt != prior.DeadlineAt || latest.RequestDigest != prior.RequestDigest {
		t.Fatalf("new attempt lost original identity/budget: %+v err=%v", latest, err)
	}
	if _, err := c.Get(t.Context(), "mingming", view.Dispatch.DispatchID); err != nil || classifier.calls != 2 {
		t.Fatal("reading the task caused another provider call")
	}
}

func TestClassificationAutomaticRetryExcludesUnknownQuotaAndExhaustedWindow(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failure  error
		failures int
		calls    int
		unknown  bool
	}{
		{"second rejection", rejectedClassification{&transport.ProviderError{StatusCode: 429, RetryAfter: time.Millisecond}}, 2, 2, false},
		{"quota exhausted", rejectedClassification{&transport.ProviderError{StatusCode: 429, Body: `{"error":{"code":"insufficient_quota"}}`}}, 1, 1, false},
		{"wait beyond deadline", rejectedClassification{&transport.ProviderError{StatusCode: 429, RetryAfter: time.Hour}}, 1, 1, false},
		{"authentication", rejectedClassification{&transport.ProviderError{StatusCode: 401}}, 1, 1, false},
		{"sent without response", context.DeadlineExceeded, 1, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newImageTaskCoordinatorForTest(t, nil)
			c.Now = func() int64 { return time.Now().Unix() }
			classifier := &rateLimitedClassification{failures: tc.failures, err: tc.failure}
			c.Classifier = classifier
			created, _, err := c.Create(t.Context(), testCreateImageTaskInput())
			if err != nil {
				t.Fatal(err)
			}
			_, _ = c.Run(t.Context(), "mingming", created.Dispatch.DispatchID)
			view, err := c.Get(t.Context(), "mingming", created.Dispatch.DispatchID)
			if err != nil || classifier.calls != tc.calls || view.ClassificationRetryPending {
				t.Fatalf("calls=%d retry_pending=%v err=%v", classifier.calls, view.ClassificationRetryPending, err)
			}
			if (view.ClassificationInvocationStatus == k12.ImageTaskInvocationOutcomeUnknown) != tc.unknown {
				t.Fatal("known rejection and unknown execution were conflated")
			}
			if _, err := c.Recover(t.Context(), []string{"mingming"}); err != nil || classifier.calls != tc.calls {
				t.Fatal("restart replayed an ineligible failure")
			}
		})
	}
}

func TestClassificationRateLimitWaitSurvivesWorkerCancellation(t *testing.T) {
	c, _ := newImageTaskCoordinatorForTest(t, nil)
	c.Now = func() int64 { return time.Now().Unix() }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	classifier := &rateLimitedClassification{failures: 1, err: rejectedClassification{&transport.ProviderError{StatusCode: 429, RetryAfter: 60 * time.Millisecond}}, onReject: cancel}
	c.Classifier = classifier
	created, _, err := c.Create(t.Context(), testCreateImageTaskInput())
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Run(ctx, "mingming", created.Dispatch.DispatchID)
	if err == nil || classifier.calls != 1 {
		t.Fatal("canceled worker continued sending")
	}
	view, err := c.Get(t.Context(), "mingming", created.Dispatch.DispatchID)
	if err != nil || !view.ClassificationRetryPending || view.ClassificationInvocationStatus != k12.ImageTaskInvocationFailed {
		t.Fatalf("known rejection was lost on cancellation: %+v err=%v", view, err)
	}
	recovered, err := c.Recover(t.Context(), []string{"mingming"})
	if err != nil || recovered != 1 {
		t.Fatalf("durable rejection not recovered: %d %v", recovered, err)
	}
	wait, finish := context.WithTimeout(t.Context(), 5*time.Second)
	defer finish()
	if err := c.Wait(wait); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if classifier.calls != 2 {
		t.Fatalf("recovery calls=%d", classifier.calls)
	}
}

func TestKnownClassificationRetryRejoinsOriginalInboundSQLite(t *testing.T) {
	c, _ := newImageTaskCoordinatorForTest(t, &imageTaskClassifierStub{err: definitiveImageTaskTestError{message: "known unavailable"}})
	c.Now = func() int64 { return time.Now().Unix() }
	created, _, err := c.Create(t.Context(), testCreateImageTaskInput())
	if err != nil {
		t.Fatal(err)
	}
	failed, _ := c.Run(t.Context(), "mingming", created.Dispatch.DispatchID)
	inbound := NewInboundPhotoCoordinator(c.Records)
	bundle, _, err := inbound.Admit(t.Context(), InboundPhotoAdmission{
		OwnerScope: "owner-a", AgentName: "mingming", BindingID: "binding-a",
		Identity:  InboundPhotoIdentity{Platform: "dingtalk", InstanceID: "robot-a", ChatID: "parent-chat", ProviderMessageID: "original-photo"},
		AssetName: "geometry.jpg", AssetMIME: "image/jpeg", AssetBytes: []byte("original geometry photo"), CommandJSON: `{"kind":"k12_photo"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	linked, err := inbound.RecordImageTask(t.Context(), "mingming", bundle.Receipt.ReceiptID, bundle.Dispatch.Version, created.Dispatch.DispatchID)
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := inbound.FailTerminal(t.Context(), "mingming", bundle.Receipt.ReceiptID, linked.Version, InboundPhotoTerminalStageImageTask, "classification_provider_failed")
	if err != nil {
		t.Fatal(err)
	}
	if _, resumed, err := inbound.ResumeAfterClassificationRetry(t.Context(), "mingming", bundle.Receipt.ReceiptID, terminal.Version); err != nil || resumed {
		t.Fatal("old failure resumed without an explicit new attempt")
	}
	_, next, err := c.Records.PrepareImageTaskRetry(t.Context(), "mingming", created.Dispatch.DispatchID, failed.Dispatch.Version, "explicit-classification-retry")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := inbound.Recoverable(t.Context(), 20)
	if err != nil || len(pending) != 1 || pending[0].Receipt.ReceiptID != bundle.Receipt.ReceiptID {
		t.Fatalf("original delivery not discovered: %d %v", len(pending), err)
	}
	resumed, changed, err := inbound.ResumeAfterClassificationRetry(t.Context(), "mingming", bundle.Receipt.ReceiptID, terminal.Version)
	if err != nil || !changed || resumed.Dispatch.TerminalStatus != "" || resumed.Dispatch.ImageTaskID != created.Dispatch.DispatchID || resumed.Receipt.Identity != bundle.Receipt.Identity {
		t.Fatalf("original delivery identity lost: changed=%v err=%v", changed, err)
	}
	prior, err := c.Records.GetImageTaskInvocation(t.Context(), "mingming", created.Dispatch.ClassificationInvocationID)
	if err != nil || prior.Status != k12.ImageTaskInvocationFailed || prior.Attempt != 1 || next.Attempt != 2 {
		t.Fatal("rejoining delivery overwrote the old model receipt")
	}
	if _, _, err := inbound.ResumeAfterClassificationRetry(t.Context(), "mingming", bundle.Receipt.ReceiptID, terminal.Version); !errors.Is(err, records.ErrVersionConflict) {
		t.Fatal("stale receipt version was accepted")
	}
}
