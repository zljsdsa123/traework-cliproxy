package quota

import (
	"net/http"
	"testing"
	"time"

	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
)

func TestCreditsNoteRendering(t *testing.T) {
	now := time.Now()
	if got := creditsNote(creditsState{}, now); got != "" {
		t.Fatalf("an unknown balance must render no note, got %q", got)
	}

	funded := creditsState{known: true, remaining: 1080.7, checkedAt: now}
	if got := creditsNote(funded, now); got != "剩余积分 1080.70" {
		t.Fatalf("creditsNote() = %q, want \"剩余积分 1080.70\"", got)
	}

	cooling := creditsState{known: true, remaining: 0, checkedAt: now, exhaustedAt: now}
	if got := creditsNote(cooling, now); got != "剩余积分 0.00 · 冷却中" {
		t.Fatalf("creditsNote() = %q, want the cooling-down variant", got)
	}

	// Once the cooldown lapses the note drops the suffix again.
	if got := creditsNote(cooling, now.Add(cooldown+time.Minute)); got != "剩余积分 0.00" {
		t.Fatalf("creditsNote() after cooldown = %q, want \"剩余积分 0.00\"", got)
	}
}

func TestRefreshNoteWritesBalance(t *testing.T) {
	const key = "test-refresh-note"
	t.Cleanup(func() { creditsByAuth.Delete(key) })
	stubUsageAPI(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sampleEntUsage))
	})

	sa := testAuth()
	RefreshNote(sa, key)
	if sa.Note != "剩余积分 1080.70" {
		t.Fatalf("Note = %q, want the probed balance", sa.Note)
	}
}

// A stale balance on the card beats an empty field, so a failed probe must leave
// the previous note alone.
func TestRefreshNoteKeepsPreviousNoteOnFailure(t *testing.T) {
	const key = "test-refresh-note-fail"
	t.Cleanup(func() { creditsByAuth.Delete(key) })
	stubUsageAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	sa := testAuth()
	sa.Note = "剩余积分 500.00"
	RefreshNote(sa, key)
	if sa.Note != "剩余积分 500.00" {
		t.Fatalf("Note = %q, want the previous note preserved", sa.Note)
	}
}

func TestRefreshNoteIgnoresUnkeyableCredential(t *testing.T) {
	sa := &trae.StoredAuth{}
	sa.Note = "unchanged"
	RefreshNote(sa, "")
	if sa.Note != "unchanged" {
		t.Fatalf("Note = %q, want unchanged", sa.Note)
	}
	RefreshNote(nil, "some-key") // must not panic
}

// The note is persisted per uid: traework holds one credential per account, so a
// fixed file name would let one account's note overwrite another's.
func TestAuthFileNameIsPerAccount(t *testing.T) {
	one := trae.AuthFileName(&trae.StoredAuth{Account: trae.StoredAccount{UID: "u1"}})
	two := trae.AuthFileName(&trae.StoredAuth{Account: trae.StoredAccount{UID: "u2"}})
	if one != "trae-u1.json" || two != "trae-u2.json" {
		t.Fatalf("file names = %q / %q, want trae-u1.json / trae-u2.json", one, two)
	}
	if got := trae.AuthFileName(&trae.StoredAuth{}); got != "trae.json" {
		t.Fatalf("file name = %q, want trae.json for a uid-less credential", got)
	}
}
