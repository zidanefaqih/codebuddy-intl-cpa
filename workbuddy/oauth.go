// oauth.go implements the AuthProvider login flow: browser-driven OAuth via
// CodeBuddy's login endpoints (CN and Global), login state polling, and token
// refresh. Each login flow gets an isolated cookie jar so multi-account flows
// never cross-contaminate session state.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// newLoginClient builds an isolated client with its own cookie jar so that the
// browser login for one state can never leak into another.
func newLoginClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: sharedHTTPClient().Transport,
		Jar:       jar,
	}
}

// doJSON sends method to fullURL with the given headers, parses the {code,msg,data}
// envelope, and returns the inner data payload. httpStatus is the upstream code.
func doJSON(client *http.Client, method, fullURL string, headers func(*http.Request), body io.Reader) (json.RawMessage, int, error) {
	req, err := http.NewRequest(method, fullURL, body)
	if err != nil {
		return nil, 0, err
	}
	if headers != nil {
		headers(req)
	} else {
		commonHeaders(req)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, resp.StatusCode, fmt.Errorf("http_error: upstream %d", resp.StatusCode)
	}
	if resp.StatusCode >= 300 {
		// Redirects: Go's client follows them for GET, but a 3xx that lands
		// here (e.g. POST 307/308 not re-sent, or a new upstream gateway) would
		// otherwise surface as a misleading JSON "parse failed".
		return nil, resp.StatusCode, fmt.Errorf("http_error: upstream redirect %d (location: %s)", resp.StatusCode, resp.Header.Get("Location"))
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("parse failed: %w", err)
	}
	if env.Code != 0 {
		return nil, resp.StatusCode, fmt.Errorf("code=%d msg=%s", env.Code, truncateRedacted(env.Msg, 120))
	}
	return env.Data, resp.StatusCode, nil
}

func handleStartLogin(raw []byte) ([]byte, error) {
	region := oauthRegionValue()
	st, err := startBrowserLogin(region, nil)
	if err != nil {
		return nil, err
	}
	return okEnvelope(pluginapi.AuthLoginStartResponse{
		Provider:  providerName,
		URL:       st.AuthURL,
		State:     st.State,
		ExpiresAt: time.Now().Add(loginTTL).UTC(),
		Metadata:  map[string]any{"logo": pluginLogoURL, "region": region},
	})
}

func startBrowserLogin(region string, account *accountLoginTarget) (authStateData, error) {
	client := newLoginClient()
	// The realm decides both who issues the state and which login page the user
	// lands on: the CN issuer's authUrl is served by copilot.tencent.com, whose
	// login page redirects to codebuddy.cn (issue #5), while the Intl issuer's
	// stays on www.codebuddy.ai.
	ep := loginEndpointsForRegion(region)
	data, _, err := doJSON(client, http.MethodPost, ep.authState, func(r *http.Request) { loginHeaders(r, ep) }, bytes.NewReader([]byte("{}")))
	if err != nil {
		return authStateData{}, fmt.Errorf("auth state failed (%s issuer): %w", ep.region, err)
	}
	var st authStateData
	if json.Unmarshal(data, &st) != nil || strings.TrimSpace(st.State) == "" || st.AuthURL == "" {
		return authStateData{}, fmt.Errorf("auth state: missing state or authUrl — please restart the login flow")
	}
	if account != nil && !validAccountLoginURL(st, ep) {
		return authStateData{}, fmt.Errorf("auth state: invalid login URL")
	}
	startLoginJanitor()
	lc := &loginCtx{client: client, expires: time.Now().Add(loginTTL), endpoints: ep, account: account}
	// Never replace another flow's identity binding, even on a duplicate issuer state.
	if _, loaded := loginStates.LoadOrStore(st.State, lc); loaded {
		return authStateData{}, fmt.Errorf("auth state: duplicate login state")
	}
	return st, nil
}

