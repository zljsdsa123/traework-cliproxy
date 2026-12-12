package quota

import (
	"encoding/json"
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"

	"github.com/zljsdsa123/traework-cliproxy/internal/trae"
	"github.com/zljsdsa123/traework-cliproxy/internal/wire"
)

// DescribeQuota reports the provider key handled by this plugin. The host uses
// it to associate traework credentials with this quota provider.
func DescribeQuota(_ []byte) ([]byte, error) {
	return wire.OKEnvelope(pluginapi.QuotaDescribeResponse{
		SupportedProviders: []string{trae.ProviderName},
		DisplayName:        "TRAE Work",
		SupportsReset:      false,
	})
}

// FetchQuota handles quota.fetch: it probes the billing API on demand and
// returns the host-normalized quota shape. Unlike the lazy request-path probe,
// this path always bypasses the balance cache so the management panel sees the
// current balance.
func FetchQuota(raw []byte) ([]byte, error) {
	var req pluginapi.QuotaFetchRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("quota fetch: %w", err)
	}
	sa, err := trae.ParseStored(req.StorageJSON)
	if err != nil {
		return nil, fmt.Errorf("quota fetch: %w", err)
	}
	key := Key(req.AuthID, sa)
	state, packs, err := probeCreditsForce(sa, key)
	if err != nil {
		return nil, err
	}
	return wire.OKEnvelope(quotaResponse(state, packs))
}

// ResetQuota answers quota.reset. TRAE exposes no reset API, so the provider
// reports the operation as unsupported instead of pretending to succeed.
func ResetQuota(_ []byte) ([]byte, error) {
	return wire.OKEnvelope(pluginapi.QuotaResetResponse{
		Success: false,
		Message: "TRAE 不支持重置积分",
	})
}

// quotaResponse renders the summed balance in the normalized v8 quota shape.
// The management card only needs the aggregate figures; per-pack windows are
// intentionally omitted.
func quotaResponse(state creditsState, packs []entitlementPack) pluginapi.QuotaFetchResponse {
	totalLimit := 0.0
	for _, pack := range packs {
		totalLimit += pack.limit
	}
	return pluginapi.QuotaFetchResponse{
		Summary: []pluginapi.QuotaMetric{
			{
				Key:    "remaining_credits",
				Label:  "剩余积分",
				Value:  state.remaining,
				Unit:   "积分",
				Format: "number",
			},
			{
				Key:    "total_credits",
				Label:  "总额度",
				Value:  totalLimit,
				Unit:   "积分",
				Format: "number",
			},
		},
	}
}
