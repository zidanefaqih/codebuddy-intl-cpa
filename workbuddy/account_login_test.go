package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const (
	accountLoginStart = `{"auth_index":"selected"}`
	accountLoginPoll  = `{"auth_index":"selected","state":"state-intl"}`
)

func loginTestStore(t *testing.T, raw string) accountLoginStore {
	t.Helper()
	return accountLoginStore{
		find: func(index string) (pluginapi.HostAuthFileEntry, error) {
			if index != "selected" {
				t.Fatal("unexpected account lookup")
			}
			return pluginapi.HostAuthFileEntry{AuthIndex: index, ID: "original", Name: authFileName}, nil
		},
		read: func(index string) (*storedAuth, *hostAuthPhysical, error) {
			phys := &hostAuthPhysical{AuthIndex: index, Name: authFileName, JSON: []byte(raw)}
			sa, err := parseStored(phys.JSON)
			return sa, phys, err
		},
		save: func(pluginapi.HostAuthFileEntry, *hostAuthPhysical, *storedAuth) error {
			t.Fatal("unexpected save")
			return nil
		},
	}
}

func loginTestPost(t *testing.T, store accountLoginStore, body string, want int) map[string]string {
	t.Helper()
	resp := store.handle(pluginapi.ManagementRequest{Method: http.MethodPost, Body: []byte(body)})
	if resp.StatusCode != want || resp.Headers.Get("Cache-Control") != "no-store" {
		t.Fatalf("login status = %d, want %d with no-store", resp.StatusCode, want)
	}
	var out map[string]string
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		t.Fatal(err)
	}
	if want != http.StatusOK && (len(out) != 1 || out["error"] == "" || strings.Contains(out["error"], "sensitive")) {
		t.Fatal("expected only a sanitized error")
	}
	return out
}

func TestAccountLoginBoundToOriginalRealmAndFreshRecord(t *testing.T) {
	for _, tc := range []struct{ realm, other, domain string }{
		{oauthRegionCN, oauthRegionIntl, ""},
		{oauthRegionIntl, oauthRegionCN, "workbuddy.ai"},
	} {
		t.Run(tc.realm, func(t *testing.T) {
			intl := newLoginIssuerStub(t, oauthRegionIntl, stubHostIntl)
			cn := newLoginIssuerStub(t, oauthRegionCN, stubHostCN)
			useLoginIssuers(t, intl, cn, tc.other)
			store := loginTestStore(t, fmt.Sprintf(`{"accessToken":"old","domain":%q,"uid":"uid-%s"}`, tc.domain, tc.realm))
			start := loginTestPost(t, store, accountLoginStart, http.StatusOK)
			state := start["state"]
			defer loginStates.Delete(state)
			if len(start) != 2 || state != "state-"+tc.realm || start["url"] == "" || oauthRegionValue() != tc.other {
				t.Fatal("wrong issuer, response shape or global region changed")
			}
			poll := fmt.Sprintf(`{"auth_index":"selected","state":%q}`, state)
			if _, err := handlePollLogin([]byte(poll)); err == nil {
				t.Fatal("generic poll accepted a bound login")
			}
			loginTestPost(t, store, strings.Replace(poll, "selected", "other", 1), http.StatusNotFound)
			// The host changed both metadata and storage shape while login was pending.
			fresh := fmt.Sprintf(`{"disabled":true,"note":"edited","auth":{"accessToken":"current","domain":%q,"custom":17},"account":{"uid":"uid-%s"}}`, tc.domain, tc.realm)
			store.read = loginTestStore(t, fresh).read
			saves := 0
			store.save = func(f pluginapi.HostAuthFileEntry, phys *hostAuthPhysical, sa *storedAuth) error {
				saves++
				if f.ID != "original" || phys.Name != authFileName || string(phys.JSON) != fresh || string(sa.rawJSON) != fresh {
					t.Fatal("not saving the fresh original account")
				}
				if sa.Auth.AccessToken != "at-"+tc.realm || sa.Auth.RefreshToken != "rt-"+tc.realm || sa.Account.Nickname != "nick-"+tc.realm {
					t.Fatal("new login was not applied")
				}
				return nil
			}
			result := loginTestPost(t, store, poll, http.StatusOK)
			if len(result) != 1 || result["status"] != "success" || saves != 1 || oauthRegionValue() != tc.other {
				t.Fatal("expected one save with a status-only response and unchanged global region")
			}
			loginTestPost(t, store, poll, http.StatusNotFound)
			if len(intl.servedPaths())+len(cn.servedPaths()) != 3 {
				t.Fatal("unexpected issuer calls during rejected or repeated polls")
			}
		})
	}
}

func TestAccountLoginRejectsGenericStateAndInvalidInput(t *testing.T) {
	intl := newLoginIssuerStub(t, oauthRegionIntl, stubHostIntl)
	cn := newLoginIssuerStub(t, oauthRegionCN, stubHostCN)
	useLoginIssuers(t, intl, cn, oauthRegionIntl)
	start := startLoginThroughStubs(t)
	defer loginStates.Delete(start.State)
	store := loginTestStore(t, `{"accessToken":"old","domain":"workbuddy.ai","uid":"uid-intl"}`)
	for _, body := range []string{`{}`, `{"auth_index":" "}`, `{"auth_index":"selected","state":null}`, `{"auth_index":"selected","state":""}`, `{"auth_index":"selected","region":"cn"}`} {
		loginTestPost(t, store, body, http.StatusBadRequest)
	}
	if resp := handleAccountLogin(pluginapi.ManagementRequest{Method: http.MethodGet}); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatal("GET must not perform an account login")
	}
	loginTestPost(t, store, accountLoginPoll, http.StatusNotFound)
	// This issuer always returns the same state. A collision must not rebind it.
	loginTestPost(t, store, accountLoginStart, http.StatusBadGateway)
	if _, err := handlePollLogin([]byte(accountLoginPoll)); err != nil {
		t.Fatalf("generic state was consumed by account login: %v", err)
	}
}