func handlePollLogin(raw []byte) ([]byte, error) {
	var req pluginapi.AuthLoginPollRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	state := strings.TrimSpace(req.State)
	if state == "" {
		return nil, fmt.Errorf("poll: empty state")
	}
	v, ok := loginStates.Load(state)
	if !ok || v.(*loginCtx).account != nil {
		return nil, fmt.Errorf("poll: unknown state (restart login) — the login session was lost; please re-initiate login")
	}
	lc := v.(*loginCtx)
	if time.Now().After(lc.expires) {
		loginStates.CompareAndDelete(state, lc)
		return nil, fmt.Errorf("poll: login expired (5 min timeout) — please re-initiate login and complete within 5 minutes")
	}
	sa, err := pollBrowserLogin(lc, state)
	if sa == nil && err == nil {
		return okEnvelope(pluginapi.AuthLoginPollResponse{
			Status:  pluginapi.AuthLoginStatusPending,
			Message: "waiting for login",
		})
	}
	loginStates.CompareAndDelete(state, lc)
	if err != nil {
		return nil, err
	}
	return okEnvelope(pluginapi.AuthLoginPollResponse{
		Status: pluginapi.AuthLoginStatusSuccess,
		Auth:   toAuthData(sa),
	})
}

// pollBrowserLogin returns (nil, nil) while pending. The caller owns the state
// and decides how to consume a completed login; only the host receives AuthData.
func pollBrowserLogin(lc *loginCtx, state string) (*storedAuth, error) {
	// Poll the gateway that issued this state. login/account is realm-scoped and
	// the login state itself is meaningless to the other issuer, so the realm
	// resolved at start time is authoritative here. A state stored by a
	// pre-region build carries no endpoint set — resolve the current region for
	// it rather than the compiled-in CN default.
	ep := lc.endpoints
	if ep.authToken == "" {
		ep = loginEndpointsForRegion(oauthRegionValue())
	}

	// Single-shot poll per RPC: the host drives the polling cadence.
	// auth/token is the authoritative login-status endpoint: the application
	// layer returns a non-zero code ("login ing") while pending, and code 0
	// with the token bundle once complete. login/account sits behind the
	// openresty gateway and is rejected (401) until login finishes, so probe
	// token first and only fetch account once we hold a bearer.
	queryState := url.QueryEscape(state)
	tokRaw, status, errTok := doJSON(lc.client, http.MethodGet, ep.authToken+queryState, func(r *http.Request) { loginHeaders(r, ep) }, nil)
	if errTok != nil {
		// Transport-level failures and 5xx are real errors, not "still waiting":
		// surface them so the user sees a failure instead of polling until TTL.
		if status == 0 || status >= 500 {
			return nil, fmt.Errorf("poll: token endpoint error: %w — upstream may be temporarily unavailable; retry in a few minutes", errTok)
		}
		// 4xx / business-code responses mean the login is still pending.
		return nil, nil
	}
	var tok tokenData
	if err := json.Unmarshal(tokRaw, &tok); err != nil || tok.AccessToken == "" {
		return nil, nil
	}

	var acct accountData
	acctHeaders := func(r *http.Request) {
		loginHeaders(r, ep)
		r.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	}
	acctRaw, _, errAcct := doJSON(lc.client, http.MethodGet, ep.loginAcct+queryState, acctHeaders, nil)
	if errAcct != nil || json.Unmarshal(acctRaw, &acct) != nil {
		// The generic login historically accepts a missing profile. Re-login
		// must never trust a partial decode (for example, a bad enterpriseId).
		if lc.account != nil {
			return nil, fmt.Errorf("poll: account identity unavailable")
		}
		acct = accountData{}
	}

	return &storedAuth{
		Auth: storedTokens{
			AccessToken:  tok.AccessToken,
			RefreshToken: tok.RefreshToken,
			ExpiresAt:    time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix(),
			Domain:       tok.Domain,
		},
		Account: storedAccount(acct),
	}, nil
}

func handleRefreshAuth(raw []byte) ([]byte, error) {
	var req pluginapi.AuthRefreshRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	sa, err := parseStored(req.StorageJSON)
	if err != nil {
		return nil, fmt.Errorf("refresh: %w", err)
	}
	unlock := lockAuthMutation("", req.AuthID)
	defer unlock()

	// Route via host.http.do so request-log captures the refresh call (H2
	// compliance: was doJSON(sharedHTTPClient()) — bypassed host transport
	// policy + logging for the X-Refresh-Token endpoint).
	data, raw2, status, err := refreshCall(sa)
	if err != nil {
		if status >= 400 {
			return nil, fmt.Errorf("refresh rejected (HTTP %d)", status)
		}
		return nil, fmt.Errorf("refresh: %w", err)
	}
	_ = raw2
	var tok tokenData
	if err := json.Unmarshal(data, &tok); err != nil || tok.AccessToken == "" {
		return nil, fmt.Errorf("refresh_failed: no accessToken in response — the refresh token may be expired; re-login required")
	}
	sa.Auth.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		sa.Auth.RefreshToken = tok.RefreshToken
	}
	if tok.Domain != "" {
		sa.Auth.Domain = tok.Domain
	}
	sa.Auth.ExpiresAt = preserveExpiry(
		time.Now().Add(time.Duration(tok.ExpiresIn)*time.Second).Unix(),
		sa.Auth.ExpiresAt,
	)
	// CPA persists the returned AuthData through its auth manager. Keep the
	// existing host metadata and disabled state in that response; returning only
	// provider defaults would silently re-enable lifecycle-disabled accounts and
	// drop panel notes/custom fields.
	existingMetadata, disabled := authRefreshMetadata(req)
	return okEnvelope(pluginapi.AuthRefreshResponse{Auth: toAuthDataForRefresh(sa, existingMetadata, disabled, req.StorageJSON)})
}

