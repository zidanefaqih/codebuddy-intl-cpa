// management.go implements the CodeBuddy management API and web panel:
// account dashboard (nickname, credits, plan, check-in streak), manual/auto
// check-in (daily at 09:00 and 21:00 local time), and quota refresh.
package main

import (
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// billingBase hosts the Buddy-gas-station check-in and resource-package APIs.
// It is a var (not const) so tests can override it with an httptest server.
var billingBase = "https://www.codebuddy.cn"

// billingBaseGlobal is the international billing base. It follows the same
// WB_UPSTREAM_GLOBAL override as the chat/auth base: a region where
// codebuddy.ai is DNS-blackholed still needs credits and check-in to work.
var billingBaseGlobal = upstreamBaseGlobal

// If the panel later wants to surface "usage export ready", re-add it and wire
// it into buildDashboardEx's response.

// -----------------------------------------------------------------------------
// Account listing via host auth callbacks
// -----------------------------------------------------------------------------

type creditsSummary struct {
	// TotalRemain is currently usable credits across all active packages.
	TotalRemain int64 `json:"total_remain"`
	// TotalUsed is consumed credits in the current cycle (sum of packages).
	TotalUsed int64 `json:"total_used"`
	// TotalSize is the credit capacity/pool (sum of package sizes). remain+used ≈ size.
	TotalSize int64 `json:"total_size"`
	// GrantSize counts the capacity of listed benefit packages, not lifetime earnings.
	GrantSize int64 `json:"grant_size"`
	// PackCount is number of resource packages included in the aggregate.
	PackCount int `json:"pack_count"`
	// FetchedAt is when this snapshot was taken (RFC3339). Upstream billing lag
	// can make remain/used look "stuck" for minutes after chat; compare this
	// timestamp — not only the numbers — when diagnosing frozen credits.
	FetchedAt string           `json:"fetched_at,omitempty"`
	Packages  []packageSummary `json:"packages"`
}

type packageSummary struct {
	Name       string `json:"name"`
	Remain     int64  `json:"remain"`
	Used       int64  `json:"used"`
	Size       int64  `json:"size"`
	CycleStart string `json:"cycle_start"`
	CycleEnd   string `json:"cycle_end"`
}

type checkinSummary struct {
	Active          bool     `json:"active"`
	TodayCheckedIn  bool     `json:"today_checked_in"`
	StreakDays      int64    `json:"streak_days"`
	DailyCredit     int64    `json:"daily_credit"`
	TodayCredit     int64    `json:"today_credit"`
	TotalCredits    int64    `json:"total_credits"`
	WeekCheckinDays int64    `json:"week_checkin_days"`
	ActivityName    string   `json:"activity_name"`
	Season          int64    `json:"season"`
	CheckinDates    []string `json:"checkin_dates,omitempty"`
}

// with a transient error (HTTP 5xx or transport error). codebuddy.cn
// intermittently returns 500s; without a retry a single hiccup surfaces as a
// panel error even though the very next request would succeed.
var billingRetryDelays = []time.Duration{300 * time.Millisecond, 900 * time.Millisecond}

// CapacityRemain/Used/Size         — lifetime package totals (Used often ≈0
//
//	for monthly-refresh free packs)
//
// CycleCapacityRemain/Used/Size    — the active billing cycle; Used is
//
//	sometimes omitted entirely
type resourcePackage struct {
	PackageName         string `json:"PackageName"`
	CapacityRemain      int64  `json:"CapacityRemain"`
	CapacityUsed        int64  `json:"CapacityUsed"`
	CapacitySize        int64  `json:"CapacitySize"`
	CycleCapacityRemain int64  `json:"CycleCapacityRemain"`
	CycleCapacityUsed   int64  `json:"CycleCapacityUsed"`
	CycleCapacitySize   int64  `json:"CycleCapacitySize"`
	CycleStartTime      string `json:"CycleStartTime"`
	CycleEndTime        string `json:"CycleEndTime"`
	AccountAttributes   []struct {
		Key   string `json:"Key"`
		Value any    `json:"Value"`
	} `json:"AccountAttributes"`
}

// -----------------------------------------------------------------------------
// Auto check-in scheduler (09:00 / 21:00 local)
// -----------------------------------------------------------------------------

// Management API routes + handler
// -----------------------------------------------------------------------------

type managementRoute struct {
	Method      string `json:"method"`
	Path        string `json:"path"`
	Description string `json:"description,omitempty"`
}

type resourceRoute struct {
	Path        string `json:"path"`
	Menu        string `json:"menu,omitempty"`
	Description string `json:"description,omitempty"`
}

type managementRegistrationResponse struct {
	Routes    []managementRoute `json:"routes,omitempty"`
	Resources []resourceRoute   `json:"resources,omitempty"`
}

// managementBasePathCache holds the host-injected BasePath so handleManagement
// doesn't hardcode /v0/management. Falls back to the historical default if the
// host doesn't provide one (older CPA builds).
var (
	managementBasePathCache   = "/v0/management"
	managementBasePathCacheMu sync.RWMutex
)

func loadedManagementBasePath() string {
	managementBasePathCacheMu.RLock()
	defer managementBasePathCacheMu.RUnlock()
	return managementBasePathCache
}

func setManagementBasePath(p string) {
	p = strings.TrimRight(strings.TrimSpace(p), "/")
	if p == "" {
		return
	}
	managementBasePathCacheMu.Lock()
	managementBasePathCache = p
	managementBasePathCacheMu.Unlock()
}

func managementRegistration() managementRegistrationResponse {
	base := "/plugins/" + pluginRouteID
	return managementRegistrationResponse{
		Routes: []managementRoute{
			{Method: http.MethodGet, Path: base + "/accounts", Description: "List CodeBuddy accounts with credits, plan, check-in and current account concurrency."},
			{Method: http.MethodPost, Path: base + "/accounts/manage", Description: "Manage selected WorkBuddy accounts: disable, enable, test, nickname, profile."},
			{Method: http.MethodPost, Path: base + "/accounts/login", Description: "Start or poll browser re-login for one existing WorkBuddy account."},
			{Method: http.MethodGet, Path: base + "/concurrency", Description: "Lightweight snapshot of active plugin account slots (current/2; process-local)."},
			{Method: http.MethodPost, Path: base + "/refresh", Description: "Force refresh quota/cache for all accounts."},
			{Method: http.MethodPost, Path: base + "/checkin", Description: "Manually check in one account (auth_index) or all."},
			{Method: http.MethodPost, Path: base + "/checkin/config", Description: "Toggle auto check-in (enabled: true/false)."},
			{Method: http.MethodGet, Path: base + "/tasks", Description: "Read CN personal growth tasks and benefits for auth_index or all=true."},
			{Method: http.MethodPost, Path: base + "/tasks/run", Description: "Run one CN task or benefit action for auth_index or all=true. Spending requires a single account and confirmation."},
			{Method: http.MethodGet, Path: base + "/credits", Description: "Get real-time credits for one (auth_index query) or all accounts."},
			{Method: http.MethodPost, Path: base + "/import", Description: "Import CodeBuddy credential JSON (nested or flat) into host auth store."},
			{Method: http.MethodPost, Path: base + "/trial", Description: "Claim expert trial pack for one Global account (auth_index). One-time 250 credits / 14 days."},
			{Method: http.MethodPost, Path: base + "/keepalive", Description: "Manually refresh access tokens for all accounts (or one with auth_index)."},
			{Method: http.MethodGet, Path: base + "/keepalive/status", Description: "Last keepalive run summary + config."},
			{Method: http.MethodPost, Path: base + "/dailybonus", Description: "Manually light today's growth day for Global accounts (or one with auth_index) so each earns its 30-credit daily Bonus Pack. Idempotent: days already lit are skipped."},
			{Method: http.MethodGet, Path: base + "/dailybonus/status", Description: "Last daily-reward run summary (per account: day, score, lit dates) + schedule and toggle."},
			{Method: http.MethodPost, Path: base + "/dailybonus/config", Description: "Toggle the scheduled Global daily-reward run (body: {enabled: true/false})."},
			{Method: http.MethodGet, Path: base + "/cachetrace/config", Description: "Cache-tracing switch: enabled, the WB_CACHE_TRACE default, and whether the persisted panel choice overrides it."},
			{Method: http.MethodPost, Path: base + "/cachetrace/config", Description: "Enable/disable content-free request fingerprints at runtime (body: {enabled: true/false}); persisted in workbuddy-state.json and wins over WB_CACHE_TRACE."},
			{Method: http.MethodGet, Path: base + "/usage", Description: "Per-request CodeBuddy usage log (credit/tokens). Query: auth_index, limit (default 100), from, to."},
			{Method: http.MethodGet, Path: base + "/usage/summary", Description: "Per-account usage summary (last/today/all credit + requests)."},
			{Method: http.MethodGet, Path: base + "/models/config", Description: "Model Manager catalog and realm-wide settings (defaults → realm). Query: realm, fetch_account_global, fetch_account_cn; reset=1&realm=... restores one realm and reloads host models."},
			{Method: http.MethodPost, Path: base + "/models/config", Description: "Save realm-wide Model Manager settings (body: {realm, scope:all, auth, state{...}}). Returns host live-reload status; per-account overrides are retired."},
			{Method: http.MethodPost, Path: base + "/models/refresh", Description: "Re-fetch the upstream model catalog for every account in the realm (body: {realm}). Cheap console GETs, no chat credits."},
			{Method: http.MethodPost, Path: base + "/models/test", Description: "Live-test one model against the upstream with the selected account (body: {realm, auth, model}). Returns status, served model, tokens, credit."},
			{Method: http.MethodGet, Path: base + "/update/check", Description: "Plugin update status vs the GitHub release registry (query: refresh=1, seen=<ver>). Silent fail."},
			{Method: http.MethodPost, Path: base + "/oauth/region", Description: "Choose which realm issues the OAuth login URL (body: {region: \"intl\"|\"cn\"}; empty body reads the current value). Intl issues on www.codebuddy.ai (stays on .ai), CN on copilot.tencent.com."},
		},
		Resources: []resourceRoute{
			{Path: "/panel", Menu: pluginMenuName, Description: pluginPanelBrand + " dashboard: credits, check-in, plan, import."},
		},
	}
}

func handleManagement(raw []byte) ([]byte, error) {
	var req pluginapi.ManagementRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	path := strings.TrimRight(req.Path, "/")

	// Browser UI resource routes (unauthenticated).
	resPrefix := "/v0/resource/plugins/" + pluginRouteID
	if req.Method == http.MethodGet && strings.HasPrefix(path, resPrefix) {
		sub := strings.TrimPrefix(path, resPrefix)
		return okEnvelope(mgmtHTMLResponse(servePanel(sub)))
	}

	// Plugin-layer auth + rate limit for mutating endpoints (v0.6.31).
	// Only enforced when management_key is configured; otherwise host middleware
	// is the sole guard (historical default).
	if req.Method == http.MethodPost || mutatingManagementPath(path) || modelsConfigResetRequest(req) {
		ip := managementClientIP(req)
		if !allowManagementRequest(ip) {
			return okEnvelope(mgmtJSONResponse(http.StatusTooManyRequests, map[string]any{
				"error": "rate limit exceeded, try again later",
			}))
		}
		if status, msg := checkManagementAuth(req); status != 0 {
			return okEnvelope(mgmtJSONResponse(status, map[string]any{"error": msg}))
		}
	}

	base := loadedManagementBasePath() + "/plugins/" + pluginRouteID
	switch {
	case req.Method == http.MethodGet && path == base+"/accounts":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, buildDashboardEx(false, false)))
	case req.Method == http.MethodPost && path == base+"/accounts/manage":
		return okEnvelope(handleManageAccounts(req))
	case req.Method == http.MethodPost && path == base+"/accounts/login":
		return okEnvelope(handleAccountLogin(req))
	case req.Method == http.MethodGet && path == base+"/concurrency":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, map[string]any{
			"limit": maxAccountChatInFlight,
			"slots": accountInFlightSnapshot(),
		}))
	case req.Method == http.MethodPost && path == base+"/refresh":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, buildDashboardEx(true, true)))
	case req.Method == http.MethodPost && path == base+"/checkin":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleManualCheckin(req)))
	case req.Method == http.MethodPost && path == base+"/checkin/config":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleCheckinConfig(req)))
	case req.Method == http.MethodGet && path == base+"/tasks":
		if status, msg := checkManagementAuth(req); status != 0 {
			return okEnvelope(mgmtJSONResponse(status, map[string]any{"error": msg}))
		}
		return okEnvelope(handleCNGrowth(req))
	case req.Method == http.MethodPost && path == base+"/tasks/run":
		return okEnvelope(handleCNGrowth(req))
	case req.Method == http.MethodGet && path == base+"/credits":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleCreditsQuery(req)))
	case req.Method == http.MethodPost && path == base+"/import":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleImportAuth(req)))
	case req.Method == http.MethodPost && path == base+"/trial":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleClaimTrial(req)))
	case req.Method == http.MethodPost && path == base+"/keepalive":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleKeepaliveNow(req)))
	case req.Method == http.MethodGet && path == base+"/keepalive/status":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleKeepaliveStatus()))
	case req.Method == http.MethodPost && path == base+"/dailybonus":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleDailyBonusNow(req)))
	case req.Method == http.MethodGet && path == base+"/dailybonus/status":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleDailyBonusStatus()))
	case req.Method == http.MethodPost && path == base+"/dailybonus/config":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleDailyBonusConfig(req)))
	case req.Method == http.MethodGet && path == base+"/cachetrace/config":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleCacheTraceStatus()))
	case req.Method == http.MethodPost && path == base+"/cachetrace/config":
		out := handleCacheTraceConfig(req)
		status := http.StatusOK
		if out["error"] != nil {
			status = http.StatusBadRequest
		}
		return okEnvelope(mgmtJSONResponse(status, out))
	case req.Method == http.MethodGet && path == base+"/usage":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleUsageQuery(req)))
	case req.Method == http.MethodGet && path == base+"/usage/summary":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleUsageSummary(req)))
	case req.Method == http.MethodGet && path == base+"/models/config":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleModelsConfigGet(req)))
	case req.Method == http.MethodPost && path == base+"/models/config":
		// Save errors (unknown realm, prefix collision, …) are client errors:
		// answer 400 with the same {"error": "..."} body the panel already reads.
		out := handleModelsConfigPost(req)
		status := http.StatusOK
		if out["error"] != nil {
			status = http.StatusBadRequest
		}
		return okEnvelope(mgmtJSONResponse(status, out))
	case req.Method == http.MethodPost && path == base+"/models/refresh":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleModelsRefresh(req)))
	case req.Method == http.MethodPost && path == base+"/models/test":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleModelsTest(req)))
	case req.Method == http.MethodGet && path == base+"/update/check":
		return okEnvelope(mgmtJSONResponse(http.StatusOK, handleUpdateCheck(req)))
	case req.Method == http.MethodPost && path == base+"/oauth/region":
		// An unknown region is a client error: answer 400 with the same
		// {"error": "..."} body the panel already reads.
		out := handleOAuthRegionConfig(req)
		status := http.StatusOK
		if out["error"] != nil {
			status = http.StatusBadRequest
		}
		return okEnvelope(mgmtJSONResponse(status, out))
	}
	return okEnvelope(mgmtJSONResponse(http.StatusNotFound, map[string]any{"error": "not found: " + path}))
}