func TestAccountLoginRejectsMissingOrChangedIdentity(t *testing.T) {
	intl := newLoginIssuerStub(t, oauthRegionIntl, stubHostIntl)
	cn := newLoginIssuerStub(t, oauthRegionCN, stubHostCN)
	useLoginIssuers(t, intl, cn, oauthRegionCN)
	const original = `{"accessToken":"old","domain":"workbuddy.ai","uid":"uid-intl"}`
	missing := loginTestStore(t, `{"accessToken":"old"}`)
	loginTestPost(t, missing, accountLoginStart, http.StatusConflict)
	if len(intl.servedPaths())+len(cn.servedPaths()) != 0 {
		t.Fatal("missing UID contacted issuer")
	}
	for _, tc := range []struct{ name, before, after string }{
		{"wrong user signed in", `{"accessToken":"old","domain":"workbuddy.ai","uid":"other"}`, original},
		{"personal login for enterprise", `{"accessToken":"old","domain":"workbuddy.ai","uid":"uid-intl","enterpriseId":"org"}`, original},
		{"account deleted", original, ""},
		{"UID changed", original, `{"accessToken":"old","domain":"workbuddy.ai","uid":"another"}`},
		{"enterprise changed", original, `{"accessToken":"old","domain":"workbuddy.ai","uid":"uid-intl","enterpriseId":"org"}`},
		{"realm changed", original, `{"accessToken":"old","domain":"codebuddy.cn","uid":"uid-intl"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := loginTestStore(t, tc.before)
			start := loginTestPost(t, store, accountLoginStart, http.StatusOK)
			defer loginStates.Delete(start["state"])
			store.read = loginTestStore(t, tc.after).read
			loginTestPost(t, store, accountLoginPoll, http.StatusConflict)
			loginTestPost(t, store, accountLoginPoll, http.StatusNotFound)
		})
	}
}

func TestAccountLoginPendingAndExpired(t *testing.T) {
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("state") != "state-intl" {
			t.Error("unexpected issuer request")
		}
		_, _ = fmt.Fprint(w, `{"code":1,"msg":"sensitive"}`)
	}))
	defer issuer.Close()
	lc := &loginCtx{
		client: issuer.Client(), expires: time.Now().Add(loginTTL),
		endpoints: loginEndpoints{region: oauthRegionIntl, authToken: issuer.URL + loginTokenPath},
		account:   &accountLoginTarget{index: "selected", uid: "uid-intl"},
	}
	loginStates.Store("state-intl", lc)
	defer loginStates.Delete("state-intl")
	store := loginTestStore(t, "")
	if got := loginTestPost(t, store, accountLoginPoll, http.StatusOK); got["status"] != "pending" || len(got) != 1 {
		t.Fatal("expected a status-only pending response")
	}
	expired := *lc
	expired.expires = time.Now().Add(-time.Minute)
	loginStates.Store("state-intl", &expired)
	loginTestPost(t, store, accountLoginPoll, http.StatusGone)
	loginTestPost(t, store, accountLoginPoll, http.StatusNotFound)
}

func TestAccountLoginRejectsUnverifiedIssuerData(t *testing.T) {
	for _, tc := range []struct {
		name, profile, domain string
		status                int
	}{
		{"no UID", `{"code":0,"data":{}}`, "codebuddy.ai", http.StatusConflict},
		{"unexpected enterprise", `{"code":0,"data":{"uid":"uid-intl","enterpriseId":"org"}}`, "codebuddy.ai", http.StatusConflict},
		{"partially decoded profile", `{"code":0,"data":{"uid":"uid-intl","enterpriseId":42}}`, "codebuddy.ai", http.StatusBadGateway},
		{"upstream failure", `{"code":1,"msg":"sensitive"}`, "codebuddy.ai", http.StatusBadGateway},
		{"wrong token realm", `{"code":0,"data":{"uid":"uid-intl"}}`, "codebuddy.cn", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/plugin/auth/token" {
					_, _ = fmt.Fprintf(w, `{"code":0,"data":{"accessToken":"sensitive","refreshToken":"sensitive","expiresIn":3600,"domain":%q}}`, tc.domain)
					return
				}
				_, _ = fmt.Fprint(w, tc.profile)
			}))
			defer issuer.Close()
			loginStates.Store("state-intl", &loginCtx{
				client: issuer.Client(), expires: time.Now().Add(loginTTL),
				endpoints: loginEndpoints{region: oauthRegionIntl, authToken: issuer.URL + loginTokenPath, loginAcct: issuer.URL + loginAcctPath},
				account:   &accountLoginTarget{index: "selected", uid: "uid-intl", id: "original", name: authFileName},
			})
			defer loginStates.Delete("state-intl")
			store := loginTestStore(t, `{"accessToken":"old","domain":"workbuddy.ai","uid":"uid-intl"}`)
			loginTestPost(t, store, accountLoginPoll, tc.status)
		})
	}
}
