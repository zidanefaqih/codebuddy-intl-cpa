package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Keep the quota wire contract compatible with CLIProxyAPI v8 while building
// the plugin against the existing minimum v7 SDK.
const (
	methodQuotaIdentifier = "quota.identifier"
	methodQuotaDescribe   = "quota.describe"
	methodQuotaFetch      = "quota.fetch"
)

type quotaDescription struct {
	SupportedProviders []string `json:"supported_providers"`
	DisplayName        string   `json:"display_name"`
}

type quotaFetchRequest struct {
	AuthIndex   string `json:"auth_index"`
	Provider    string `json:"provider"`
	StorageJSON []byte `json:"storage_json"`
}

type quotaSnapshot struct {
	Summary []quotaMetric `json:"summary"`
	Groups  []quotaGroup  `json:"groups,omitempty"`
}

type quotaMetric struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Value int64  `json:"value"`
	Unit  string `json:"unit"`
}

type quotaGroup struct {
	DisplayName string        `json:"displayName"`
	Buckets     []quotaBucket `json:"buckets"`
}

type quotaBucket struct {
	Window            string  `json:"window"`
	RemainingFraction float64 `json:"remainingFraction"`
	ResetTime         string  `json:"resetTime,omitempty"`
}

func handleQuotaFetch(raw []byte) ([]byte, error) {
	var req quotaFetchRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return errorEnvelope("invalid_request", "invalid quota request"), nil
	}
	if !strings.EqualFold(strings.TrimSpace(req.Provider), providerName) {
		return errorEnvelope("unsupported_provider", "quota requires a CodeBuddy account"), nil
	}
	authIndex := strings.TrimSpace(req.AuthIndex)
	if authIndex == "" {
		return errorEnvelope("missing_auth_index", "auth_index is required"), nil
	}

	storage := req.StorageJSON
	if len(storage) == 0 {
		physical, err := hostAuthGetPhysical(authIndex)
		if err != nil {
			return errorEnvelopeFromError(err), nil
		}
		if !isWorkbuddyAuthName(physical.Name) {
			return errorEnvelope("unsupported_provider", "quota requires a CodeBuddy account"), nil
		}
		storage = physical.JSON
	}

	account, err := parseStored(storage)
	if err != nil {
		return errorEnvelopeFromError(err), nil
	}
	credits, err := fetchUserResource(account)
	if err != nil {
		return errorEnvelopeFromError(err), nil
	}
	return okEnvelope(buildQuotaSnapshot(credits))
}

func buildQuotaSnapshot(credits *creditsSummary) quotaSnapshot {
	snapshot := quotaSnapshot{
		Summary: []quotaMetric{
			{Key: "remaining", Label: "Remaining", Value: credits.TotalRemain, Unit: "credits"},
			{Key: "used", Label: "Used", Value: credits.TotalUsed, Unit: "credits"},
			{Key: "capacity", Label: "Total", Value: credits.TotalSize, Unit: "credits"},
		},
	}

	var buckets []quotaBucket
	for _, pack := range credits.Packages {
		if pack.Size <= 0 {
			continue
		}
		name := strings.TrimSpace(pack.Name)
		if name == "" {
			name = "Credit package"
		}
		buckets = append(buckets, quotaBucket{
			Window:            fmt.Sprintf("%s · %d / %d", name, pack.Remain, pack.Size),
			RemainingFraction: min(1, max(0, float64(pack.Remain)/float64(pack.Size))),
			ResetTime:         strings.TrimSpace(pack.CycleEnd),
		})
	}
	if len(buckets) > 0 {
		snapshot.Groups = []quotaGroup{{DisplayName: "Credit packages", Buckets: buckets}}
	}
	return snapshot
}