// -----------------------------------------------------------------------------
// Plugin-layer management auth + rate limit (v0.6.31)
// -----------------------------------------------------------------------------
//
// When management_key is configured (config_yaml or WB_MANAGEMENT_KEY env), all
// mutating endpoints under /v0/management/plugins/workbuddy/* require a matching
// Bearer token. Read-only GET endpoints (accounts/credits/panel) pass through so
// the panel can render before the user has pasted a key — the panel itself
// supplies the key on every call via Authorization header.
//
// A per-IP token-bucket rate limiter guards against brute-force when the key
// check fails repeatedly.

const (
	mgmtRateLimitCapacity = 5                // burst
	mgmtRateLimitRefill   = time.Minute / 10 // 1 token per 6s
	mgmtRateLimitTTL      = 10 * time.Minute // idle entry eviction
)

type mgmtRateEntry struct {
	tokens   float64
	lastSeen time.Time
}

var (
	mgmtRateLimit   = map[string]*mgmtRateEntry{}
	mgmtRateLimitMu sync.Mutex
)

func loadedManagementKey() string {
	managementAPIKeyMu.RLock()
	defer managementAPIKeyMu.RUnlock()
	return managementAPIKey
}

// checkManagementAuth returns an HTTP status + error message when the request
// should be rejected. status=0 means allow.
func checkManagementAuth(req pluginapi.ManagementRequest) (int, string) {
	want := loadedManagementKey()
	if want == "" {
		return 0, "" // plugin-layer auth disabled; rely on host middleware
	}
	got := strings.TrimSpace(req.Headers.Get("Authorization"))
	if !strings.HasPrefix(got, "Bearer ") {
		return http.StatusUnauthorized, "missing Bearer token"
	}
	token := strings.TrimSpace(strings.TrimPrefix(got, "Bearer "))
	if subtle.ConstantTimeCompare([]byte(token), []byte(want)) != 1 {
		return http.StatusForbidden, "invalid management key"
	}
	return 0, ""
}

