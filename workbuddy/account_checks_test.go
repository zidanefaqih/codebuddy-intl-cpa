package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func checkFixtureAuth() *storedAuth {
	return &storedAuth{
		Auth:    storedTokens{AccessToken: "check-access", RefreshToken: "check-refresh", Domain: "www.codebuddy.cn"},
		Account: storedAccount{UID: "check-user", Nickname: "original"},
	}
}

// Intercept the bridge's direct transport and suppress the independent
// version feed. An unexpected retry or additional request fails the test.
func expectAccountRequest(t *testing.T, count, status int, body string, inspect func(*http.Request)) {
	t.Helper()
	stubClientVersionRefresh(t)
	calls := 0
	t.Cleanup(func() {
		if calls != count {
			t.Errorf("got %d requests, want %d", calls, count)
		}
	})
	t.Cleanup(setDirectTransport(executorErrorTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls > count {
			return nil, errors.New("unexpected extra request")
		}
		if inspect != nil {
			inspect(req)
		}
		if status == 0 {
			return nil, errors.New(body)
		}
		return &http.Response{StatusCode: status, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
	})))
}

func TestAccountConnectionUsesOnlySelectedAccount(t *testing.T) {
	f := testAuthEntry("check-index", "check-record", false)
	sa := checkFixtureAuth()
	sa.Auth.Domain = "www.codebuddy.ai"
	body := `data: {"model":"private-field","choices":[{"delta":{"content":"O","reasoning_content":"private-field"}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"content":"K"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	expectAccountRequest(t, 1, 200, body, func(req *http.Request) {
		if req.Method != http.MethodPost || req.URL.String() != endpointChatFor(sa) ||
			req.Header.Get("Authorization") != "Bearer "+sa.Auth.AccessToken || req.Header.Get("X-User-Id") != sa.Account.UID ||
			req.Header.Get("X-Refresh-Token") != "" {
			t.Fatal("request did not use the selected chat account")
		}
		if accountInFlightSnapshot()["global:check-user"] != 1 {
			t.Fatal("chat bypassed the shared account slot")
		}
		var chat struct {
			Model     string                           `json:"model"`
			Stream    bool                             `json:"stream"`
			MaxTokens int                              `json:"max_tokens"`
			Messages  []struct{ Role, Content string } `json:"messages"`
		}
		if json.NewDecoder(req.Body).Decode(&chat) != nil || !chat.Stream || chat.Model != "deepseek-v4.1-flash" ||
			chat.MaxTokens <= 0 || chat.MaxTokens > 32 || len(chat.Messages) != 2 ||
			chat.Messages[1].Role != "user" || chat.Messages[1].Content != "reply with exactly: OK" {
			t.Fatal("expected one bounded chat prompt")
		}
	})
	got, err := testAccountConnection(f, sa)
	elapsed, timed := got["elapsed_ms"].(int64)
	if err != nil || !timed || elapsed < 0 || len(got) != 3 || got["model"] != "deepseek-v4.1-flash" || got["reply"] != "OK" {
		t.Fatalf("unexpected result: %v, %v", got, err)
	}
	if accountInFlightSnapshot()["global:check-user"] != 0 {
		t.Fatal("chat leaked a slot")
	}
}

func TestAccountConnectionRedactsBeforeTruncating(t *testing.T) {
	sa := checkFixtureAuth()
	body := `data: {"choices":[{"delta":{"content":"check-access check-refresh Bearer opaque-fixture-token ` + strings.Repeat("好", 50) + `"}}]}` + "\n\n"
	expectAccountRequest(t, 1, 200, body, nil)
	got, err := testAccountConnection(testAuthEntry("check-index", "check-record", false), sa)
	reply, _ := got["reply"].(string)
	if err != nil || !utf8.ValidString(reply) || len(reply) > 80 || !strings.HasPrefix(reply, "*** *** Bearer *** 好") {
		t.Fatal("reply was not safely redacted and bounded")
	}
}

func TestAccountConnectionRejectsUncertainResultsWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		rate   bool
	}{
		{"rate limited", 429, `{"msg":"private"}`, true},
		{"code 6004", 403, `{"code":6004,"msg":"private"}`, true},
		{"rate error frame", 200, `data: {"error":{"code":6004,"message":"private"}}`, true},
		{"other upstream error", 401, `{"msg":"private"}`, false},
		{"transport", 0, "private", false},
		{"empty stream", 200, "data: [DONE]\n\n", false},
		{"no answer", 200, `data: {"choices":[{"delta":{"reasoning_content":"private"}}]}`, false},
		{"non assistant", 200, `data: {"choices":[{"delta":{"role":"user","content":"private"}}]}`, false},
		{"failed finish", 200, `data: {"choices":[{"delta":{"content":"private"},"finish_reason":"error"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectAccountRequest(t, 1, tc.status, tc.body, nil)
			f := testAuthEntry("check-index", "check-record", false)
			sa := checkFixtureAuth()
			got, err := testAccountConnection(f, sa)
			if got != nil || err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "rate limited") != tc.rate {
				t.Fatal("missing or unsafe connection error")
			}
			c := &failoverCandidate{AuthID: f.AuthIndex, Auth: sa, RateModel: accountCheckModel}
			if accountInFlightSnapshot()[accountGateKey(c)] != 0 || candidateOnCooldown(c) {
				t.Fatal("failed check changed account admission state")
			}
		})
	}
}

