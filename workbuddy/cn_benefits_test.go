package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestCNScopeAndConsent(t *testing.T) {
	parse := func(body string) error {
		_, err := parseCNGrowthRequest(pluginapi.ManagementRequest{Method: http.MethodPost, Body: []byte(body)})
		return err
	}
	for _, body := range []string{
		`{"action":"accept"}`, `{"action":"accept","auth_index":"x","all":true}`,
		`{"action":"claim","auth_index":"a","task_code":"../../bad"}`,
		`{"action":"claim","all":true,"task_code":"t"}`,
		`{"action":"travel","auto_claim":true,"auth_index":"x"}`,
		`{"action":"draw","auth_index":"a","confirm":true,"count":3}`,
		`{"action":"accept","all":true} {}`, `{"action":"report","all":true}`,
	} {
		if parse(body) == nil {
			t.Errorf("accepted %s", body)
		}
	}
	for _, action := range []string{"draw", "open", "makeup"} {
		prefix := `{"action":"` + action + `",`
		if parse(prefix+`"auth_index":"a"}`) == nil || parse(prefix+`"all":true,"confirm":true}`) == nil ||
			parse(prefix+`"auth_index":"a","confirm":true}`) != nil {
			t.Errorf("unexpected consent gate for %s", action)
		}
	}
}

func TestCNPhysicalEligibility(t *testing.T) {
	files := []pluginapi.HostAuthFileEntry{{AuthIndex: "intl"}, {AuthIndex: "disabled"}, {AuthIndex: "enterprise"},
		{AuthIndex: "membership"}, {AuthIndex: "issuer"}, {AuthIndex: "broken"}, {AuthIndex: "personal", Disabled: true}}
	read := func(index string) (*storedAuth, *hostAuthPhysical, error) {
		sa := checkFixtureAuth()
		switch index {
		case "intl":
			sa.Auth.Domain = "www.workbuddy.ai"
		case "enterprise":
			sa.Account.EnterpriseID = "team"
		case "membership":
			sa.Auth.AccessToken = "e30." + base64.RawURLEncoding.EncodeToString([]byte(`{"enterprise_id":"team"}`)) + ".sig"
		case "issuer":
			sa.Auth.AccessToken = "e30." + base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://www.workbuddy.ai"}`)) + ".sig"
		case "broken":
			return nil, nil, errors.New("unavailable")
		}
		return sa, &hostAuthPhysical{AuthIndex: index, Disabled: index == "disabled"}, nil
	}
	expectAccountRequest(t, 1, 200, growthEnvelope(`{"tasks":[]}`), func(r *http.Request) {
		if r.Method != "GET" || r.URL.Path != cnTasksPath {
			t.Error("unexpected write")
		}
	})
	if rows := runCNGrowth(cnGrowthRequest{AuthIndex: "none"}, files, read); len(rows) != 0 {
		t.Fatal("unknown account must not fall back to all")
	}
	rows := runCNGrowth(cnGrowthRequest{Action: "claim_all", All: true}, files, read)
	if len(rows) != 2 || len(rows[0].Errors) == 0 || rows[1].AuthIndex != "personal" || len(rows[1].Errors) != 0 {
		t.Fatalf("unexpected eligibility results: %+v", rows)
	}
}

func TestCNBenefitsNoSpend(t *testing.T) {
	for _, tc := range []struct{ action, data, reason string }{
		{"travel", `{"state":"traveling"}`, "traveling"},
		{"travel", `{"state":"idle","daily_limit_reached":true}`, "daily_limit"},
		{"travel", `{"state":"other"}`, "unknown"},
		{"draw", `{"chances":0}`, "no_chances"},
		{"makeup", `{"makeup_cards":{"balance":0}}`, "no_cards"},
		{"open", `{"affordable":2,"max_open_count":0}`, "no_quota"},
		{"open", `{"affordable":0,"max_open_count":3}`, "no_quota"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			expectAccountRequest(t, 1, 200, growthEnvelope(tc.data), func(req *http.Request) {
				if req.Method != "GET" {
					t.Fatal("ineligible action spent resources")
				}
			})
			var r cnGrowthResult
			if err := r.runBenefit(checkFixtureAuth(), tc.action); err != nil || r.Skipped != tc.reason || r.Done != "" {
				t.Fatalf("%+v: %v", r, err)
			}
		})
	}
}