// allowManagementRequest applies a per-IP token bucket. ip may be empty when the
// host doesn't forward X-Forwarded-For / RemoteAddr — in that case use a single
// global bucket.
func allowManagementRequest(ip string) bool {
	if ip == "" {
		ip = "_global"
	}
	mgmtRateLimitMu.Lock()
	defer mgmtRateLimitMu.Unlock()
	now := time.Now()
	e, ok := mgmtRateLimit[ip]
	if !ok {
		e = &mgmtRateEntry{tokens: mgmtRateLimitCapacity, lastSeen: now}
		mgmtRateLimit[ip] = e
	}
	// Refill.
	elapsed := now.Sub(e.lastSeen)
	e.tokens += float64(elapsed) / float64(mgmtRateLimitRefill)
	if e.tokens > mgmtRateLimitCapacity {
		e.tokens = mgmtRateLimitCapacity
	}
	e.lastSeen = now
	if e.tokens < 1 {
		return false
	}
	e.tokens--
	// Lazy eviction of idle entries (don't grow the map forever).
	if len(mgmtRateLimit) > 1024 {
		for k, v := range mgmtRateLimit {
			if now.Sub(v.lastSeen) > mgmtRateLimitTTL {
				delete(mgmtRateLimit, k)
			}
		}
	}
	return true
}

