package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

func prepareChatQueueConfig(t *testing.T) {
	t.Helper()
	t.Setenv("WORKBUDDY_DATA_DIR", t.TempDir())
	t.Cleanup(func() {
		chatGateMu.Lock()
		defer chatGateMu.Unlock()
		chatQueueYAML, chatQueuePanel = nil, nil
		stopChatQueueIfDisabledLocked()
	})
	applyChatQueuePreference(nil)
}

func TestChatQueueConfigPrecedenceAndPersistence(t *testing.T) {
	t.Setenv("WB_CHAT_QUEUE_WAIT", "")
	prepareChatQueueConfig(t)
	check := func(enabled, managed bool, wait string) {
		t.Helper()
		status := chatQueueStatus()
		if status["enabled"] != enabled || status["config_managed"] != managed || status["wait"] != wait {
			t.Fatalf("unexpected status: %+v", status)
		}
	}
	check(false, false, "0s")
	enable := pluginapi.ManagementRequest{Body: []byte(`{"enabled":true}`)}
	disable := pluginapi.ManagementRequest{Body: []byte(`{"enabled":false}`)}
	if code, out := setChatQueueConfig(enable); code != http.StatusOK {
		t.Fatalf("enable: %d %+v", code, out)
	}
	check(true, false, "5s")
	if code, out := setChatQueueConfig(disable); code != http.StatusOK {
		t.Fatalf("disable: %d %+v", code, out)
	}
	t.Setenv("WB_CHAT_QUEUE_WAIT", "7s")
	applyChatQueuePreference(nil)
	check(false, false, "0s")
	applyChatQueuePreference(boolPtr(true))
	check(true, true, "7s")
	if code, out := setChatQueueConfig(disable); code != http.StatusConflict {
		t.Fatalf("YAML setting should prevent a panel write: %d %+v", code, out)
	}
	applyChatQueuePreference(boolPtr(false))
	check(false, true, "0s")
	applyChatQueuePreference(nil)
	check(false, false, "0s")
}

func TestChatQueueDisableDropsWaitingRequest(t *testing.T) {
	t.Setenv("WB_CHAT_QUEUE_WAIT", "5s")
	prepareChatQueueConfig(t)
	cands := exhaustedCandidates(t)[:1]
	holdChatSlot(t, cands[0])
	holdChatSlot(t, cands[0])

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan failoverResult, 1)
	go func() {
		done <- runFailover(cands, func(*failoverCandidate) (attemptOutcome, int, string, error) {
			return outcomeSuccess, 0, "", nil
		}, ctx)
	}()

	awaitChatQueue(t, cands[0], 1)
	code, out := setChatQueueConfig(pluginapi.ManagementRequest{Body: []byte(`{"enabled":false}`)})
	if code != http.StatusOK {
		t.Fatalf("disable: %d %+v", code, out)
	}
	res := awaitChatResult(t, done)
	if res.Status != http.StatusTooManyRequests || len(res.Tried) != 0 || !strings.Contains(res.Body, "queue was disabled") {
		t.Fatalf("pending request should fail locally after disabling: %+v", res)
	}
	awaitChatQueue(t, cands[0], 0)
}
