package quota

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
	"github.com/zljsdsa123/traework-cliproxy/internal/wire"
)

// planExhaustedCode is SOLO's business code for "plan 权益不足" — the
// authoritative exhaustion signal for TRAE, and the one that actually fires in
// practice: the chat API answers HTTP 200 and reports exhaustion inside the SSE
// stream. traework2api classifies it the same way (12h plan cooldown).
const planExhaustedCode = 1005

func ExhaustedError(remaining float64) *wire.UpstreamError {
	return wire.NewUpstreamError(
		exhaustedStatus,
		"credits_exhausted",
		fmt.Sprintf("traework: TRAE credits exhausted (remaining=%.2f); credential cooled down for %s", remaining, cooldown),
	)
}

// Classify maps an upstream chat failure onto a status-carrying error,
// recognising the quota-exhaustion cases so they drive credential cooldown
// rather than looking like generic faults.
func Classify(status int, body []byte, sa *trae.StoredAuth, authID string) *wire.UpstreamError {
	message := truncate(strings.TrimSpace(string(body)), 400)
	code := ""
	if len(body) > 0 {
		var env struct {
			Code    int64  `json:"code"`
			Msg     string `json:"msg"`
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &env) == nil && env.Code != 0 {
			code = strconv.FormatInt(env.Code, 10)
			if msg := strings.TrimSpace(firstNonEmpty(env.Msg, env.Message)); msg != "" {
				message = msg
			}
		}
	}

	if isQuotaExhaustedFailure(status, code, message) {
		return exhaustedFor(message, fmt.Sprintf("upstream %d", status), sa, authID)
	}

	detail := message
	if detail == "" {
		detail = http.StatusText(status)
	}
	errUpstream := wire.NewUpstreamError(status, code, fmt.Sprintf("traework: upstream %d: %s", status, detail))
	// 5xx and 408 are transient upstream faults; the host retries those.
	switch status {
	case http.StatusRequestTimeout,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		errUpstream = errUpstream.WithRetryable(true)
	}
	return errUpstream
}

// ClassifyStream maps a business error carried inside the SOLO SSE stream onto a
// status-carrying error. Code 1005 (plan 权益不足) is the exhaustion signal and
// becomes a 429 so the host cools the credential down and rotates; anything else
// is a 400-class stream fault.
//
// It takes the code and message rather than the executor's error type so quota
// stays free of an import cycle with executor.
func ClassifyStream(code int64, message string, sa *trae.StoredAuth, authID string) *wire.UpstreamError {
	message = truncate(strings.TrimSpace(message), 400)
	if code == planExhaustedCode {
		return exhaustedFor(message, fmt.Sprintf("solo error code=%d", code), sa, authID)
	}
	return wire.NewUpstreamError(
		http.StatusBadRequest,
		"solo_stream_error",
		fmt.Sprintf("traework: solo error code=%d msg=%s", code, message),
	)
}

// NoteExhausted records an exhaustion that cannot be reported through a return
// value — the async streaming path has already handed the host an OK status, so
// all it can do is update the cached state and re-probe, leaving the next
// request to be gated.
func NoteExhausted(sa *trae.StoredAuth, authID string) {
	_ = exhaustedFor("", "", sa, authID)
}

// exhaustedFor starts the local cooldown, kicks off a background re-probe so the
// cached balance reflects reality once the account is topped up (or the monthly
// pack renews), and renders the 429 the host acts on.
func exhaustedFor(detail, fallbackDetail string, sa *trae.StoredAuth, authID string) *wire.UpstreamError {
	key := Key(authID, sa)
	markCreditsExhausted(key, time.Now())
	if key != "" && sa != nil {
		// Pass a value copy: the request path still holds sa.
		go func(snapshot trae.StoredAuth, probeKey string) {
			if _, err := probeCredits(&snapshot, probeKey); err != nil {
				return
			}
			persistNote(&snapshot, probeKey)
		}(*sa, key)
	}
	if detail == "" {
		detail = fallbackDetail
	}
	return wire.NewUpstreamError(
		exhaustedStatus,
		"credits_exhausted",
		fmt.Sprintf("traework: TRAE credits exhausted (%s); credential cooled down for %s", detail, cooldown),
	)
}

// quotaFailureKeywords are the TRAE phrasings that indicate the account has run
// out of credits rather than hit a transient rate limit.
var quotaFailureKeywords = []string{
	"insufficient",
	"quota",
	"credits",
	"额度",
	"余额",
	"积分",
	"权益",
	"用完",
	"耗尽",
	"不足",
	"超出限制",
}

func isQuotaExhaustedFailure(status int, code, message string) bool {
	// 401 is a dead session for TRAE — it must reach the host as 401 so the
	// credential is re-logged-in, never swallowed as a credits cooldown.
	if status == http.StatusUnauthorized {
		return false
	}
	// 402 Payment Required and 429 Too Many Requests are unambiguous.
	if status == http.StatusPaymentRequired || status == http.StatusTooManyRequests {
		return true
	}
	if code == strconv.Itoa(planExhaustedCode) {
		return true
	}
	lower := strings.ToLower(message)
	for _, keyword := range quotaFailureKeywords {
		if strings.Contains(lower, keyword) {
			return true
		}
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
