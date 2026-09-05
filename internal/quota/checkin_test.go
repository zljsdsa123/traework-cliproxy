package quota

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
)

// ugCalls records how many times each UgHost path was hit, and in what order.
type ugCalls struct {
	mu    sync.Mutex
	count map[string]int
	order []string
}

func (c *ugCalls) n(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count[path]
}

func (c *ugCalls) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.count {
		n += v
	}
	return n
}

// stubUg points trae.UgHost at a test server that routes by path, counting each
// hit in order. Unknown paths answer 404 so a wrong endpoint surfaces loudly.
func stubUg(t *testing.T, routes map[string]http.HandlerFunc) *ugCalls {
	t.Helper()
	c := &ugCalls{count: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.count[r.URL.Path]++
		c.order = append(c.order, r.URL.Path)
		c.mu.Unlock()
		if h, ok := routes[r.URL.Path]; ok {
			h(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	oldHost := trae.UgHost
	trae.UgHost = srv.URL
	t.Cleanup(func() {
		trae.UgHost = oldHost
		srv.Close()
	})
	return c
}

const fundedUsage = `{"user_entitlement_pack_list":[
	{"entitlement_base_info":{"quota":{"credits_limit":1000}},"usage":{"credits_amount":0}}]}`

func checkinTestKey(t *testing.T, key string) string {
	t.Cleanup(func() {
		creditsByAuth.Delete(key)
		checkinByAuth.Delete(key)
	})
	return key
}

// The probe must claim today's check-in BEFORE reading the balance, and the
// resulting read must reflect the (now claimed) pack.
func TestProbeClaimsCheckinBeforeReadingBalance(t *testing.T) {
	key := checkinTestKey(t, "test-checkin-claim-first")
	calls := stubUg(t, map[string]http.HandlerFunc{
		trae.EpCheckinStatus: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"checked_in":false,"credits":10,"enable":true}`)
		},
		trae.EpCheckinClaim: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"message":"ok"}`)
		},
		trae.EpEntUsage: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, fundedUsage)
		},
	})

	state, err := probeCredits(testAuth(), key)
	if err != nil {
		t.Fatalf("probeCredits: %v", err)
	}
	if calls.n(trae.EpCheckinStatus) != 1 || calls.n(trae.EpCheckinClaim) != 1 || calls.n(trae.EpEntUsage) != 1 {
		t.Fatalf("calls = status:%d claim:%d usage:%d, want one of each",
			calls.n(trae.EpCheckinStatus), calls.n(trae.EpCheckinClaim), calls.n(trae.EpEntUsage))
	}
	want := []string{trae.EpCheckinStatus, trae.EpCheckinClaim, trae.EpEntUsage}
	if len(calls.order) != len(want) {
		t.Fatalf("order = %v, want %v", calls.order, want)
	}
	for i := range want {
		if calls.order[i] != want[i] {
			t.Fatalf("order = %v, want %v (claim must precede the balance read)", calls.order, want)
		}
	}
	if state.remaining < 999.9 || state.remaining > 1000.1 {
		t.Fatalf("remaining = %v, want 1000 from the post-claim read", state.remaining)
	}
}

// Already checked in today → status consulted, but no claim is issued; a second
// probe within the day is served from the balance cache without any upstream call.
func TestProbeSkipsClaimWhenAlreadyCheckedIn(t *testing.T) {
	key := checkinTestKey(t, "test-checkin-already")
	calls := stubUg(t, map[string]http.HandlerFunc{
		trae.EpCheckinStatus: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"checked_in":true,"credits":10,"enable":true}`)
		},
		trae.EpCheckinClaim: func(w http.ResponseWriter, _ *http.Request) {
			t.Error("claim must not be issued when already checked in")
		},
		trae.EpEntUsage: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, fundedUsage)
		},
	})

	if _, err := probeCredits(testAuth(), key); err != nil {
		t.Fatalf("probeCredits: %v", err)
	}
	if calls.n(trae.EpCheckinClaim) != 0 {
		t.Fatalf("claim calls = %d, want 0", calls.n(trae.EpCheckinClaim))
	}
	before := calls.total()
	if _, err := probeCredits(testAuth(), key); err != nil {
		t.Fatalf("second probeCredits: %v", err)
	}
	if calls.total() != before {
		t.Fatalf("a cached balance must not hit the network again (total went %d → %d)",
			before, calls.total())
	}
}

// Check-in disabled (enable=false) → no claim, and the balance is still read.
func TestProbeSkipsClaimWhenCheckinDisabled(t *testing.T) {
	key := checkinTestKey(t, "test-checkin-disabled")
	calls := stubUg(t, map[string]http.HandlerFunc{
		trae.EpCheckinStatus: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"checked_in":false,"credits":0,"enable":false}`)
		},
		trae.EpCheckinClaim: func(w http.ResponseWriter, _ *http.Request) {
			t.Error("claim must not be issued for a disabled check-in")
		},
		trae.EpEntUsage: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, fundedUsage)
		},
	})

	state, err := probeCredits(testAuth(), key)
	if err != nil {
		t.Fatalf("probeCredits: %v", err)
	}
	if calls.n(trae.EpCheckinClaim) != 0 {
		t.Fatalf("claim calls = %d, want 0", calls.n(trae.EpCheckinClaim))
	}
	if state.remaining < 999.9 || state.remaining > 1000.1 {
		t.Fatalf("remaining = %v, want 1000", state.remaining)
	}
}

