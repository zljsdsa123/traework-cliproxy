// Package quota tracks TRAE's entitlement credits per credential.
//
// TRAE meters usage as monthly entitlement packs rather than a rate limit and
// exposes no reset timestamp on the usage API, so this package maintains the
// cooldown locally: an authoritative zero (the billing API, or an upstream quota
// error such as SOLO's 1005) puts a credential to sleep for cooldown, and the
// balance is re-probed on that cadence.
//
// Strategy mirrors workbuddy-cliproxy's internal/quota, with one deliberate
// omission: workbuddy debits its cached balance per request because CodeBuddy
// reports a per-request credit cost in each SSE chunk. TRAE's token_usage event
// carries token counts only (no credit figure), so there is nothing to debit
// from and the balance here moves only when the billing API is probed.
//
// probeCredits 在真正读余额前会先做当日签到（见 checkin.go）：TRAE 每天签到派发
// 一个签到包进权益包列表，先领再读才拿得到当天全部可用积分。
package quota

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
)

const (
	// cooldown is how long a credential stays locally exhausted once its
	// credits run out. The usage API exposes no reset timestamp (monthly packs
	// renew on the account's own cycle, and checkin credits land daily), so we
	// re-probe the balance on this cadence instead of waiting for a
	// provider-declared recovery time.
	cooldown = 30 * time.Minute
	// balanceTTL bounds how long a successful balance reading is trusted
	// before the next upstream call re-probes it.
	balanceTTL = 6 * time.Hour
	// probeTimeout bounds the billing API call so a slow balance probe
	// cannot stall the chat request that triggered it.
	probeTimeout = 10 * time.Second
	// exhaustedStatus is the HTTP status reported to CPA when credits are
	// exhausted. 429 is what drives quota cooldown + credential rotation in
	// the host's MarkResult handling.
	exhaustedStatus = http.StatusTooManyRequests
)

// creditsState is the cached credits balance for one credential.
type creditsState struct {
	remaining   float64
	known       bool
	checkedAt   time.Time
	exhaustedAt time.Time // non-zero while the credential is locally cooled down
}

// exhausted reports whether the credential is still inside its local cooldown.
func (s creditsState) exhausted(now time.Time) bool {
	return !s.exhaustedAt.IsZero() && now.Sub(s.exhaustedAt) < cooldown
}

// stale reports whether the cached balance is too old to trust.
func (s creditsState) stale(now time.Time) bool {
	return !s.known || now.Sub(s.checkedAt) >= balanceTTL
}

var (
	creditsByAuth  sync.Map // auth key(string) -> creditsState
	creditsProbeMu sync.Map // auth key(string) -> *sync.Mutex, collapses concurrent probes
)

// Key identifies the credential a credits reading belongs to. The executor
// request's AuthID is authoritative; the account UID is the fallback for paths
// that do not carry one (notably the login flow, which has no AuthID yet).
//
// Unlike workbuddy — one credential per CodeBuddy account — traework holds one
// credential per TRAE uid, so the key must always discriminate by account.
func Key(authID string, sa *trae.StoredAuth) string {
	if key := strings.TrimSpace(authID); key != "" {
		return key
	}
	if sa != nil {
		if uid := strings.TrimSpace(sa.Account.UID); uid != "" {
			return "uid:" + uid
		}
	}
	return ""
}

func loadCreditsState(key string) (creditsState, bool) {
	if key == "" {
		return creditsState{}, false
	}
	value, ok := creditsByAuth.Load(key)
	if !ok {
		return creditsState{}, false
	}
	state, ok := value.(creditsState)
	if !ok {
		creditsByAuth.Delete(key)
		return creditsState{}, false
	}
	return state, true
}

// storeCreditsBalance records a fresh balance reading, entering or leaving the
// local cooldown according to whether any credits remain.
func storeCreditsBalance(key string, remaining float64, now time.Time) {
	if key == "" {
		return
	}
	state := creditsState{remaining: remaining, known: true, checkedAt: now}
	if remaining <= 0 {
		// Preserve the original exhaustion timestamp so repeated probes during a
		// cooldown window do not keep extending it.
		if prev, ok := loadCreditsState(key); ok && !prev.exhaustedAt.IsZero() {
			state.exhaustedAt = prev.exhaustedAt
		} else {
			state.exhaustedAt = now
		}
	}
	creditsByAuth.Store(key, state)
}

// markCreditsExhausted starts a local cooldown after the upstream reported a
// quota failure, even when the balance API has not been consulted yet.
func markCreditsExhausted(key string, now time.Time) {
	if key == "" {
		return
	}
	state, _ := loadCreditsState(key)
	state.remaining = 0
	state.known = true
	state.checkedAt = now
	if state.exhaustedAt.IsZero() {
		state.exhaustedAt = now
	}
	creditsByAuth.Store(key, state)
}

