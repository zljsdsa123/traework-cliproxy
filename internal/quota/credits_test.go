package quota

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
)

// sampleEntUsage is a real ide_user_ent_usage response: a monthly plan pack with
// 19.3 of its 1000 credits spent, stacked with a 100-credit checkin pack.
const sampleEntUsage = `{
  "is_credits_billing": true,
  "user_entitlement_pack_list": [
    {
      "entitlement_base_info": {"quota": {"credits_limit": 1000}},
      "usage": {"credits_amount": 19.3}
    },
    {
      "entitlement_base_info": {"quota": {"credits_limit": 100}},
      "usage": {"credits_amount": 0}
    }
  ]
}`

func TestTotalRemainingCreditsSubtractsUsage(t *testing.T) {
	var usage entUsageResponse
	if err := json.Unmarshal([]byte(sampleEntUsage), &usage); err != nil {
		t.Fatalf("unmarshal sample response: %v", err)
	}
	got, packs := usage.totalRemainingCredits()
	// (1000-19.3) + (100-0)
	const want = 1080.7
	if got < want-0.001 || got > want+0.001 {
		t.Fatalf("totalRemainingCredits() = %v, want %v (limit minus used, summed)", got, want)
	}
	if packs != 2 {
		t.Fatalf("packs = %d, want 2", packs)
	}
}

// A pack carrying no quota ceiling contributes nothing and must not be counted:
// counting it would make an all-zero-limit payload look like an authoritative
// zero balance.
func TestTotalRemainingCreditsSkipsPacksWithoutLimit(t *testing.T) {
	const body = `{"user_entitlement_pack_list":[
		{"entitlement_base_info":{"quota":{"credits_limit":0}},"usage":{"credits_amount":5}},
		{"entitlement_base_info":{"quota":{"credits_limit":50}},"usage":{"credits_amount":10}}]}`
	var usage entUsageResponse
	if err := json.Unmarshal([]byte(body), &usage); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got, packs := usage.totalRemainingCredits()
	if got != 40 {
		t.Fatalf("totalRemainingCredits() = %v, want 40", got)
	}
	if packs != 1 {
		t.Fatalf("packs = %d, want 1 (the zero-limit pack carries no quota)", packs)
	}
}

// A fully spent pack is an authoritative zero: the pack is still counted, so the
// caller can tell it apart from "no data".
func TestTotalRemainingCreditsExhausted(t *testing.T) {
	const body = `{"user_entitlement_pack_list":[
		{"entitlement_base_info":{"quota":{"credits_limit":100}},"usage":{"credits_amount":100}},
		{"entitlement_base_info":{"quota":{"credits_limit":50}},"usage":{"credits_amount":80}}]}`
	var usage entUsageResponse
	if err := json.Unmarshal([]byte(body), &usage); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got, packs := usage.totalRemainingCredits()
	if got != 0 {
		t.Fatalf("totalRemainingCredits() = %v, want 0 (overspend must not go negative)", got)
	}
	if packs != 2 {
		t.Fatalf("packs = %d, want 2", packs)
	}
}

func TestTotalRemainingCreditsEmptyPayload(t *testing.T) {
	var usage entUsageResponse
	if err := json.Unmarshal([]byte(`{}`), &usage); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, packs := usage.totalRemainingCredits(); packs != 0 {
		t.Fatalf("packs = %d, want 0 so the caller treats the balance as unknown", packs)
	}
}

func TestCreditsStateExhaustedWindow(t *testing.T) {
	now := time.Now()
	state := creditsState{exhaustedAt: now}
	if !state.exhausted(now.Add(cooldown - time.Minute)) {
		t.Fatal("expected credential to still be cooled down inside the window")
	}
	if state.exhausted(now.Add(cooldown + time.Minute)) {
		t.Fatal("expected the cooldown window to expire")
	}
	if (creditsState{}).exhausted(now) {
		t.Fatal("zero state must not report exhausted")
	}
}

