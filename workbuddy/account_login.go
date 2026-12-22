package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// Keep the identity, not a stale copy of the credential or its metadata, while
// the user completes browser login. The login janitor owns this state's TTL.
type accountLoginTarget struct {
	index, id, name string
	uid, enterprise string
	poll            sync.Mutex
}

type accountLoginStore struct {
	find func(string) (pluginapi.HostAuthFileEntry, error)
	read func(string) (*storedAuth, *hostAuthPhysical, error)
	save func(pluginapi.HostAuthFileEntry, *hostAuthPhysical, *storedAuth) error
}

func handleAccountLogin(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	store := accountLoginStore{find: managedAccount, read: hostAuthGetBundle, save: saveManagedAccount}
	return store.handle(req)
}

func accountLoginError(status int, message string) pluginapi.ManagementResponse {
	return mgmtJSONResponse(status, map[string]string{"error": message})
}

// Polling can persist a credential, so both operations require a POST. An
// explicitly empty state is an invalid poll, never a request to start again.
func (store accountLoginStore) handle(req pluginapi.ManagementRequest) (resp pluginapi.ManagementResponse) {
	defer func() { resp.Headers.Set("Cache-Control", "no-store") }()
	if req.Method != http.MethodPost {
		return accountLoginError(http.StatusMethodNotAllowed, "login requires POST")
	}
	var body struct {
		Index string          `json:"auth_index"`
		State json.RawMessage `json:"state"`
	}
	dec := json.NewDecoder(bytes.NewReader(req.Body))
	dec.DisallowUnknownFields()
	if !json.Valid(req.Body) || dec.Decode(&body) != nil || body.Index == "" || strings.TrimSpace(body.Index) != body.Index {
		return accountLoginError(http.StatusBadRequest, "specify one auth_index")
	}
	if body.State == nil {
		return store.start(body.Index)
	}
	var state string
	if json.Unmarshal(body.State, &state) != nil || strings.TrimSpace(state) == "" {
		return accountLoginError(http.StatusBadRequest, "invalid login state")
	}
	return store.poll(body.Index, state)
}

func (store accountLoginStore) start(index string) pluginapi.ManagementResponse {
	f, err := store.find(index)
	if err != nil {
		return accountLoginError(http.StatusNotFound, "account not found")
	}
	sa, phys, err := store.read(index)
	if err != nil || phys.AuthIndex != index || phys.Name != f.Name {
		return accountLoginError(http.StatusConflict, "account unavailable; refresh the account list")
	}
	if strings.TrimSpace(sa.Account.UID) == "" {
		return accountLoginError(http.StatusConflict, "cannot verify account without a UID")
	}
	target := &accountLoginTarget{
		index: index, id: f.ID, name: f.Name,
		uid: sa.Account.UID, enterprise: sa.Account.EnterpriseID,
	}
	st, err := startBrowserLogin(accountLoginRegion(sa), target)
	if err != nil {
		return accountLoginError(http.StatusBadGateway, "could not start browser login")
	}
	return mgmtJSONResponse(http.StatusOK, map[string]string{"url": st.AuthURL, "state": st.State})
}

// The panel opens the returned URL in a browser. Accept only the issuing
// realm's HTTPS login sites, not an arbitrary redirect or a credential URL.
func validAccountLoginURL(st authStateData, ep loginEndpoints) bool {
	u, err := url.Parse(st.AuthURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if ep.region == oauthRegionCN {
		if host != "copilot.tencent.com" && host != "www.codebuddy.cn" && host != "codebuddy.cn" {
			return false
		}
	} else if !isGlobalDomain(host) && !strings.EqualFold("https://"+u.Host, ep.origin) {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || (query.Has("state") && (len(query["state"]) != 1 || query.Get("state") != st.State)) {
		return false
	}
	for key := range query {
		if strings.Contains(strings.ToLower(key), "token") {
			return false
		}
	}
	return true
}

func (store accountLoginStore) poll(index, state string) pluginapi.ManagementResponse {
	value, _ := loginStates.Load(state)
	lc, _ := value.(*loginCtx)
	if lc == nil || lc.account == nil || lc.account.index != index {
		return accountLoginError(http.StatusNotFound, "unknown account login; restart login")
	}
	target := lc.account
	if !target.poll.TryLock() {
		return mgmtJSONResponse(http.StatusOK, map[string]string{"status": "pending"})
	}
	defer target.poll.Unlock()
	if current, _ := loginStates.Load(state); current != lc || !time.Now().Before(lc.expires) {
		loginStates.CompareAndDelete(state, lc)
		return accountLoginError(http.StatusGone, "login expired; restart login")
	}
	login, err := pollBrowserLogin(lc, state)
	if login == nil && err == nil && time.Now().Before(lc.expires) {
		return mgmtJSONResponse(http.StatusOK, map[string]string{"status": "pending"})
	}
	// Terminal results, including failed verification, are single-use.
	if !loginStates.CompareAndDelete(state, lc) || !time.Now().Before(lc.expires) {
		return accountLoginError(http.StatusGone, "login expired; restart login")
	}
	if err != nil {
		return accountLoginError(http.StatusBadGateway, "could not verify browser login")
	}
	if !target.matches(login.Account) || (login.Auth.Domain != "" && accountLoginRegion(login) != lc.endpoints.region) {
		return accountLoginError(http.StatusConflict, "login does not match the selected account")
	}
	if strings.TrimSpace(login.Auth.AccessToken) == "" || strings.TrimSpace(login.Auth.RefreshToken) == "" || login.Auth.ExpiresAt <= time.Now().Unix() {
		return accountLoginError(http.StatusBadGateway, "incomplete login credentials")
	}
	return store.persist(lc, login)
}

func accountLoginRegion(sa *storedAuth) string {
	if isGlobalDomain(sa.Auth.Domain) {
		return oauthRegionIntl
	}
	return oauthRegionCN
}

func (target *accountLoginTarget) matches(account storedAccount) bool {
	return account.UID == target.uid && account.EnterpriseID == target.enterprise
}

func (store accountLoginStore) persist(lc *loginCtx, login *storedAuth) pluginapi.ManagementResponse {
	target := lc.account
	unlock := lockAuthMutation(target.index, target.id)
	defer unlock()
	f, err := store.find(target.index)
	if err != nil || f.ID != target.id || f.Name != target.name {
		return accountLoginError(http.StatusConflict, "account changed; refresh the account list")
	}
	current, phys, err := store.read(target.index)
	if err != nil || phys.AuthIndex != target.index || phys.Name != target.name ||
		!target.matches(current.Account) || accountLoginRegion(current) != lc.endpoints.region {
		return accountLoginError(http.StatusConflict, "account changed; refresh the account list")
	}
	if login.Auth.Domain == "" {
		login.Auth.Domain = current.Auth.Domain
	}
	current.Auth = login.Auth
	if login.Account.Nickname != "" {
		current.Account.Nickname = login.Account.Nickname
	}
	if !time.Now().Before(lc.expires) {
		return accountLoginError(http.StatusGone, "login expired; restart login")
	}
	if err := store.save(f, phys, current); err != nil {
		return accountLoginError(http.StatusInternalServerError, "could not save account login")
	}
	return mgmtJSONResponse(http.StatusOK, map[string]string{"status": "success"})
}
