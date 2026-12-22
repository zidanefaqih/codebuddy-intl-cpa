package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// Use a fixed upstream ID in both realm catalogs. A client alias must not
// redirect a cost-bounded connection check to a different model.
const accountCheckModel = "deepseek-v4.1-flash"

// The caller has confirmed the charge and loaded this account under its lock.
// Share admission with ordinary chats, but never enter the retry loop or turn
// this diagnostic into a recovery probe or a change to routing state.
func testAccountConnection(f pluginapi.HostAuthFileEntry, sa *storedAuth) (map[string]any, error) {
	if strings.TrimSpace(f.AuthIndex) == "" || sa == nil || strings.TrimSpace(sa.Auth.AccessToken) == "" {
		return nil, errors.New("missing account credentials")
	}
	if listAuthEntryDisabled(f) {
		return nil, errors.New("account is disabled")
	}
	cand := &failoverCandidate{
		AuthID: f.AuthIndex, RecordID: f.ID, Aliases: []string{f.Name},
		Auth: sa, RateModel: accountCheckModel,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	release, err := admitCandidateAttempt(ctx, cand)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, errors.New("account or model is on cooldown")
	}
	defer release()

	const payload = `{"model":"` + accountCheckModel + `","stream":true,"max_tokens":32,"messages":[` +
		`{"role":"system","content":"You are a helpful assistant."},` +
		`{"role":"user","content":"reply with exactly: OK"}]}`
	start := time.Now()
	completion, err := upstreamAttempt(ctx, []byte(payload), accountCheckModel, cand)
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		// Neither transport errors nor SSE error frames are safe to display.
		status, body := upstreamStatusOf(err)
		if status == 0 {
			if frame, ok := strings.CutPrefix(err.Error(), "upstream SSE error: "); ok {
				body = frame
			}
		}
		if isRateLimitResponse(status, body) {
			if status != 0 {
				return nil, fmt.Errorf("chat rate limited (HTTP %d); try again later", status)
			}
			return nil, errors.New("chat rate limited; try again later")
		}
		if status != 0 {
			return nil, fmt.Errorf("chat request failed (HTTP %d)", status)
		}
		return nil, errors.New("chat request failed or returned an invalid stream")
	}
	var result struct {
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			Finish string `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal(completion, &result) != nil || len(result.Choices) == 0 {
		return nil, errors.New("invalid chat completion")
	}
	choice := result.Choices[0]
	reply := strings.TrimSpace(choice.Message.Content)
	if choice.Message.Role != "assistant" || reply == "" || (choice.Finish != "stop" && choice.Finish != "length") {
		return nil, errors.New("chat returned no usable assistant reply")
	}
	reply = redactAccountText(sa, reply)
	// truncate counts bytes; discard a partial final rune rather than emit it.
	reply = strings.ToValidUTF8(truncate(reply, 80), "")
	return map[string]any{"model": accountCheckModel, "elapsed_ms": elapsed, "reply": reply}, nil
}

// Bare opaque tokens echoed by an upstream need not match the JWT or bearer
// patterns. Redact before truncating so even a partial token cannot escape.
func redactAccountText(sa *storedAuth, text string) string {
	for _, token := range []string{sa.Auth.AccessToken, sa.Auth.RefreshToken, deviceTokenFor(sa)} {
		if token != "" {
			text = strings.ReplaceAll(text, token, "***")
		}
	}
	return redactSecrets(text)
}

func fetchAccountNickname(sa *storedAuth) (string, error) {
	if sa == nil || strings.TrimSpace(sa.Account.UID) == "" || strings.TrimSpace(sa.Auth.AccessToken) == "" {
		return "", errors.New("profile lookup requires an account UID and access token")
	}
	origin := "https://www.workbuddy.cn"
	if !isCNAuth(sa) {
		origin = "https://www.workbuddy.ai"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/console/account", nil)
	if err != nil {
		return "", errors.New("could not prepare profile request")
	}
	req.Header.Set("Authorization", "Bearer "+sa.Auth.AccessToken)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("X-Client-Platform", "web")
	req.Header.Set("Origin", origin)
	req.Header.Set("Referer", origin+"/profile/account-settings")
	resp, err := hostHTTPDo(req)
	if err != nil {
		return "", errors.New("account profile request failed")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("account profile request failed (HTTP %d)", resp.StatusCode)
	}
	// The console also returns private fields such as phoneNumber. Never
	// decode those fields or include response text in an error.
	var profile struct {
		UID      string `json:"uid"`
		Nickname string `json:"nickname"`
	}
	if json.Unmarshal(resp.Body, &profile) != nil || profile.UID != sa.Account.UID {
		return "", errors.New("invalid profile or account UID mismatch")
	}
	nickname := strings.TrimSpace(profile.Nickname)
	if nickname == "" || strings.ContainsRune(nickname, utf8.RuneError) ||
		strings.IndexFunc(nickname, unicode.IsControl) >= 0 || redactAccountText(sa, nickname) != nickname {
		return "", errors.New("account profile has no valid nickname")
	}
	return nickname, nil
}
