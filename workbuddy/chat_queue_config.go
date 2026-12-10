package main

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const defaultChatQueueWait = 5 * time.Second

var (
	// Serialize configure and management updates so a concurrent save cannot
	// publish an older state after a newer one has been written.
	chatQueueConfigMu sync.Mutex

	// These settings and the shutdown notification are protected by chatGateMu.
	chatQueueYAML    *bool
	chatQueuePanel   *bool
	chatQueueStopped = make(chan struct{})
)

func chatQueueWaitLocked() time.Duration {
	wait, err := time.ParseDuration(strings.TrimSpace(os.Getenv("WB_CHAT_QUEUE_WAIT")))
	if err != nil || wait <= 0 || wait > maxChatQueueWait {
		wait = 0
	}
	pref := chatQueuePanel
	if chatQueueYAML != nil {
		pref = chatQueueYAML
	}
	if pref == nil {
		return wait
	}
	if !*pref {
		return 0
	}
	if wait == 0 {
		return defaultChatQueueWait
	}
	return wait
}

func stopChatQueueIfDisabledLocked() {
	if chatQueueWaitLocked() == 0 {
		close(chatQueueStopped)
		chatQueueStopped = make(chan struct{})
	}
}

func applyChatQueuePreference(configured *bool) {
	chatQueueConfigMu.Lock()
	defer chatQueueConfigMu.Unlock()
	state, err := loadState()
	chatGateMu.Lock()
	defer chatGateMu.Unlock()
	chatQueueYAML = configured
	if err == nil {
		chatQueuePanel = state.ChatQueueEnabled
	}
	stopChatQueueIfDisabledLocked()
}

func chatQueueStatus() map[string]any {
	chatGateMu.Lock()
	defer chatGateMu.Unlock()
	wait := chatQueueWaitLocked()
	return map[string]any{
		"enabled":        wait > 0,
		"wait":           wait.String(),
		"config_managed": chatQueueYAML != nil,
	}
}

func setChatQueueConfig(req pluginapi.ManagementRequest) (int, map[string]any) {
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil || body.Enabled == nil {
		return http.StatusBadRequest, map[string]any{"error": `expected {"enabled": true|false}`}
	}

	chatQueueConfigMu.Lock()
	defer chatQueueConfigMu.Unlock()
	if chatQueueStatus()["config_managed"] == true {
		return http.StatusConflict, map[string]any{"error": "chat queue is managed by chat_queue_enabled in CPA config"}
	}
	if err := mutateState(func(state *wbStateFile) error {
		state.ChatQueueEnabled = body.Enabled
		return nil
	}); err != nil {
		guardLogf("chat queue: cannot save preference: %v", err)
		return http.StatusInternalServerError, map[string]any{"error": "could not save chat queue preference"}
	}
	chatGateMu.Lock()
	chatQueuePanel = body.Enabled
	stopChatQueueIfDisabledLocked()
	chatGateMu.Unlock()
	return http.StatusOK, chatQueueStatus()
}
