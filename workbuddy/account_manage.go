package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

const (
	manualDisabledKey = "workbuddy_manual_disabled"
	clientProfileKey  = "workbuddy_client_profile"
)

func managedAccount(index string) (pluginapi.HostAuthFileEntry, error) {
	files, err := hostAuthList()
	if err != nil {
		return pluginapi.HostAuthFileEntry{}, err
	}
	for _, f := range files {
		if index != "" && f.AuthIndex == index {
			return f, nil
		}
	}
	return pluginapi.HostAuthFileEntry{}, errors.New("account not found")
}

// The ordinary disabled flag can be set by credit reconciliation. Only an
// explicit manual stop should survive credit recovery and scheduled maintenance.
func manuallyStopped(phys *hostAuthPhysical) bool {
	if phys == nil || !phys.Disabled {
		return false
	}
	var flags struct {
		Manual bool `json:"workbuddy_manual_disabled"`
	}
	return json.Unmarshal(phys.JSON, &flags) == nil && flags.Manual
}

// Preserve the exact physical name and unrelated provider fields, including
// operator notes and integer metadata that cannot round-trip through float64.
func managedStorage(phys *hostAuthPhysical, sa *storedAuth) ([]byte, error) {
	raw, err := mergeAuthStorageJSON(phys.JSON, sa)
	if err != nil {
		return nil, err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	doc["disabled"], _ = json.Marshal(phys.Disabled)
	if sa.manualDisabled && phys.Disabled {
		doc[manualDisabledKey] = json.RawMessage("true")
	} else {
		delete(doc, manualDisabledKey)
	}
	if sa.clientProfile != "" {
		doc[clientProfileKey], _ = json.Marshal(sa.clientProfile)
	} else {
		delete(doc, clientProfileKey)
	}
	return json.Marshal(doc)
}

func saveManagedAccount(f pluginapi.HostAuthFileEntry, phys *hostAuthPhysical, sa *storedAuth) error {
	if phys == nil || phys.AuthIndex != f.AuthIndex || phys.Name != f.Name || !isWorkbuddyAuthName(phys.Name) {
		return errors.New("account changed; refresh the account list")
	}
	raw, err := managedStorage(phys, sa)
	if err != nil {
		return err
	}
	if err := hostAuthSaveJSON(phys.Name, raw); err != nil {
		return errors.New("could not save account")
	}
	lifecycleState.Delete(f.ID)
	accountCache.Delete(f.ID)
	return nil
}

type manageRequest struct {
	Action  string   `json:"action"`
	Indices []string `json:"auth_indices"`
	Profile string   `json:"profile"`
	Confirm bool     `json:"confirm"`
}

func (op *manageRequest) valid() bool {
	if len(op.Indices) == 0 || (op.Action != "profile" && op.Profile != "") {
		return false
	}
	seen := make(map[string]bool, len(op.Indices))
	for _, index := range op.Indices {
		if index == "" || strings.TrimSpace(index) != index || seen[index] {
			return false
		}
		seen[index] = true
	}
	switch op.Action {
	case "disable", "enable":
		return true
	case "nickname":
		return len(op.Indices) == 1
	case "test":
		return len(op.Indices) == 1 && op.Confirm
	case "profile":
		return len(op.Indices) == 1 && (op.Profile == "wb" || op.Profile == "vsc" || op.Profile == "cli")
	}
	return false
}

func handleManageAccounts(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	var op manageRequest
	dec := json.NewDecoder(bytes.NewReader(req.Body))
	dec.DisallowUnknownFields()
	if !json.Valid(req.Body) || dec.Decode(&op) != nil || !op.valid() {
		return mgmtJSONResponse(http.StatusBadRequest, map[string]string{"error": "invalid account action or selection"})
	}
	files, err := hostAuthList()
	if err != nil {
		return mgmtJSONResponse(http.StatusInternalServerError, map[string]string{"error": "cannot list accounts"})
	}
	byIndex := make(map[string]*pluginapi.HostAuthFileEntry, len(files))
	for i := range files {
		byIndex[files[i].AuthIndex] = &files[i]
	}
	results := make([]map[string]any, 0, len(op.Indices))
	for _, index := range op.Indices {
		result := map[string]any{"auth_index": index}
		if f := byIndex[index]; f == nil {
			result["error"] = "account not found"
		} else if err := manageOne(*f, &op, result); err != nil {
			result["error"] = truncateRedacted(err.Error(), 180)
		}
		results = append(results, result)
	}
	return mgmtJSONResponse(http.StatusOK, map[string]any{"results": results})
}

func manageOne(f pluginapi.HostAuthFileEntry, op *manageRequest, result map[string]any) error {
	unlock := lockAuthMutation(f.AuthIndex, f.ID)
	defer unlock()
	sa, phys, err := hostAuthGetBundle(f.AuthIndex)
	if err != nil || phys.Name != f.Name || phys.AuthIndex != f.AuthIndex {
		return errors.New("account unavailable; refresh the account list")
	}
	switch op.Action {
	case "enable", "disable":
		phys.Disabled = op.Action == "disable"
		sa.manualDisabled = phys.Disabled
	case "profile":
		sa.clientProfile = op.Profile
	case "nickname":
		name, err := fetchAccountNickname(sa)
		if err != nil {
			return err
		}
		sa.Account.Nickname = name
		result["nickname"] = name
	case "test":
		f.Disabled = phys.Disabled
		check, err := testAccountConnection(f, sa)
		if err != nil {
			return err
		}
		result["test"] = check
		accountCache.Delete(f.ID)
		return nil
	default:
		return errors.New("invalid account action")
	}
	return saveManagedAccount(f, phys, sa)
}
