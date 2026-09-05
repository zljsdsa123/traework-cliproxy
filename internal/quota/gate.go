package quota

import (
	"time"

	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
)

// Gate is the pre-flight credits check. It short-circuits a request when the
// credential is known to be exhausted, so CPA cools it down and rotates to
// another credential instead of burning a round trip upstream.
//
// A probe failure is never fatal: the request proceeds and the upstream response
// remains the authoritative quota signal.
func Gate(sa *trae.StoredAuth, authID string) error {
	key := Key(authID, sa)
	if key == "" {
		return nil
	}
	now := time.Now()

	state, cached := loadCreditsState(key)
	if cached && state.exhausted(now) {
		return ExhaustedError(state.remaining)
	}
	if cached && !state.stale(now) {
		return nil
	}

	probed, errProbe := probeCredits(sa, key)
	if errProbe != nil {
		// Balance unknown: let the request through and rely on the upstream verdict.
		return nil
	}
	// The balance just moved from unknown/stale to fresh, so publish it.
	persistNote(sa, key)
	if probed.remaining <= 0 {
		return ExhaustedError(probed.remaining)
	}
	return nil
}
