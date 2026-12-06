package engineadapter

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/hexagon-codes/ai-core/llm"
	"github.com/hexagon-codes/hexclaw/scenarios/k12/usecase"
)

func TestProviderRejectionPreservesRateLimitWaitAndSeparatesQuota(t *testing.T) {
	for _, tc := range []struct {
		body    string
		allowed bool
	}{
		{`{"error":{"code":"rate_limit_exceeded"}}`, true},
		{`{"error":{"code":"insufficient_quota"}}`, false},
		{`{"error":{"type":"billing_hard_limit_reached"}}`, false},
	} {
		upstream := &llm.ProviderError{StatusCode: 429, RetryAfter: 3 * time.Second, Body: tc.body}
		err := providerResponseError(upstream)
		var receipt interface {
			ProviderRetryAfter() time.Duration
			ProviderRetryAllowed() bool
		}
		if !errors.As(err, &receipt) || receipt.ProviderRetryAfter() != 3*time.Second || receipt.ProviderRetryAllowed() != tc.allowed || !errors.Is(err, upstream) {
			t.Fatalf("rate limit facts lost: allowed=%v err=%v", tc.allowed, err)
		}
	}
}

func TestRecognizerPreservesDefinitiveProvider400(t *testing.T) {
	upstream := &llm.ProviderError{
		Provider:   "hexclaw-gpt",
		StatusCode: http.StatusBadRequest,
		Status:     "400 Bad Request",
		Body:       "model does not support image inputs",
	}
	adapter := NewRecognizerAdapter(func(context.Context, []byte, string) (string, error) {
		return "", upstream
	})

	_, err := adapter.callVision(context.Background(), []byte("image"), "recognize")
	var response usecase.DefinitiveProviderResponse
	if !errors.As(err, &response) {
		t.Fatalf("recognizer lost definitive provider response: %v", err)
	}
	if response.ProviderResponseStatusCode() != http.StatusBadRequest {
		t.Fatalf("status=%d, want 400", response.ProviderResponseStatusCode())
	}
	if !errors.Is(err, upstream) {
		t.Fatalf("recognizer lost upstream error identity: %v", err)
	}
}