func TestCreditsStateStale(t *testing.T) {
	now := time.Now()
	fresh := creditsState{known: true, checkedAt: now}
	if fresh.stale(now.Add(time.Minute)) {
		t.Fatal("a recent reading must not be stale")
	}
	if !fresh.stale(now.Add(balanceTTL + time.Second)) {
		t.Fatal("a reading older than balanceTTL must be stale")
	}
	if !(creditsState{}).stale(now) {
		t.Fatal("an unknown balance must always be stale")
	}
}

func TestStoreCreditsBalancePreservesExhaustionStart(t *testing.T) {
	const key = "test-preserve-exhaustion"
	t.Cleanup(func() { creditsByAuth.Delete(key) })

	start := time.Now()
	storeCreditsBalance(key, 0, start)
	first, ok := loadCreditsState(key)
	if !ok || first.exhaustedAt.IsZero() {
		t.Fatal("expected exhaustion to be recorded on a zero balance")
	}

	// A later probe that still reads zero must not extend the cooldown window.
	storeCreditsBalance(key, 0, start.Add(5*time.Minute))
	second, _ := loadCreditsState(key)
	if !second.exhaustedAt.Equal(first.exhaustedAt) {
		t.Fatalf("exhaustedAt moved from %v to %v; cooldown must not be extended by re-probing",
			first.exhaustedAt, second.exhaustedAt)
	}
}

func TestStoreCreditsBalanceClearsExhaustionOnTopUp(t *testing.T) {
	const key = "test-topup"
	t.Cleanup(func() { creditsByAuth.Delete(key) })

	now := time.Now()
	storeCreditsBalance(key, 0, now)
	storeCreditsBalance(key, 250, now.Add(time.Minute))

	state, ok := loadCreditsState(key)
	if !ok {
		t.Fatal("expected cached state")
	}
	if !state.exhaustedAt.IsZero() {
		t.Fatal("a positive balance must clear the exhaustion marker")
	}
	if state.exhausted(now.Add(time.Minute)) {
		t.Fatal("credential must be usable again after a top-up")
	}
}

func TestMarkCreditsExhaustedStartsCooldown(t *testing.T) {
	const key = "test-mark-exhausted"
	t.Cleanup(func() { creditsByAuth.Delete(key) })

	now := time.Now()
	markCreditsExhausted(key, now)
	state, ok := loadCreditsState(key)
	if !ok {
		t.Fatal("expected cached state")
	}
	if !state.exhausted(now) {
		t.Fatal("expected credential to be cooled down")
	}
	if state.remaining != 0 {
		t.Fatalf("remaining = %v, want 0", state.remaining)
	}
}

func TestCreditsKeyPrefersAuthID(t *testing.T) {
	sa := &trae.StoredAuth{Account: trae.StoredAccount{UID: "uid-1"}}
	if got := Key("auth-1", sa); got != "auth-1" {
		t.Fatalf("Key() = %q, want auth-1", got)
	}
	// traework holds one credential per uid, so the uid fallback is what keeps
	// accounts from sharing a cache entry when no AuthID is supplied (login).
	if got := Key("", sa); got != "uid:uid-1" {
		t.Fatalf("Key() = %q, want uid:uid-1", got)
	}
	if got := Key("", &trae.StoredAuth{}); got != "" {
		t.Fatalf("Key() = %q, want empty", got)
	}
	if got := Key("", nil); got != "" {
		t.Fatalf("Key(nil) = %q, want empty", got)
	}
}

// --- probe --------------------------------------------------------------- //

// stubUsageAPI points trae.UgHost at a test server and returns a counter of the
// balance (ide_user_ent_usage) requests it served. A probe now performs the daily
// check-in call first, so counting every request would make the collapse test see
// 2 upstream calls; scoping the counter to the balance read keeps it proving that
// concurrent probes collapse onto a single probe. The handler still answers every
// path the caller's flow issues (check-in status/claim included).
func stubUsageAPI(t *testing.T, handler http.HandlerFunc) *int32 {
	t.Helper()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == trae.EpEntUsage {
			atomic.AddInt32(&calls, 1)
		}
		handler(w, r)
	}))
	oldHost := trae.UgHost
	trae.UgHost = srv.URL
	t.Cleanup(func() {
		trae.UgHost = oldHost
		srv.Close()
	})
	return &calls
}