// managementClientIP extracts a best-effort client identifier for rate limiting.
// CPA host doesn't currently forward RemoteAddr, so fall back to X-Forwarded-For
// / X-Real-IP headers if the deployment adds them via a reverse proxy.
func managementClientIP(req pluginapi.ManagementRequest) string {
	if xff := strings.TrimSpace(req.Headers.Get("X-Forwarded-For")); xff != "" {
		if i := strings.Index(xff, ","); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return xff
	}
	if xr := strings.TrimSpace(req.Headers.Get("X-Real-Ip")); xr != "" {
		return xr
	}
	return ""
}

// mutatingManagementPath reports whether the path performs a write (checkin,
// import, trial claim, select, refresh, config toggle). Read endpoints pass.
func mutatingManagementPath(path string) bool {
	base := loadedManagementBasePath() + "/plugins/" + pluginRouteID
	switch path {
	case base + "/refresh",
		base + "/accounts/manage",
		base + "/accounts/login",
		base + "/checkin",
		base + "/checkin/config",
		base + "/tasks/run",
		base + "/import",
		base + "/trial",
		base + "/keepalive",
		base + "/dailybonus",
		base + "/dailybonus/config":
		return true
	}
	return false
}

func mgmtJSONResponse(status int, v any) pluginapi.ManagementResponse {
	body, _ := json.Marshal(v)
	h := http.Header{}
	h.Set("Content-Type", "application/json; charset=utf-8")
	return pluginapi.ManagementResponse{StatusCode: status, Headers: h, Body: body}
}

func mgmtHTMLResponse(body []byte) pluginapi.ManagementResponse {
	h := http.Header{}
	h.Set("Content-Type", "text/html; charset=utf-8")
	return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: h, Body: body}
}
