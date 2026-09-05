package quota

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/zljsdsa123/traework-cliproxy/internal/hostrpc"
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

// TestPersistNotePreservesHostManagedFields guards the regression where the
// credits note write re-marshaled StoredAuth alone and silently dropped the
// host-managed "type"/"disabled" top-level fields. That orphaned the credential
// (its provider type wiped) and the next CPA rescan could rebind the file to
// another provider — the "workbuddy credential shown as a traework card" bug.
func TestPersistNotePreservesHostManagedFields(t *testing.T) {
	const key = "test-persist-preserves-host-fields"
	t.Cleanup(func() { creditsByAuth.Delete(key) })
	storeCreditsBalance(key, 55.5, time.Now()) // fresh balance, cache hit path

	type saveCall struct {
		Name string          `json:"name"`
		JSON json.RawMessage `json:"json"`
	}
	var got saveCall
	hostrpc.SetTransport(func(_ string, request []byte) ([]byte, error) {
		_ = json.Unmarshal(request, &got)
		return nil, nil
	})
	t.Cleanup(func() { hostrpc.SetTransport(nil) })

	// The host hands the plugin the full credential document, including
	// top-level fields StoredAuth does not model (type/disabled/priority/…).
	raw := []byte(`{"account":{"uid":"u1","nickname":"用户"},"auth":{"accessToken":"tok","refreshToken":"rt","domain":"trae.cn","machineId":"m","deviceId":"d"},"type":"traework","disabled":false,"proxy_url":"socks5://127.0.0.1:1080"}`)
	sa, err := trae.ParseStored(raw)
	if err != nil {
		t.Fatalf("ParseStored: %v", err)
	}

	persistNote(sa, key)

	if got.Name != "trae-u1.json" {
		t.Fatalf("AuthSave name = %q, want trae-u1.json", got.Name)
	}
	var doc map[string]any
	if err := json.Unmarshal(got.JSON, &doc); err != nil {
		t.Fatalf("AuthSave body is not valid JSON: %v", err)
	}
	if doc["type"] != "traework" {
		t.Fatalf("AuthSave dropped type: %v", doc["type"])
	}
	if doc["disabled"] != false {
		t.Fatalf("AuthSave dropped disabled: %v", doc["disabled"])
	}
	if doc["proxy_url"] != "socks5://127.0.0.1:1080" {
		t.Fatalf("AuthSave dropped proxy_url: %v", doc["proxy_url"])
	}
	auth, _ := doc["auth"].(map[string]any)
	if auth == nil || auth["accessToken"] != "tok" || auth["refreshToken"] != "rt" {
		t.Fatalf("AuthSave dropped the token fields: %v", doc["auth"])
	}
	if doc["note"] != "剩余积分 55.50" {
		t.Fatalf("note = %v, want \"剩余积分 55.50\"", doc["note"])
	}
}
