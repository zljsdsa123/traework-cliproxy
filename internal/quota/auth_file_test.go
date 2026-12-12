package quota

import (
	"testing"

	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
)

// The credential file is per uid: traework holds one credential per account, so
// a fixed file name would let one account's file overwrite another's.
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
