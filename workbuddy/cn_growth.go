package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

type cnGrowthRequest struct {
	AuthIndex string `json:"auth_index"`
	All       bool   `json:"all"`
	Action    string `json:"action"`
	TaskCode  string `json:"task_code"`
	AutoClaim bool   `json:"auto_claim"`
	Confirm   bool   `json:"confirm"`
	Refresh   bool   `json:"-"`
}

func parseCNGrowthRequest(req pluginapi.ManagementRequest) (cnGrowthRequest, error) {
	var op cnGrowthRequest
	if req.Method == http.MethodGet {
		if len(req.Query["auth_index"]) == 1 {
			op.AuthIndex = req.Query["auth_index"][0]
		}
		op.All = len(req.Query["all"]) == 1 && req.Query["all"][0] == "true"
		op.Refresh = len(req.Query["refresh"]) == 1 && req.Query["refresh"][0] == "true"
	} else {
		dec := json.NewDecoder(bytes.NewReader(req.Body))
		dec.DisallowUnknownFields()
		if !json.Valid(req.Body) || dec.Decode(&op) != nil {
			return op, errors.New("invalid task request")
		}
		switch op.Action {
		case "accept", "claim_all", "checkin", "travel", "redeem":
		case "claim":
			if op.All || !cnTaskCode.MatchString(op.TaskCode) {
				return op, errors.New("claim requires one account and task_code")
			}
		case "makeup", "draw", "open":
			if op.All || !op.Confirm {
				return op, errors.New("spending requires one account and confirm=true")
			}
		default:
			return op, errors.New("unknown task action")
		}
		if (op.AutoClaim && op.Action != "accept") || (op.TaskCode != "" && op.Action != "claim") {
			return op, errors.New("invalid options for task action")
		}
	}
	if op.All == (op.AuthIndex != "") || op.AuthIndex != strings.TrimSpace(op.AuthIndex) {
		return op, errors.New("specify either auth_index or all=true")
	}
	return op, nil
}

type cnGrowthResult struct {
	AuthIndex string      `json:"auth_index"`
	Snapshot  *cnSnapshot `json:"snapshot,omitempty"`
	Accepted  []string    `json:"accepted,omitempty"`
	Claimed   []string    `json:"claimed,omitempty"`
	Redeemed  []string    `json:"redeemed,omitempty"`
	Credit    int         `json:"credit,omitempty"`
	Energy    int         `json:"energy,omitempty"`
	Done      string      `json:"done,omitempty"`
	Detail    string      `json:"detail,omitempty"`
	Skipped   string      `json:"skipped,omitempty"`
	Errors    []string    `json:"errors,omitempty"`
}

func (r *cnGrowthResult) fail(label string, err error) {
	r.Errors = append(r.Errors, truncateRedacted(label+": "+err.Error(), 200))
}

func handleCNGrowth(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
	op, err := parseCNGrowthRequest(req)
	if err != nil {
		return mgmtJSONResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	files, err := hostAuthList()
	if err != nil {
		return mgmtJSONResponse(http.StatusInternalServerError, map[string]string{"error": truncateRedacted(err.Error(), 160)})
	}
	rows := runCNGrowth(op, files, hostAuthGetBundle)
	if !op.All && len(rows) == 0 {
		return mgmtJSONResponse(http.StatusNotFound, map[string]string{"error": "account not found"})
	}
	return mgmtJSONResponse(http.StatusOK, map[string]any{"results": rows})
}

func personalCN(sa *storedAuth) bool {
	if sa == nil || isGlobalDomain(sa.Auth.Domain) || strings.TrimSpace(sa.Account.EnterpriseID) != "" {
		return false
	}
	global, enterprise := tokenScope(sa.Auth.AccessToken)
	return !global && !enterprise
}

type cnBundleReader func(string) (*storedAuth, *hostAuthPhysical, error)

// One panel action is one management request, including for large account lists.
// Keep host order and limit concurrent account work like manual check-in.
func runCNGrowth(op cnGrowthRequest, files []pluginapi.HostAuthFileEntry, read cnBundleReader) []cnGrowthResult {
	if !op.All {
		for _, f := range files {
			if f.AuthIndex != "" && f.AuthIndex == op.AuthIndex {
				return []cnGrowthResult{cnGrowthAccount(op, f, read)}
			}
		}
		return nil
	}
	results := make([]cnGrowthResult, len(files))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, f := range files {
		if f.AuthIndex == "" {
			continue
		}
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			results[i] = cnGrowthAccount(op, f, read)
		})
	}
	wg.Wait()
	out := results[:0]
	for i := range results {
		r := &results[i]
		if r.AuthIndex != "" && r.Skipped != "ineligible" {
			out = append(out, *r)
		}
	}
	return out
}

func cnGrowthAccount(op cnGrowthRequest, f pluginapi.HostAuthFileEntry, read cnBundleReader) cnGrowthResult {
	r := cnGrowthResult{AuthIndex: f.AuthIndex}
	if op.Action != "" {
		unlock := lockAuthMutation(f.AuthIndex, f.ID)
		defer unlock()
	}
	// Disabled in the host list can be stale in either direction. Always read
	// the physical record after acquiring the lock, including for check-in.
	sa, phys, err := read(f.AuthIndex)
	if err != nil {
		r.fail("account", err)
		return r
	}
	if phys == nil || phys.AuthIndex != f.AuthIndex || phys.Disabled || !personalCN(sa) {
		r.Skipped = "ineligible"
		return r
	}
	switch op.Action {
	case "":
		r.loadSnapshot(sa, f.ID, op.Refresh)
	case "accept", "claim", "claim_all":
		r.runTasks(sa, op)
	case "checkin":
		out := checkinLocked(f, sa, map[string]any{"auth_index": f.AuthIndex})
		logCheckinOutcome(f.AuthIndex, out)
		switch {
		case out["skipped"] == true:
			r.Skipped = "checked_in"
		case out["success"] == true:
			r.Done = "checkin"
		default:
			msg, _ := out["message"].(string)
			if msg == "" {
				msg, _ = out["error"].(string)
			}
			r.fail("checkin", errors.New(msg))
		}
	default:
		if err := r.runBenefit(sa, op.Action); err != nil {
			r.fail(op.Action, err)
		}
	}
	return r
}
