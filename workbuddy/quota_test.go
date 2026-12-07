package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestQuotaRPC(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/billing/meter/get-user-resource" {
			t.Errorf("unexpected billing request: %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"Response":{"Data":{"Accounts":[{
			"PackageName":"Monthly","CycleCapacityRemain":0,"CycleCapacityUsed":100,
			"CycleCapacitySize":100,"CycleEndTime":"2026-12-31 23:59:59"
		}]}}}}`))
	}))
	defer server.Close()
	defer setBillingBase(server.URL)()

	if !wbRegistration().Capabilities.QuotaProvider {
		t.Fatal("plugin did not advertise quota_provider")
	}
	assertQuotaRPCResult := func(method string, request []byte, result any) {
		t.Helper()
		raw, err := handleMethod(method, request)
		if err != nil {
			t.Fatal(err)
		}
		var reply envelope
		if err := json.Unmarshal(raw, &reply); err != nil || !reply.OK {
			t.Fatalf("%s failed: %s (%v)", method, raw, err)
		}
		if err := json.Unmarshal(reply.Result, result); err != nil {
			t.Fatal(err)
		}
	}

	var identifier identifierResponse
	assertQuotaRPCResult("quota.identifier", nil, &identifier)
	if identifier.Identifier != "workbuddy" {
		t.Fatalf("unexpected identifier: %+v", identifier)
	}
	var description quotaDescription
	assertQuotaRPCResult("quota.describe", nil, &description)
	if len(description.SupportedProviders) != 1 || description.SupportedProviders[0] != "workbuddy" {
		t.Fatalf("unexpected quota description: %+v", description)
	}

	request, err := json.Marshal(quotaFetchRequest{
		AuthIndex:   "test-auth-index",
		Provider:    "workbuddy",
		StorageJSON: []byte(`{"accessToken":"test-token"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	var quota quotaSnapshot
	assertQuotaRPCResult("quota.fetch", request, &quota)
	if len(quota.Summary) != 3 || quota.Summary[0].Value != 0 ||
		quota.Summary[1].Value != 100 || quota.Summary[2].Value != 100 {
		t.Fatalf("unexpected quota summary: %+v", quota.Summary)
	}
	if len(quota.Groups) != 1 || len(quota.Groups[0].Buckets) != 1 {
		t.Fatalf("unexpected quota groups: %+v", quota.Groups)
	}
	bucket := quota.Groups[0].Buckets[0]
	if bucket.RemainingFraction != 0 || bucket.ResetTime != "2026-12-31 23:59:59" {
		t.Fatalf("unexpected package quota: %+v", bucket)
	}
}
