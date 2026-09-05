package quota

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
	"github.com/zljsdsa123/traework-cliproxy/internal/wire"
)

func TestGateBlocksExhaustedCredential(t *testing.T) {
	const key = "test-gate-blocked"
	t.Cleanup(func() { creditsByAuth.Delete(key) })

	markCreditsExhausted(key, time.Now())

	err := Gate(testAuth(), key)
	if err == nil {
		t.Fatal("expected the gate to reject an exhausted credential")
	}
	var upstream *wire.UpstreamError
	if !errors.As(err, &upstream) {
		t.Fatalf("expected a *wire.UpstreamError, got %T", err)
	}
	// 429 is what drives quota cooldown + rotation in the host's MarkResult.
	if upstream.Status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", upstream.Status)
	}
	if upstream.Code != "credits_exhausted" {
		t.Fatalf("code = %q, want credits_exhausted", upstream.Code)
	}
}

func TestGateAllowsFreshPositiveBalance(t *testing.T) {
	const key = "test-gate-allowed"
	t.Cleanup(func() { creditsByAuth.Delete(key) })

	storeCreditsBalance(key, 120, time.Now())

	if err := Gate(testAuth(), key); err != nil {
		t.Fatalf("expected the gate to allow a funded credential, got %v", err)
	}
}

// A cached-but-stale balance triggers a probe; when that probe reports an
// authoritative zero the gate must block.
func TestGateBlocksAfterProbeReadsZero(t *testing.T) {
	const key = "test-gate-probe-zero"
	t.Cleanup(func() { creditsByAuth.Delete(key) })
	stubUsageAPI(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"user_entitlement_pack_list":[
			{"entitlement_base_info":{"quota":{"credits_limit":100}},"usage":{"credits_amount":100}}]}`))
	})

	if err := Gate(testAuth(), key); err == nil {
		t.Fatal("expected the gate to block once the probe reads zero")
	}
}

// A probe failure must never block the request: the balance is unknown, so the
// upstream response stays the authoritative quota signal.
func TestGateAllowsWhenProbeFails(t *testing.T) {
	const key = "test-gate-probe-fails"
	t.Cleanup(func() { creditsByAuth.Delete(key) })
	stubUsageAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	if err := Gate(testAuth(), key); err != nil {
		t.Fatalf("a probe failure must fail open, got %v", err)
	}
}

// Same fail-open rule for a 200 that carries no packs — the case that would
// otherwise strand a funded credential for the whole cooldown.
func TestGateAllowsOnPacklessResponse(t *testing.T) {
	const key = "test-gate-packless"
	t.Cleanup(func() { creditsByAuth.Delete(key) })
	stubUsageAPI(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":401,"msg":"token expired"}`))
	})

	if err := Gate(testAuth(), key); err != nil {
		t.Fatalf("a packless response must fail open, got %v", err)
	}
}

func TestGateWithoutKeyIsNoop(t *testing.T) {
	if err := Gate(&trae.StoredAuth{}, ""); err != nil {
		t.Fatalf("an unkeyable credential must pass through, got %v", err)
	}
}
