package plugin

import (
	"encoding/json"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
)

// TestModelStatic verifies the fixed model list is served to the host for both
// model.static and model.for_auth.
func TestModelStatic(t *testing.T) {
	raw, err := HandleMethod(pluginabi.MethodModelStatic, nil)
	if err != nil {
		t.Fatalf("HandleMethod: %v", err)
	}
	var env wireEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if !env.OK {
		t.Fatalf("expected ok envelope, got error %+v", env.Error)
	}
	var resp pluginapi.ModelResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatalf("unmarshal model response: %v", err)
	}
	if resp.Provider != trae.ProviderName {
		t.Fatalf("provider = %q, want %q", resp.Provider, trae.ProviderName)
	}

	want := []string{trae.ModelDeepSeekV41Flash1214, trae.ModelGLM53, trae.ModelDoubaoSeedCode}
	if len(resp.Models) != len(want) {
		t.Fatalf("got %d models, want %d: %+v", len(resp.Models), len(want), resp.Models)
	}
	for i, id := range want {
		m := resp.Models[i]
		if m.ID != id || m.Name != id {
			t.Errorf("models[%d] = %q/%q, want id/name %q", i, m.ID, m.Name, id)
		}
		if m.Object != "model" {
			t.Errorf("models[%d] object = %q, want model", i, m.Object)
		}
		if m.ContextLength != 1000000 {
			t.Errorf("models[%d] context_length = %d, want 1000000", i, m.ContextLength)
		}
		if m.OwnedBy != trae.ProviderName {
			t.Errorf("models[%d] owned_by = %q, want %q", i, m.OwnedBy, trae.ProviderName)
		}
	}

	// model.for_auth 返回同一清单
	raw2, _ := HandleMethod(pluginabi.MethodModelForAuth, nil)
	var env2 wireEnvelope
	if err := json.Unmarshal(raw2, &env2); err != nil {
		t.Fatalf("unmarshal for_auth envelope: %v", err)
	}
	if string(env2.Result) != string(env.Result) {
		t.Fatalf("model.for_auth differs from model.static:\n%s\n%s", env2.Result, env.Result)
	}
}

type wireEnvelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}