func creditsProbeLock(key string) *sync.Mutex {
	value, _ := creditsProbeMu.LoadOrStore(key, &sync.Mutex{})
	mu, ok := value.(*sync.Mutex)
	if !ok {
		mu = &sync.Mutex{}
		creditsProbeMu.Store(key, mu)
	}
	return mu
}

// ResetForTest clears the process-wide credits and check-in caches. Tests only:
// the caches are keyed by AuthID and outlive any single test, so shared keys
// would leak state between cases.
func ResetForTest() {
	creditsByAuth.Range(func(key, _ any) bool {
		creditsByAuth.Delete(key)
		return true
	})
	checkinByAuth.Range(func(key, _ any) bool {
		checkinByAuth.Delete(key)
		return true
	})
}

// entUsageResponse models the ide_user_ent_usage payload. Each entitlement pack
// reports its quota ceiling and how much of it has been consumed.
type entUsageResponse struct {
	UserEntitlementPackList []struct {
		EntitlementBaseInfo struct {
			Quota struct {
				CreditsLimit float64 `json:"credits_limit"`
			} `json:"quota"`
		} `json:"entitlement_base_info"`
		Usage struct {
			CreditsAmount float64 `json:"credits_amount"`
		} `json:"usage"`
	} `json:"user_entitlement_pack_list"`
}

// totalRemainingCredits sums the usable balance across a user's entitlement
// packs, and reports how many packs carried a quota at all. Packs stack (a
// monthly plan plus checkin/bonus packs), so a credential is only exhausted once
// every pack is.
//
// credits_limit is the pack ceiling and usage.credits_amount is what has been
// spent from it, so the remainder is limit - used. Packs with a non-positive
// limit carry no quota and are skipped.
//
// The count matters: a payload with no qualifying packs means the balance is
// unknown (wrong shape, an error envelope served as 200, a schema change), NOT
// that the account has run dry. Reading zero out of such a response would cool
// down a perfectly funded credential.
func (r entUsageResponse) totalRemainingCredits() (total float64, packs int) {
	for _, pack := range r.UserEntitlementPackList {
		limit := pack.EntitlementBaseInfo.Quota.CreditsLimit
		if limit <= 0 {
			continue
		}
		packs++
		if remaining := limit - pack.Usage.CreditsAmount; remaining > 0 {
			total += remaining
		}
	}
	return total, packs
}

// probeCredits queries the billing API for the credential's remaining credits
// and caches the result. Concurrent callers for the same credential collapse
// onto one upstream call.
func probeCredits(sa *trae.StoredAuth, key string) (creditsState, error) {
	if key == "" {
		return creditsState{}, fmt.Errorf("credits probe: missing auth key")
	}
	if sa == nil {
		return creditsState{}, fmt.Errorf("credits probe: missing credential")
	}
	mu := creditsProbeLock(key)
	mu.Lock()
	defer mu.Unlock()

	// Another caller may have refreshed the balance while we waited on the lock.
	if state, ok := loadCreditsState(key); ok && !state.stale(time.Now()) {
		return state, nil
	}

	// 先确保当天签到积分已领，再读余额：签到包是 ent_usage 的权益包之一，
	// 不先领的话余额会少一块，耗尽后的后台重探也救不回当天已冷却的账号。
	ensureDailyCheckin(sa, key)

	// 按该凭据的生效代理出网：走与 JSONClient 同一份连接池传输（短超时另配）。
	// 生效代理为空 → trae.Transport 返回共享默认传输，语义与改造前一致。
	client := &http.Client{
		Timeout:   probeTimeout,
		Transport: trae.Transport(trae.EffectiveProxy(nil, sa)),
	}
	data, errCall := trae.DoJSON(client, http.MethodPost, trae.UgHost+trae.EpEntUsage, []byte("{}"), func(r *http.Request) {
		trae.UgHeaders(r, sa)
	})
	if errCall != nil {
		return creditsState{}, fmt.Errorf("credits probe: %w", errCall)
	}

	var usage entUsageResponse
	if errUnmarshal := json.Unmarshal(data, &usage); errUnmarshal != nil {
		return creditsState{}, fmt.Errorf("credits probe: parse response: %w", errUnmarshal)
	}

	now := time.Now()
	remaining, packs := usage.totalRemainingCredits()
	if packs == 0 {
		// Not an authoritative zero — see totalRemainingCredits. Leave the cache
		// untouched so the caller falls back to the upstream verdict.
		return creditsState{}, fmt.Errorf("credits probe: no entitlement packs in response")
	}
	storeCreditsBalance(key, remaining, now)
	state, _ := loadCreditsState(key)
	return state, nil
}
