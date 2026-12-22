// models.go implements the ModelProvider capability: static and per-auth
// model lists, dynamic model discovery via the upstream models API, alias
// reverse resolution (client-facing alias → upstream model id), and the
// host-config oauth-excluded-models filter.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func wbModels() []pluginapi.ModelInfo {
	return []pluginapi.ModelInfo{
		{ID: "glm-5.2", Name: "GLM-5.2", ContextLength: 1000000, MaxCompletionTokens: 8192, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "glm-5.1", Name: "GLM-5.1", ContextLength: 131072, MaxCompletionTokens: 8192, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "glm-5v-turbo", Name: "GLM-5V Turbo", ContextLength: 131072, MaxCompletionTokens: 8192, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "kimi-k2.7", Name: "Kimi K2.7", ContextLength: 262144, MaxCompletionTokens: 8192, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "kimi-k3", Name: "Kimi K3", ContextLength: 262144, MaxCompletionTokens: 8192, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "minimax-m3", Name: "MiniMax M3", ContextLength: 204800, MaxCompletionTokens: 8192, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "hy3", Name: "Hy3", ContextLength: 262144, MaxCompletionTokens: 8192, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "hy3-preview", Name: "Hy3 Preview", ContextLength: 262144, MaxCompletionTokens: 8192, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "hy3-preview-agent", Name: "Hy3 Preview Agent", ContextLength: 262144, MaxCompletionTokens: 8192, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "deepseek-v4-pro", Name: "DeepSeek V4 Pro", ContextLength: 1000000, MaxCompletionTokens: 8192, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "deepseek-v4-flash", Name: "DeepSeek V4 Flash", ContextLength: 1000000, MaxCompletionTokens: 8192, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		// Hidden models that the CodeBuddy upstream accepts when called directly.
		{ID: "gpt-5.6-luna", Name: "GPT-5.6 Luna", ContextLength: 200000, MaxCompletionTokens: 16384, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "claude-opus-5", Name: "Claude Opus 5", ContextLength: 200000, MaxCompletionTokens: 16384, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "gpt-5.6-sol", Name: "GPT-5.6 Sol", ContextLength: 200000, MaxCompletionTokens: 16384, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "glm-5.3", Name: "GLM-5.3", ContextLength: 200000, MaxCompletionTokens: 16384, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "gpt-5.6-terra", Name: "GPT-5.6 Terra", ContextLength: 200000, MaxCompletionTokens: 16384, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash", ContextLength: 200000, MaxCompletionTokens: 16384, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		{ID: "glm-5.3-flash", Name: "GLM-5.3 Flash", ContextLength: 200000, MaxCompletionTokens: 16384, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
		// Live-verified 2026-09-29: 200 on a Global account, served as
		// gpt-6-astra, credit 0.04 for 18 prompt + 5 completion tokens. Not in
		// any other CPA plugin's list, so it is easy to miss.
		{ID: "gpt-6-astra", Name: "GPT-6 Astra", ContextLength: 200000, MaxCompletionTokens: 16384, OwnedBy: providerName, SupportedGenerationMethods: []string{"chat"}},
	}
}

// wbCNModels is the current CLI-visible CN catalog. The IDs are namespaced so
// clients can select the CN realm explicitly while existing bare model IDs
// keep their current routing behavior.
func wbCNModels() []pluginapi.ModelInfo {
	return []pluginapi.ModelInfo{
		{ID: "auto", Name: "Auto", ContextLength: 256000, MaxCompletionTokens: 32768},
		{ID: "hy4-preview", Name: "Hy4 Preview", ContextLength: 960000, MaxCompletionTokens: 64000},
		{ID: "hy3", Name: "Hy3", ContextLength: 192000, MaxCompletionTokens: 64000},
		{ID: "step-5-preview", Name: "Step-5 Preview", ContextLength: 1000000, MaxCompletionTokens: 64000},
		{ID: "space-bunny", Name: "Space-Bunny", ContextLength: 1000000, MaxCompletionTokens: 128000},
		{ID: "deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash", ContextLength: 1000000, MaxCompletionTokens: 128000},
		{ID: "glm-5.3", Name: "GLM-5.3", ContextLength: 1000000, MaxCompletionTokens: 64000},
		{ID: "glm-5.3-flash", Name: "GLM-5.3 Flash", ContextLength: 1000000, MaxCompletionTokens: 131000},
		{ID: "glm-5.2", Name: "GLM-5.2", ContextLength: 1000000, MaxCompletionTokens: 64000},
		{ID: "glm-5.1", Name: "GLM-5.1", ContextLength: 200000, MaxCompletionTokens: 64000},
		{ID: "glm-5v-turbo", Name: "GLM-5V Turbo", ContextLength: 200000, MaxCompletionTokens: 64000},
		{ID: "kimi-k3-1", Name: "Kimi K3", ContextLength: 1000000, MaxCompletionTokens: 32000},
		{ID: "kimi-k2.8-preview", Name: "Kimi K2.8 Preview", ContextLength: 1000000, MaxCompletionTokens: 64000},
		{ID: "kimi-k2.7", Name: "Kimi K2.7 Code", ContextLength: 256000, MaxCompletionTokens: 32000},
		{ID: "kimi-k2.6", Name: "Kimi K2.6", ContextLength: 256000, MaxCompletionTokens: 32000},
		{ID: "minimax-m3", Name: "MiniMax M3", ContextLength: 512000, MaxCompletionTokens: 64000},
		{ID: "deepseek-v4-pro", Name: "DeepSeek V4 Pro", ContextLength: 1000000, MaxCompletionTokens: 128000},
	}
}

func isCNModelID(model string) bool {
	return mmPrefixRealm(model) == realmCN
}

func authUsesGlobalModels(storageJSON []byte) bool {
	if sa, err := parseStored(storageJSON); err == nil {
		if isGlobalDomain(sa.Auth.Domain) || isGlobalToken(sa.Auth.AccessToken) {
			return true
		}
	}
	if token, ok := extractAccessToken(storageJSON); ok {
		return isGlobalToken(token)
	}
	return false
}

func fallbackModelsForAuth(storageJSON []byte) []pluginapi.ModelInfo {
	if authUsesGlobalModels(storageJSON) {
		return wbModels()
	}
	return wbCNModels()
}

func cloneModelInfos(models []pluginapi.ModelInfo) []pluginapi.ModelInfo {
	if len(models) == 0 {
		return nil
	}
	out := make([]pluginapi.ModelInfo, len(models))
	for i, model := range models {
		out[i] = model
		out[i].SupportedGenerationMethods = append([]string(nil), model.SupportedGenerationMethods...)
		out[i].SupportedParameters = append([]string(nil), model.SupportedParameters...)
		out[i].SupportedInputModalities = append([]string(nil), model.SupportedInputModalities...)
		out[i].SupportedOutputModalities = append([]string(nil), model.SupportedOutputModalities...)
		if model.Thinking != nil {
			thinking := *model.Thinking
			thinking.Levels = append([]string(nil), model.Thinking.Levels...)
			out[i].Thinking = &thinking
		}
	}
	return out
}

// dynamicModelsCacheKey scopes discovery by realm and stable auth identity.
// The upstream list is account-scoped, so a process-wide model slice can leak
// Global results into CN requests or expose one account's entitlements to
// another account.
func dynamicModelsCacheKey(authID string, storageJSON []byte) string {
	accessToken, _ := extractAccessToken(storageJSON)
	realm := "cn"
	if sa, err := parseStored(storageJSON); err == nil && isGlobalDomain(sa.Auth.Domain) {
		realm = "global"
	} else if isGlobalToken(accessToken) {
		realm = "global"
	}
	if id := strings.TrimSpace(authID); id != "" {
		return realm + ":auth:" + id
	}
	if accessToken == "" {
		return realm + ":anonymous"
	}
	sum := sha256.Sum256([]byte(accessToken))
	return realm + ":token:" + hex.EncodeToString(sum[:12])
}

func cachedDynamicModels(key string) ([]pluginapi.ModelInfo, bool) {
	dynamicModelsCache.RLock()
	entry, ok := dynamicModelsCache.byKey[key]
	dynamicModelsCache.RUnlock()
	if !ok || len(entry.models) == 0 || time.Since(entry.fetched) >= dynamicModelsCacheTTL {
		return nil, false
	}
	return cloneModelInfos(entry.models), true
}

func storeDynamicModels(key string, models []pluginapi.ModelInfo) {
	if strings.TrimSpace(key) == "" || len(models) == 0 {
		return
	}
	dynamicModelsCache.Lock()
	if dynamicModelsCache.byKey == nil {
		dynamicModelsCache.byKey = make(map[string]dynamicModelsCacheEntry)
	}
	dynamicModelsCache.byKey[key] = dynamicModelsCacheEntry{
		models:  cloneModelInfos(models),
		fetched: time.Now(),
	}
	dynamicModelsCache.Unlock()
}

func fetchDynamicModelsFromStorage(authID string, storageJSON []byte) (models []pluginapi.ModelInfo) {
	key := dynamicModelsCacheKey(authID, storageJSON)
	if models, ok := cachedDynamicModels(key); ok {
		return models
	}
	accessToken := ""
	if len(storageJSON) > 0 {
		if tok, ok := extractAccessToken(storageJSON); ok {
			accessToken = tok
		}
	}
	if accessToken == "" {
		return fallbackModelsForAuth(storageJSON)
	}
	// Collapse concurrent discoveries for the same credential into a single
	// upstream call: the first caller fetches, the rest wait for its result.
	call := &dynamicModelCall{done: make(chan struct{})}
	if actual, loaded := dynamicModelFlights.LoadOrStore(key, call); loaded {
		other := actual.(*dynamicModelCall)
		<-other.done
		if len(other.models) > 0 {
			return cloneModelInfos(other.models)
		}
		// Leader failed and left no result; fall through to retry here.
	} else {
		defer func() {
			call.models = models
			close(call.done)
			dynamicModelFlights.Delete(key)
		}()
	}
	// Indirection seam for tests: swap to count/fake upstream discovery calls.
	dyn, err := dynamicModelsFetchFn(accessToken)
	if err == nil && len(dyn) > 0 {
		storeDynamicModels(key, dyn)
		return cloneModelInfos(dyn)
	}
	return fallbackModelsForAuth(storageJSON)
}

var dynamicModelsFetchFn = callModelsAPI

// fetchDynamicModels calls the CodeBuddy API to get the latest model list.
// Falls back to the hardcoded list on any error.
// extractAccessToken handles both flat (CPA UI) and nested (plugin OAuth) auth file shapes.
func extractAccessToken(raw []byte) (string, bool) {
	// flat shape from CPA-Manager-Plus UI
	var flat struct {
		AccessToken string `json:"accessToken"`
	}
	if err := json.Unmarshal(raw, &flat); err == nil && strings.TrimSpace(flat.AccessToken) != "" {
		return flat.AccessToken, true
	}
	// nested shape from plugin OAuth
	var nested storedAuth
	if err := json.Unmarshal(raw, &nested); err == nil && strings.TrimSpace(nested.Auth.AccessToken) != "" {
		return nested.Auth.AccessToken, true
	}
	return "", false
}

// Read the issuer and enterprise membership from one token payload. These are
// routing hints, not a substitute for authentication by the upstream.
func isGlobalToken(accessToken string) bool {
	global, _ := tokenScope(accessToken)
	return global
}

func tokenScope(accessToken string) (global, enterprise bool) {
	parts := strings.Split(accessToken, ".")
	if len(parts) < 2 {
		return false, false
	}
	payload := parts[1]
	// base64url padding
	if pad := len(payload) % 4; pad != 0 {
		payload += strings.Repeat("=", 4-pad)
	}
	raw, err := base64.URLEncoding.DecodeString(payload)
	if err != nil {
		return false, false
	}
	var claims struct {
		ISS          string          `json:"iss"`
		EnterpriseID json.RawMessage `json:"enterprise_id"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return false, false
	}
	issuer := strings.ToLower(claims.ISS)
	global = strings.Contains(issuer, "workbuddy.ai") || strings.Contains(issuer, "codebuddy.ai")
	switch string(claims.EnterpriseID) {
	case "", "null", `""`, "0":
		return global, false
	}
	return global, true
}

// callModelsAPI GETs /console/enterprises/personal/models from the upstream.
// Uses the shared client (connection pooling) with a per-request 15s budget;
// the shared client's own 120s timeout stays as the outer bound.
func callModelsAPI(accessToken string) ([]pluginapi.ModelInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// Model discovery is per-realm: Global tokens must query workbuddy.ai,
	// not copilot.tencent.com (which 500s for Global tokens). Decode JWT iss.
	isGlobal := isGlobalToken(accessToken)
	modelsURL := endpointModels
	origin := originReferer
	if isGlobal {
		modelsURL = upstreamBaseGlobal + "/console/enterprises/personal/models"
		origin = originRefererGlobal
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Origin", origin)
	req.Header.Set("Referer", origin+"/")
	req.Header.Set("User-Agent", clientUA)
	resp, err := hostHTTPDo(req)
	if err != nil {
		return nil, err
	}
	body := resp.Body
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("models API status %d", resp.StatusCode)
	}
	var apiResp struct {
		Code int `json:"code"`
		Data struct {
			Models []struct {
				ID                 string          `json:"id"`
				Name               string          `json:"name"`
				Description        string          `json:"description"`
				Credits            string          `json:"credits"`
				Configurable       bool            `json:"configurable"`
				Configured         bool            `json:"configured"`
				IsDefault          bool            `json:"isDefault"`
				SupportsImages     bool            `json:"supportsImages"`
				SupportsReasoning  bool            `json:"supportsReasoning"`
				OnlyReasoning      bool            `json:"onlyReasoning"`
				Reasoning          json.RawMessage `json:"reasoning"`
				DisabledMultimodal bool            `json:"disabledMultimodal"`
				Disabled           bool            `json:"disabled"`
				DisabledReason     string          `json:"disabledReason"`
				ContextWindow      json.RawMessage `json:"contextWindow"`
				MaxTokens          json.RawMessage `json:"maxTokens"`
			} `json:"models"`
			Agents []struct {
				Name   string   `json:"name"`
				Models []string `json:"models"`
			} `json:"agents"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &apiResp); err != nil {
		return nil, err
	}
	if apiResp.Code != 0 {
		return nil, fmt.Errorf("models API code %d", apiResp.Code)
	}
	var cliModelIDs []string
	for _, a := range apiResp.Data.Agents {
		if a.Name == "cli" {
			cliModelIDs = a.Models
			break
		}
	}
	if len(cliModelIDs) == 0 {
		return nil, fmt.Errorf("no cli agent models found")
	}
	dynMap := make(map[string]struct {
		ID                 string          `json:"id"`
		Name               string          `json:"name"`
		Description        string          `json:"description"`
		Credits            string          `json:"credits"`
		Configurable       bool            `json:"configurable"`
		Configured         bool            `json:"configured"`
		IsDefault          bool            `json:"isDefault"`
		SupportsImages     bool            `json:"supportsImages"`
		SupportsReasoning  bool            `json:"supportsReasoning"`
		OnlyReasoning      bool            `json:"onlyReasoning"`
		Reasoning          json.RawMessage `json:"reasoning"`
		DisabledMultimodal bool            `json:"disabledMultimodal"`
		Disabled           bool            `json:"disabled"`
		DisabledReason     string          `json:"disabledReason"`
		ContextWindow      json.RawMessage `json:"contextWindow"`
		MaxTokens          json.RawMessage `json:"maxTokens"`
	}, len(apiResp.Data.Models))
	for _, m := range apiResp.Data.Models {
		dynMap[m.ID] = m
	}
	var out []pluginapi.ModelInfo
	for _, id := range cliModelIDs {
		m, ok := dynMap[id]
		if !ok {
			continue
		}
		if m.Disabled {
			continue
		}
		ctxLen := int64(0)
		if len(m.ContextWindow) > 0 {
			var v float64
			if err := json.Unmarshal(m.ContextWindow, &v); err == nil {
				ctxLen = int64(v)
			}
		}
		maxTok := int64(0)
		if len(m.MaxTokens) > 0 {
			var v float64
			if err := json.Unmarshal(m.MaxTokens, &v); err == nil {
				maxTok = int64(v)
			}
		}
		out = append(out, pluginapi.ModelInfo{
			ID:                         m.ID,
			Name:                       m.Name,
			ContextLength:              ctxLen,
			MaxCompletionTokens:        maxTok,
			OwnedBy:                    providerName,
			SupportedGenerationMethods: []string{"chat"},
		})
	}
	return out, nil
}

func cacheModelAliases(host pluginapi.HostConfigSummary) {
	entries := host.OAuthModelAlias[providerName]
	if len(entries) == 0 {
		// Host may key the channel case-insensitively; fall back to a scan.
		for channel, list := range host.OAuthModelAlias {
			if strings.EqualFold(strings.TrimSpace(channel), providerName) {
				entries = list
				break
			}
		}
	}
	byAlias := make(map[string]string, len(entries))
	for _, e := range entries {
		name := strings.TrimSpace(e.Name)
		alias := strings.TrimSpace(e.Alias)
		if name == "" || alias == "" || strings.EqualFold(name, alias) {
			continue
		}
		byAlias[strings.ToLower(alias)] = name
	}
	modelAliasCache.Lock()
	modelAliasCache.byAlias = byAlias
	modelAliasCache.Unlock()
}

// resolveUpstreamModel maps an aliased requested model back to the real
// upstream model ID. realm is the realm of the account that will execute the
// request (accountRegion(sa)); attributes are only a fallback realm hint when
// the executing auth is unknown. Returns the input unchanged
// when nothing matches.
func resolveUpstreamModel(model, realm string, attributes map[string]string) string {
	m := strings.TrimSpace(model)
	if m == "" {
		return model
	}
	if realm == "" {
		realm = mmRealmHintFromAttributes(attributes)
	}
	if upstreamModel, prefixed := stripDynamicPrefix(m, realm); prefixed {
		return upstreamModel
	}
	key := strings.ToLower(m)
	if name, ok := parseModelAliasAttribute(attributes)[key]; ok {
		return name
	}
	modelAliasCache.RLock()
	name, ok := modelAliasCache.byAlias[key]
	modelAliasCache.RUnlock()
	if ok {
		return name
	}
	return m
}

// parseModelAliasAttribute decodes a per-auth alias override from auth
// attributes. Accepts JSON ([{"name":...,"alias":...}] or {alias:name}) or
// comma-separated "alias=name" pairs.
func parseModelAliasAttribute(attributes map[string]string) map[string]string {
	if len(attributes) == 0 {
		return nil
	}
	raw := ""
	for _, k := range []string{"model_alias", "model-alias", "oauth-model-alias"} {
		if v := strings.TrimSpace(attributes[k]); v != "" {
			raw = v
			break
		}
	}
	if raw == "" {
		return nil
	}
	out := make(map[string]string)
	add := func(name, alias string) {
		name, alias = strings.TrimSpace(name), strings.TrimSpace(alias)
		if name != "" && alias != "" && !strings.EqualFold(name, alias) {
			out[strings.ToLower(alias)] = name
		}
	}
	if strings.HasPrefix(raw, "[") {
		var list []struct {
			Name  string `json:"name"`
			Alias string `json:"alias"`
		}
		if json.Unmarshal([]byte(raw), &list) == nil {
			for _, e := range list {
				add(e.Name, e.Alias)
			}
			return out
		}
	}
	if strings.HasPrefix(raw, "{") {
		var m map[string]string
		if json.Unmarshal([]byte(raw), &m) == nil {
			for alias, name := range m {
				add(name, alias)
			}
			return out
		}
	}
	for _, pair := range strings.Split(raw, ",") {
		kv := strings.SplitN(pair, "=", 2)
		if len(kv) == 2 {
			add(kv[1], kv[0])
		}
	}
	return out
}

// filterExcludedModels removes models listed in oauth-excluded-models for
// the workbuddy provider. The host passes this config via HostConfigSummary.
func filterExcludedModels(models []pluginapi.ModelInfo, host pluginapi.HostConfigSummary) []pluginapi.ModelInfo {
	if len(host.ExcludedModels) == 0 {
		return models
	}
	// Try exact provider match, then case-insensitive scan.
	excluded := host.ExcludedModels[providerName]
	if len(excluded) == 0 {
		for channel, list := range host.ExcludedModels {
			if strings.EqualFold(strings.TrimSpace(channel), providerName) {
				excluded = list
				break
			}
		}
	}
	if len(excluded) == 0 {
		return models
	}
	excludeSet := make(map[string]struct{}, len(excluded))
	for _, m := range excluded {
		excludeSet[strings.ToLower(strings.TrimSpace(m))] = struct{}{}
	}
	// Use a fresh slice — models[:0] would alias the input's backing array,
	// which may be the dynamicModelsCache's own slice. Mutating it in place
	// would corrupt the cache for subsequent callers (P0 bug: after one
	// filterExcludedModels call, cache returns the filtered list as the
	// "full" list on the next fetch).
	out := make([]pluginapi.ModelInfo, 0, len(models))
	for _, m := range models {
		if _, skip := excludeSet[strings.ToLower(m.ID)]; skip {
			continue
		}
		out = append(out, m)
	}
	return out
}

// publishUsage reports one upstream attempt into CPAMP request monitoring.
// requestedModel is client-facing (may be alias); upstreamModel is resolved.

func handleModelStatic(raw []byte) ([]byte, error) {
	var req pluginapi.StaticModelRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	cacheModelAliases(req.Host)
	models := mmFilterDisabled(wbModels(), realmGlobal)
	models = append(models, applyDynamicPrefix(mmFilterDisabled(wbCNModels(), realmCN), realmCN)...)
	models = filterExcludedModels(models, req.Host)
	return okEnvelope(pluginapi.ModelResponse{Provider: providerName, Models: models})
}

func handleModelForAuth(raw []byte) ([]byte, error) {
	var req pluginapi.AuthModelRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	// Always return the plugin's canonical provider key. The host skips any
	// response whose Provider doesn't match the auth's provider, so echoing
	// req.AuthProvider back would silently drop the model list whenever the
	// auth file carries a non-canonical provider string.
	cacheModelAliases(req.Host)
	realm := mmRealmForAuth(req.StorageJSON)
	authID := strings.TrimSpace(req.AuthID)
	var models []pluginapi.ModelInfo
	if realm == realmGlobal {
		// The legacy Global discovery path (/console/enterprises/personal/models)
		// answers 500 for every Global token (CB-024, CB-039): calling it only
		// burns a request before falling back. The live Global catalog comes from
		// the Model Manager fetch (/v2 ∪ /v3/config) in mmEmissionModels.
		models = fallbackModelsForAuth(req.StorageJSON)
	} else {
		models = fetchDynamicModelsFromStorage(req.AuthID, req.StorageJSON)
	}
	// Model Manager: emit the same union the panel shows (dynamic ∪ catalog ∪
	// upstream ∪ custom), then disabled filter + dynamic per-realm prefix.
	models = mmEmissionModels(models, realm, authID)
	models = mmFilterDisabled(models, realm)
	models = applyDynamicPrefix(models, realm)
	models = filterExcludedModels(models, req.Host)
	return okEnvelope(pluginapi.ModelResponse{Provider: providerName, Models: models})
}
