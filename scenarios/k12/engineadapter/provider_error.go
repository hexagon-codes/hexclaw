package engineadapter

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/hexagon-codes/ai-core/llm"
)

type definitiveProviderResponseError struct {
	statusCode   int
	cause        error
	retryAfter   time.Duration
	retryAllowed bool
}

func (e *definitiveProviderResponseError) Error() string {
	return e.cause.Error()
}

func (e *definitiveProviderResponseError) Unwrap() error {
	return e.cause
}

func (e *definitiveProviderResponseError) ProviderResponseStatusCode() int {
	return e.statusCode
}

func (e *definitiveProviderResponseError) ProviderRetryAfter() time.Duration { return e.retryAfter }
func (e *definitiveProviderResponseError) ProviderRetryAllowed() bool        { return e.retryAllowed }

// providerResponseError translates the concrete ai-core transport error into
// the usecase port's narrow outcome contract shared by solve, grade, and
// recognition adapters. Transport failures remain untyped because their
// execution outcome may be ambiguous after a request was sent.
func providerResponseError(err error) error {
	if err == nil {
		return nil
	}
	var providerErr *llm.ProviderError
	if errors.As(err, &providerErr) && providerErr != nil && providerErr.StatusCode > 0 {
		return &definitiveProviderResponseError{
			statusCode: providerErr.StatusCode, cause: err, retryAfter: providerErr.RetryAfter,
			retryAllowed: providerErr.StatusCode == 429 && !providerQuotaExhausted(providerErr.Body),
		}
	}
	return err
}

// 只有供应商明确声明额度不可用时才排除短暂限流恢复，不把原始错误交给领域。
func providerQuotaExhausted(body string) bool {
	var failure struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &failure) != nil {
		return false
	}
	for _, code := range []string{failure.Error.Code, failure.Error.Type} {
		switch code {
		case "insufficient_quota", "quota_exceeded", "billing_hard_limit_reached", "insufficient_credits":
			return true
		}
	}
	return false
}