func TestCNBenefitsSingleUse(t *testing.T) {
	trip := "idle"
	gap := `{"date":"2028-02-29","score":0}`
	writes := 0
	tokens := map[string]bool{}
	mockCN(t, func(path, body string) string {
		if strings.HasPrefix(path, "POST ") {
			writes++
			if strings.HasSuffix(path, "/redeem") || strings.HasSuffix(path, "/draw") || strings.HasSuffix(path, "/open") {
				var params struct {
					Token string `json:"client_token"`
					Tier  string `json:"tier"`
					Count int    `json:"count"`
				}
				if json.Unmarshal([]byte(body), &params) != nil || params.Token == "" || tokens[params.Token] {
					t.Fatal("missing or reused token")
				}
				tokens[params.Token] = true
				if strings.HasSuffix(path, "/open") && params.Count != 1 || strings.HasSuffix(path, "/redeem") && params.Tier != "7d" {
					t.Fatal("unexpected spend or tier")
				}
			}
		}
		switch path {
		case "GET " + cnTravelPath + "status":
			return growthEnvelope(`{"state":"` + trip + `"}`)
		case "GET " + cnTravelPath + "config":
			return growthEnvelope(`{"locations":[{"id":32}]}`)
		case "POST " + cnTravelPath + "depart":
			if body != `{"location_id":32}` {
				t.Fatal("destination was not from config")
			}
			trip = "arrived"
			return growthEnvelope(`{"location":{"name":"Harbor"}}`)
		case "POST " + cnTravelPath + "claim":
			return growthEnvelope(`{"reward_credit":4}`)
		case "GET " + cnStreakPath:
			return growthEnvelope(`{"streak":{"days":28},"makeup_cards":{"balance":3},"redemption_status":{"tiers":[{"tier":"7d"},{"tier":"14d"},{"tier":"28d"}],"tier_7d_status":"available","tier_14d_status":"claimed","tier_28d_status":"other"}}`)
		case "GET " + growthHeatmapPath:
			return growthEnvelope(`{"cells":[` + gap + `,{"date":"2028-03-01"}]}`)
		case "POST /activity/growth/makeup-cards/use":
			if body != `{"target_date":"2028-02-29"}` {
				t.Fatal("make-up date must follow server calendar")
			}
			return growthEnvelope(`{}`)
		case "POST /activity/growth/redeem":
			return growthEnvelope(`{}`)
		case "GET " + cnBuddyPath + "quota":
			return growthEnvelope(`{"affordable":12,"max_open_count":5}`)
		case "POST " + cnBuddyPath + "open":
			return growthEnvelope(`{"buddies":[{"name":"Milo"}]}`)
		case "GET " + cnLotteryPath + "summary":
			return growthEnvelope(`{"chances":7}`)
		case "POST " + cnLotteryPath + "draw":
			return growthEnvelope(`{"credit":30}`)
		default:
			t.Fatal(path)
			return ""
		}
	})
	for _, tc := range []struct{ action, done string }{{"travel", "departed"}, {"travel", "returned"}, {"redeem", ""}, {"makeup", "makeup"}, {"draw", "draw"}, {"open", "open"}} {
		before := writes
		var r cnGrowthResult
		if err := r.runBenefit(checkFixtureAuth(), tc.action); err != nil || writes != before+1 || r.Done != tc.done || len(r.Errors) > 0 {
			t.Fatalf("%s: %v %+v", tc.action, err, r)
		}
		if tc.action == "open" && r.Detail != "Milo" || tc.done == "returned" && r.Credit != 4 || tc.done == "draw" && r.Credit != 30 {
			t.Fatalf("missing receipt: %+v", r)
		}
	}
	gap = `{"date":"2028-02-29"}`
	var r cnGrowthResult
	if err := r.runBenefit(checkFixtureAuth(), "makeup"); err == nil || writes != 6 {
		t.Fatal("missing score must not be interpreted as a missed day")
	}
}

func TestCNNoFalseReceipts(t *testing.T) {
	for _, payload := range []string{`{}`, `{"data":{}}`, `{"code":null,"data":{}}`, `{"code":400,"msg":"check-refresh"}`, `{"code":0,"data":null}`} {
		t.Run(payload, func(t *testing.T) {
			expectAccountRequest(t, 1, 200, payload, func(*http.Request) {})
			var r cnGrowthResult
			r.claim(checkFixtureAuth(), "one")
			if len(r.Claimed) > 0 || len(r.Errors) != 1 || strings.Contains(r.Errors[0], "check-refresh") {
				t.Fatalf("unsafe receipt: %+v", r)
			}
		})
	}
}