// The once-per-day guard is independent of the balance cache: after today's
// attempt, a forced re-probe re-reads the balance but never consults check-in
// again — and a check-in failure never blocks the balance read.
func TestCheckinGuardIsPerDayNotPerProbe(t *testing.T) {
	key := checkinTestKey(t, "test-checkin-day-guard")
	calls := stubUg(t, map[string]http.HandlerFunc{
		trae.EpCheckinStatus: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"checked_in":false,"credits":10,"enable":true}`)
		},
		trae.EpCheckinClaim: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"message":"ok"}`)
		},
		trae.EpEntUsage: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, fundedUsage)
		},
	})

	if _, err := probeCredits(testAuth(), key); err != nil {
		t.Fatalf("first probeCredits: %v", err)
	}
	// Wipe the balance cache so the next probe must read upstream again.
	creditsByAuth.Delete(key)
	if _, err := probeCredits(testAuth(), key); err != nil {
		t.Fatalf("second probeCredits: %v", err)
	}
	if calls.n(trae.EpCheckinStatus) != 1 || calls.n(trae.EpCheckinClaim) != 1 {
		t.Fatalf("check-in was consulted again within the same day (status:%d claim:%d), want 1/1",
			calls.n(trae.EpCheckinStatus), calls.n(trae.EpCheckinClaim))
	}
	if calls.n(trae.EpEntUsage) != 2 {
		t.Fatalf("balance reads = %d, want 2 (the cache was deliberately invalidated)",
			calls.n(trae.EpEntUsage))
	}
}

func TestCheckinFailureNeverBlocksBalanceRead(t *testing.T) {
	key := checkinTestKey(t, "test-checkin-fails-open")
	calls := stubUg(t, map[string]http.HandlerFunc{
		trae.EpCheckinStatus: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		},
		trae.EpCheckinClaim: func(w http.ResponseWriter, _ *http.Request) {
			t.Error("claim must not be issued when status failed")
		},
		trae.EpEntUsage: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, fundedUsage)
		},
	})

	state, err := probeCredits(testAuth(), key)
	if err != nil {
		t.Fatalf("a check-in failure must fail open, got %v", err)
	}
	if state.remaining < 999.9 || state.remaining > 1000.1 {
		t.Fatalf("remaining = %v, want 1000 (balance must still be read)", state.remaining)
	}
	// The failure advances the day guard: a forced re-probe must not re-hit a
	// failing status endpoint within the same day.
	creditsByAuth.Delete(key)
	if _, err := probeCredits(testAuth(), key); err != nil {
		t.Fatalf("second probeCredits: %v", err)
	}
	if calls.n(trae.EpCheckinStatus) != 1 {
		t.Fatalf("status calls = %d, want 1 (failing status must not be retried same-day)",
			calls.n(trae.EpCheckinStatus))
	}
}

// Concurrent probes collapse onto a single status + claim + balance-read set.
func TestCheckinCollapsesAcrossConcurrentProbes(t *testing.T) {
	key := checkinTestKey(t, "test-checkin-collapse")
	calls := stubUg(t, map[string]http.HandlerFunc{
		trae.EpCheckinStatus: func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(20 * time.Millisecond)
			_, _ = fmt.Fprint(w, `{"checked_in":false,"credits":10,"enable":true}`)
		},
		trae.EpCheckinClaim: func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(20 * time.Millisecond)
			_, _ = fmt.Fprint(w, `{"message":"ok"}`)
		},
		trae.EpEntUsage: func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(20 * time.Millisecond)
			_, _ = fmt.Fprint(w, fundedUsage)
		},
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

	if calls.n(trae.EpCheckinStatus) != 1 || calls.n(trae.EpCheckinClaim) != 1 || calls.n(trae.EpEntUsage) != 1 {
		t.Fatalf("calls = status:%d claim:%d usage:%d, want one of each",
			calls.n(trae.EpCheckinStatus), calls.n(trae.EpCheckinClaim), calls.n(trae.EpEntUsage))
	}
}