func testAuth() *trae.StoredAuth {
	return &trae.StoredAuth{
		Auth:    trae.StoredTokens{AccessToken: "tok", DeviceID: "dev"},
		Account: trae.StoredAccount{UID: "u1"},
	}
}

func TestProbeCreditsParsesBalance(t *testing.T) {
	const key = "test-probe-ok"
	t.Cleanup(func() { creditsByAuth.Delete(key) })
	stubUsageAPI(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sampleEntUsage))
	})

	state, err := probeCredits(testAuth(), key)
	if err != nil {
		t.Fatalf("probeCredits: %v", err)
	}
	if !state.known || state.remaining < 1080.6 || state.remaining > 1080.8 {
		t.Fatalf("state = %+v, want a known balance of ~1080.7", state)
	}
}

func TestProbeCreditsSendsUgHeaders(t *testing.T) {
	const key = "test-probe-headers"
	t.Cleanup(func() { creditsByAuth.Delete(key) })
	var gotAuthz, gotRegion, gotDevice string
	stubUsageAPI(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuthz = r.Header.Get("Authorization")
		gotRegion = r.Header.Get("X-User-Region")
		gotDevice = r.Header.Get("X-Device-Id")
		_, _ = w.Write([]byte(sampleEntUsage))
	})

	if _, err := probeCredits(testAuth(), key); err != nil {
		t.Fatalf("probeCredits: %v", err)
	}
	if gotAuthz != "Cloud-IDE-JWT tok" {
		t.Errorf("Authorization = %q, want Cloud-IDE-JWT tok", gotAuthz)
	}
	if gotRegion != "CN" {
		t.Errorf("X-User-Region = %q, want CN", gotRegion)
	}
	if gotDevice != "dev" {
		t.Errorf("X-Device-Id = %q, want dev", gotDevice)
	}
}

// A 200 that carries no entitlement packs is not an authoritative zero: it must
// surface as an error so the balance stays unknown and the credential is not
// wrongly cooled down.
func TestProbeCreditsRejectsPacklessPayload(t *testing.T) {
	const key = "test-probe-packless"
	t.Cleanup(func() { creditsByAuth.Delete(key) })
	stubUsageAPI(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":401,"msg":"token expired"}`))
	})

	if _, err := probeCredits(testAuth(), key); err == nil {
		t.Fatal("expected an error for a response with no entitlement packs")
	}
	if _, ok := loadCreditsState(key); ok {
		t.Fatal("a packless response must not populate the cache")
	}
}

func TestProbeCreditsUpstreamFailure(t *testing.T) {
	const key = "test-probe-500"
	t.Cleanup(func() { creditsByAuth.Delete(key) })
	stubUsageAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	if _, err := probeCredits(testAuth(), key); err == nil {
		t.Fatal("expected an error when the usage API fails")
	}
}

func TestProbeCreditsRequiresKeyAndCredential(t *testing.T) {
	if _, err := probeCredits(testAuth(), ""); err == nil {
		t.Fatal("an empty key must be refused")
	}
	if _, err := probeCredits(nil, "some-key"); err == nil {
		t.Fatal("a nil credential must be refused")
	}
}

// Concurrent callers for the same credential must collapse onto one upstream
// call: the second waiter finds a fresh reading after taking the lock.
func TestProbeCreditsCollapsesConcurrentCalls(t *testing.T) {
	const key = "test-probe-collapse"
	t.Cleanup(func() { creditsByAuth.Delete(key) })
	calls := stubUsageAPI(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(20 * time.Millisecond)
		_, _ = w.Write([]byte(sampleEntUsage))
	})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = probeCredits(testAuth(), key)
		}()
	}
	wg.Wait()

	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("upstream calls = %d, want 1 (concurrent probes must collapse)", got)
	}
}
