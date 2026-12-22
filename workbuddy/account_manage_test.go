package main

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func TestManagedAccountStopSurvivesOtherChanges(t *testing.T) {
	for _, raw := range []string{
		`{"auth":{"accessToken":"sample","device":"keep"},"account":{"uid":"u"},"note":9007199254740993}`,
		`{"accessToken":"sample","uid":"u","device":"keep","note":9007199254740993}`,
	} {
		sa, err := parseStored([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		phys := &hostAuthPhysical{JSON: []byte(raw), Disabled: true}
		save := func() {
			t.Helper()
			phys.JSON, err = managedStorage(phys, sa)
			if err != nil {
				t.Fatal(err)
			}
			sa, err = parseStored(phys.JSON)
			if err != nil {
				t.Fatal(err)
			}
		}
		sa.manualDisabled = true
		save()
		if !manuallyStopped(phys) || !sa.manualDisabled || authInRealm(sa, realmCN) {
			t.Fatal("manually stopped credential entered maintenance or traffic")
		}
		if result := checkinLocked(pluginapi.HostAuthFileEntry{}, sa, map[string]any{}); result["reason"] != "disabled" {
			t.Fatal("manual stop must exclude scheduled and bulk check-in")
		}
		sa.Account.Nickname = "new"
		sa.clientProfile = "vsc"
		save()
		if !manuallyStopped(phys) || identityFor(sa) != "VSCode" || sa.Account.Nickname != "new" || sa.Auth.AccessToken != "sample" {
			t.Fatal("profile update lost manual stop or credential")
		}
		phys.Disabled, sa.manualDisabled = false, false
		save()
		if parseDisabledFromAuthJSON(phys.JSON) || sa.manualDisabled || !authInRealm(sa, realmCN) || identityFor(sa) != "VSCode" {
			t.Fatal("enable did not restore the saved profile")
		}
		if strings.Contains(string(phys.JSON), manualDisabledKey) || !strings.Contains(string(phys.JSON), "9007199254740993") || !strings.Contains(string(phys.JSON), `"device":"keep"`) {
			t.Fatal("stale marker or lost provider fields")
		}
	}
}

func TestManageSelectionNeverBroadens(t *testing.T) {
	for _, bad := range []manageRequest{
		{Action: "disable"}, {Action: "enable", Indices: []string{"a", ""}},
		{Action: "test", Indices: []string{"a"}}, {Action: "test", Indices: []string{"a", "b"}, Confirm: true},
		{Action: "nickname", Indices: []string{"a", "a"}}, {Action: "profile", Profile: "other", Indices: []string{"a"}},
	} {
		if bad.valid() {
			t.Errorf("accepted unsafe selection %+v", bad)
		}
	}
}

func TestCNBenefitGrantCountsListedCapacityOnly(t *testing.T) {
	expectAccountRequest(t, 1, 200, growthEnvelope(`{"Response":{"Data":{"Accounts":[
		{"PackageName":"one","CapacitySize":100,"CapacityRemain":80,"AccountAttributes":[{"Key":"grantReason","Value":"官方活动发放"}]},
		{"PackageName":"裂变福利","CapacitySize":50,"AccountAttributes":[{"Key":"grantReason","Value":"成长"}]},
		{"PackageName":"plan","CapacitySize":200,"AccountAttributes":[{"Key":"other","Value":3}]}
	]}}}`), nil)
	cr, err := fetchUserResource(checkFixtureAuth())
	if err != nil || cr.GrantSize != 150 || cr.TotalSize != 350 {
		t.Fatalf("wrong package totals %+v %v", cr, err)
	}
}
