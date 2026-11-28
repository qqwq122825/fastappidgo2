package server

import (
	"time"

	"concurrentgo/internal/verifier"
)

// VerificationAttempt is bounded by Request.MaxAttempts (currently at most 5).
// It deliberately excludes account passwords, proxy addresses/credentials,
// device tokens, headers, response bodies, and raw error strings.
type VerificationAttempt struct {
	Attempt        int    `json:"attempt"`
	Status         string `json:"status"`
	Kind           string `json:"kind,omitempty"`
	Stage          string `json:"stage,omitempty"`
	HTTPStatus     int    `json:"http_status,omitempty"`
	AppleEC        *int   `json:"apple_ec,omitempty"`
	AttemptMS      int64  `json:"attempt_ms"`
	CheckMS        int64  `json:"check_ms"`
	ProxyAction    string `json:"proxy_action"`
	ProxyRelation  string `json:"proxy_relation"`
	Decision       string `json:"decision"`
	DiagnosticCode string `json:"diagnostic_code,omitempty"`
}

func verificationReacquiresProxy(result verifier.Result) bool {
	if verificationIsAppleEC22421(result) {
		return true
	}
	switch result.Kind {
	case "network", "timeout", "tls", "proxy":
		return true
	}
	return false
}

func verificationInvalidatesHeaders(result verifier.Result) bool {
	return verificationIsAppleEC22421(result)
}

func verificationIsAppleEC22421(result verifier.Result) bool {
	return result.Status == "error" && result.AppleEC != nil && (*result.AppleEC == 22421 || *result.AppleEC == -22421)
}

func finalizeVerificationAttempts(result verifier.Result, attempt, maxAttempts int) verifier.Result {
	if attempt >= maxAttempts && verificationIsAppleEC22421(result) {
		result.Status = "timeout"
		result.Kind = "timeout"
		result.Detail = "设备/请求环境异常，重试耗尽（Apple ec=-22421）"
	}
	return result
}

func verificationAttemptDecision(result verifier.Result, attempt, maxAttempts int, reacquire bool) string {
	if result.Kind == "canceled" || result.Status == "canceled" {
		return "canceled"
	}
	if conclusiveVerification(result.Status) {
		return "conclusive"
	}
	if attempt >= maxAttempts {
		return "exhausted"
	}
	if reacquire {
		return "retry_reacquire_proxy"
	}
	return "retry_same_proxy"
}

func makeVerificationAttempt(attempt int, started time.Time, result verifier.Result, proxyAction, proxyRelation, decision string) VerificationAttempt {
	return VerificationAttempt{
		Attempt: attempt, Status: result.Status, Kind: result.Kind, Stage: result.Stage,
		HTTPStatus: result.HTTP, AppleEC: result.AppleEC,
		DiagnosticCode: result.DiagnosticCode,
		AttemptMS:      time.Since(started).Milliseconds(), CheckMS: result.Latency.Milliseconds(),
		ProxyAction: proxyAction, ProxyRelation: proxyRelation, Decision: decision,
	}
}