// preserveExpiry reuses the previous token's expiresAt when the refresh
// response omits expiresIn (some CodeBuddy deployments return only the token
// pair). Zero would tell the host the credential is permanently expired and
// trigger a refresh storm on every request.
func preserveExpiry(newExpiry, oldExpiry int64) int64 {
	if newExpiry > 0 {
		return newExpiry
	}
	return oldExpiry
}

// toAuthDataForRefresh returns AuthData with FileName left EMPTY so the CPA
// host backfills the original auth.FileName (auth_provider.go:371).
//
// CPA uses FileName (relative to auth dir) as auth ID. If we set it to
// "workbuddy-<uid>.json" while the original file was "workbuddy.json"
// (legacy single-account name), the host treats it as a rename, writes a
// NEW file, and the old one stays → duplicate auth records.
//
// Returning empty FileName = "keep what you had" → no rename, no dup.
func authRefreshMetadata(req pluginapi.AuthRefreshRequest) (map[string]any, bool) {
	existing := authMetadataFromJSON(req.StorageJSON)
	if existing == nil {
		existing = make(map[string]any)
	}
	// Host metadata is the current authoritative view; raw storage fills gaps
	// for older hosts that did not expose metadata separately.
	for key, value := range req.Metadata {
		existing[key] = value
	}
	disabled := parseDisabledFromAuthJSON(req.StorageJSON)
	if value, ok := existing["disabled"]; ok {
		disabled = metadataBool(value)
	}
	return existing, disabled
}

func toAuthDataForRefresh(sa *storedAuth, existing map[string]any, disabled bool, previousStorage ...[]byte) pluginapi.AuthData {
	ad := toAuthDataWithMetadata(sa, existing, disabled)
	if len(previousStorage) > 0 {
		if merged, err := mergeAuthStorageJSON(previousStorage[0], sa); err == nil {
			ad.StorageJSON = merged
		}
	}
	ad.FileName = "" // let host backfill original
	ad.ID = ""       // let host compute from path (prevents ID mismatch dupes)
	return ad
}

// loginHeaders applies the headers the issuing gateway expects. Origin/Referer
// must match the realm that minted the state: commonHeaders() hardcodes the CN
// pair, and an Intl gateway request carrying a codebuddy.cn origin is not the
// browser request that state was issued for.
func loginHeaders(req *http.Request, ep loginEndpoints) {
	commonHeaders(req)
	req.Header.Set("Origin", ep.origin)
	req.Header.Set("Referer", ep.origin+"/")
}

// handleOAuthRegionConfig reads or sets which realm's OAuth issuer the login
// flow uses (management API: POST /oauth/region with {"region":"intl"|"cn"}).
//
// Runtime-only, with the same contract as the checkin / daily-bonus toggles:
// the CPA host exposes no plugin-config write callback, so oauth_region from
// config.yaml takes over again on restart. An empty region reads the current
// value; an unrecognised one is rejected instead of silently defaulting.
func handleOAuthRegionConfig(req pluginapi.ManagementRequest) map[string]any {
	var body struct {
		Region string `json:"region"`
	}
	_ = json.Unmarshal(req.Body, &body)
	if strings.TrimSpace(body.Region) == "" {
		return map[string]any{"oauth_region": oauthRegionValue(), "persistent": false}
	}
	cur, ok := setOAuthRegionRuntime(body.Region)
	if !ok {
		return map[string]any{
			"error":        "unknown region: expected \"intl\" or \"cn\"",
			"oauth_region": cur,
			"persistent":   false,
		}
	}
	return map[string]any{"oauth_region": cur, "persistent": false}
}
