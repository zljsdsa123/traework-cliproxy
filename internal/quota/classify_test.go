package quota

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/zljsdsa123/traework-cliproxy/internal/wire"
)

func TestIsQuotaExhaustedFailure(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		code    string
		message string
		want    bool
	}{
		{name: "429 is quota", status: http.StatusTooManyRequests, want: true},
		{name: "402 is quota", status: http.StatusPaymentRequired, want: true},
		{name: "1005 business code", status: 400, code: "1005", message: "plan exhausted", want: true},
		{name: "english insufficient", status: 400, message: "insufficient credits", want: true},
		{name: "chinese balance", status: 400, message: "账户余额不足", want: true},
		{name: "chinese entitlement", status: 400, message: "plan 权益不足", want: true},
		{name: "unrelated 400", status: 400, message: "invalid request body", want: false},
		{name: "server error", status: 500, message: "internal error", want: false},
		{name: "empty", status: 400, want: false},
		// 401 is a dead TRAE session, not an empty wallet: it must reach the host
		// as 401 so the credential is re-logged-in rather than cooled down.
		{name: "401 is not quota", status: http.StatusUnauthorized, message: "login required", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isQuotaExhaustedFailure(tc.status, tc.code, tc.message); got != tc.want {
				t.Fatalf("isQuotaExhaustedFailure(%d, %q, %q) = %v, want %v",
					tc.status, tc.code, tc.message, got, tc.want)
			}
		})
	}
}

func TestClassifyMapsQuotaTo429(t *testing.T) {
	const key = "test-classify-quota"
	t.Cleanup(func() { creditsByAuth.Delete(key) })

	body := []byte(`{"code":1005,"msg":"plan 权益不足"}`)
	// sa is nil so Classify skips the background re-probe.
	err := Classify(400, body, nil, key)
	if err.Status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 so the host applies quota cooldown", err.Status)
	}
	if err.Code != "credits_exhausted" {
		t.Fatalf("code = %q, want credits_exhausted", err.Code)
	}
	if state, ok := loadCreditsState(key); !ok || !state.exhausted(time.Now()) {
		t.Fatal("a quota failure must start the local cooldown")
	}
}

func TestClassifyPreservesNonQuotaStatus(t *testing.T) {
	const key = "test-classify-401"
	t.Cleanup(func() { creditsByAuth.Delete(key) })

	err := Classify(401, []byte(`{"code":11001,"msg":"token expired"}`), nil, key)
	if err.Status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 preserved for the host re-login path", err.Status)
	}
	if err.Code != "11001" {
		t.Fatalf("code = %q, want the TRAE business code", err.Code)
	}
	if err.Retryable {
		t.Fatal("401 must not be marked retryable")
	}
	if _, ok := loadCreditsState(key); ok {
		t.Fatal("a dead session must not touch the credits cache")
	}
}

func TestClassifyMarksTransientRetryable(t *testing.T) {
	for _, status := range []int{408, 500, 502, 503, 504} {
		err := Classify(status, []byte("upstream boom"), nil, "test-transient")
		if err.Status != status {
			t.Fatalf("status = %d, want %d", err.Status, status)
		}
		if !err.Retryable {
			t.Fatalf("status %d must be retryable", status)
		}
	}
}

// 1005 arrives inside the SSE stream (the upstream answers HTTP 200), which is
// how plan exhaustion actually reaches us in production.
func TestClassifyStreamMapsPlanExhaustedTo429(t *testing.T) {
	const key = "test-classify-stream-1005"
	t.Cleanup(func() { creditsByAuth.Delete(key) })

	err := ClassifyStream(planExhaustedCode, "plan 权益不足", nil, key)
	if err.Status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", err.Status)
	}
	if err.Code != "credits_exhausted" {
		t.Fatalf("code = %q, want credits_exhausted", err.Code)
	}
	if state, ok := loadCreditsState(key); !ok || !state.exhausted(time.Now()) {
		t.Fatal("a 1005 stream error must start the local cooldown")
	}
}

func TestClassifyStreamOtherCodesAre400(t *testing.T) {
	const key = "test-classify-stream-other"
	t.Cleanup(func() { creditsByAuth.Delete(key) })

	err := ClassifyStream(4001, "bad parameter", nil, key)
	if err.Status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", err.Status)
	}
	if err.Code != "solo_stream_error" {
		t.Fatalf("code = %q, want solo_stream_error", err.Code)
	}
	if _, ok := loadCreditsState(key); ok {
		t.Fatal("a non-quota stream error must not touch the credits cache")
	}
}

// NoteExhausted is the async-streaming path's only lever: the host already got
// an OK status, so all it can do is cool the credential for the next request.
func TestNoteExhaustedStartsCooldown(t *testing.T) {
	const key = "test-note-exhausted"
	t.Cleanup(func() { creditsByAuth.Delete(key) })

	NoteExhausted(nil, key)
	if state, ok := loadCreditsState(key); !ok || !state.exhausted(time.Now()) {
		t.Fatal("expected the credential to be cooled down")
	}
}

// This test lives with quota rather than with wire because the chain it guards is
// quota's: an exhausted-credits error has to reach the host still carrying 429.
func TestErrorEnvelopeForCarriesHTTPStatus(t *testing.T) {
	raw := wire.ErrorEnvelopeFor(ExhaustedError(0))

	var decoded wire.Envelope
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if decoded.OK {
		t.Fatal("expected a failure envelope")
	}
	if decoded.Error == nil {
		t.Fatal("expected an error payload")
	}
	// This is the field the host reads in decodeEnvelopeResult; without it the
	// 429 never reaches MarkResult and the credential is never cooled down.
	if decoded.Error.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("http_status = %d, want 429", decoded.Error.HTTPStatus)
	}
	if decoded.Error.Code != "credits_exhausted" {
		t.Fatalf("code = %q, want credits_exhausted", decoded.Error.Code)
	}
}
