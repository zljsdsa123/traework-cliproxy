package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
)

// TestOrdinaryErrorHasNoHTTPStatus pins the contract that a plain error must
// not smuggle a status through the envelope — the host would otherwise cool the
// credential on a generic plugin failure.
func TestOrdinaryErrorHasNoHTTPStatus(t *testing.T) {
	raw := ErrorEnvelopeFor(errors.New("boom"))
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Error == nil || env.Error.HTTPStatus != 0 {
		t.Fatalf("ordinary error must carry no http_status: %+v", env.Error)
	}
	if bytes.Contains(raw, []byte("http_status")) {
		t.Fatalf("http_status must be omitted entirely: %s", raw)
	}
}

// TestUpstreamErrorCarriesHTTPStatus is the compensating contract: an
// UpstreamError's status is the only channel that reaches the host's MarkResult
// classification.
func TestUpstreamErrorCarriesHTTPStatus(t *testing.T) {
	raw := ErrorEnvelopeFor(NewUpstreamError(401, "", "token expired"))
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Error == nil || env.Error.HTTPStatus != 401 {
		t.Fatalf("upstream status lost: %+v", env.Error)
	}
}

func TestOKEnvelopeRoundTrip(t *testing.T) {
	raw, err := OKEnvelope(map[string]string{"hello": "world"})
	if err != nil {
		t.Fatalf("ok envelope: %v", err)
	}
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !env.OK || len(env.Result) == 0 {
		t.Fatalf("expected ok envelope with result: %s", raw)
	}
}