func TestAccountConnectionRespectsAdmission(t *testing.T) {
	expectAccountRequest(t, 0, 0, "", nil)
	f := testAuthEntry("check-index", "check-record", false)
	sa := checkFixtureAuth()
	f.Disabled = true
	if _, err := testAccountConnection(f, sa); err == nil {
		t.Fatal("check admitted a disabled account")
	}
	f.Disabled = false
	key := modelCooldownKey(f.Name, accountCheckModel)
	markAuthCooldown(key, time.Now().Add(time.Minute))
	t.Cleanup(func() { resetAuthCooldown(key) })
	if _, err := testAccountConnection(f, sa); err == nil || !isAuthOnCooldown(key) {
		t.Fatal("check bypassed or cleared model cooldown")
	}
	resetAuthCooldown(key)
	for range maxAccountChatInFlight {
		release, err := admitCandidateAttempt(t.Context(), &failoverCandidate{AuthID: "other-index", Auth: sa})
		if err != nil || release == nil {
			t.Fatal("failed to occupy account slot")
		}
		t.Cleanup(release)
	}
	if _, err := testAccountConnection(f, sa); !errors.Is(err, errAccountBusy) {
		t.Fatalf("expected shared UID capacity limit, got %v", err)
	}
}

func TestFetchAccountNicknameUsesOnlyMatchingConsoleProfile(t *testing.T) {
	for _, tc := range []struct{ domain, origin string }{
		{"www.codebuddy.cn", "https://www.workbuddy.cn"},
		{"https://www.codebuddy.ai/legacy", "https://www.workbuddy.ai"},
	} {
		t.Run(tc.domain, func(t *testing.T) {
			sa := checkFixtureAuth()
			sa.Auth.Domain = tc.domain
			expectAccountRequest(t, 1, 200, `{"uid":"check-user","nickname":"  测试账户  ","phoneNumber":"private"}`, func(req *http.Request) {
				if req.Method != http.MethodGet || req.URL.String() != tc.origin+"/console/account" ||
					req.Header.Get("Authorization") != "Bearer "+sa.Auth.AccessToken || req.Header.Get("X-Client-Platform") != "web" ||
					req.Header.Get("X-Refresh-Token") != "" {
					t.Fatal("wrong console request")
				}
			})
			got, err := fetchAccountNickname(sa)
			if err != nil || got != "测试账户" || sa.Account.Nickname != "original" {
				t.Fatal("expected only the trimmed nickname without mutating storage")
			}
		})
	}
}

func TestFetchAccountNicknameFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"transport", 0, "private"},
		{"error status", 403, `{"uid":"check-user","nickname":"private"}`},
		{"bad JSON", 200, `{"phoneNumber":"private"`},
		{"missing UID", 200, `{"nickname":"private"}`},
		{"different UID", 200, `{"uid":"CHECK-USER","nickname":"private"}`},
		{"wrong UID type", 200, `{"uid":23,"nickname":"private"}`},
		{"missing nickname", 200, `{"uid":"check-user","phoneNumber":"private"}`},
		{"not a string", 200, `{"uid":"check-user","nickname":{"phoneNumber":"private"}}`},
		{"blank", 200, `{"uid":"check-user","nickname":"  "}`},
		{"control character", 200, `{"uid":"check-user","nickname":"private\u0000"}`},
		{"token echo", 200, `{"uid":"check-user","nickname":"check-access"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectAccountRequest(t, 1, tc.status, tc.body, nil)
			got, err := fetchAccountNickname(checkFixtureAuth())
			if got != "" || err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "check-access") {
				t.Fatal("unsafe profile result")
			}
		})
	}
	t.Run("no stored UID", func(t *testing.T) {
		expectAccountRequest(t, 0, 0, "", nil)
		sa := checkFixtureAuth()
		sa.Account.UID = ""
		if _, err := fetchAccountNickname(sa); err == nil {
			t.Fatal("profile lookup without stored identity")
		}
	})
}
