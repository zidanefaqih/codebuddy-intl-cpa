// CN growth uses the chat host, not the Global daily bonus / CN billing host.
// These operations only consume upstream progress. Nothing reports activity.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"time"
)

const cnTasksPath = "/v2/activity/growth/tasks"

// cnGrowthCall does not replay a POST after an ambiguous transport failure.
// A missing business code is not confirmation, even with HTTP 200.
func cnGrowthCall(sa *storedAuth, path string, payload, out any) error {
	method := http.MethodGet
	var body []byte
	if payload != nil {
		method = http.MethodPost
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, upstreamBaseCN+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	commonHeaders(req)
	applyIdentityHeaders(req, sa)
	billingHeaders(req, sa)
	resp, err := hostHTTPDo(req)
	if err != nil {
		return errors.New(truncate(redactAccountText(sa, err.Error()), 160))
	}
	var env struct {
		Code *int            `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if json.Unmarshal(resp.Body, &env) == nil && env.Msg != "" {
			return fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(redactAccountText(sa, env.Msg), 120))
		}
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if json.Unmarshal(resp.Body, &env) != nil || env.Code == nil {
		return errors.New("invalid growth response")
	}
	if *env.Code != 0 {
		return fmt.Errorf("code=%d %s", *env.Code, truncate(redactAccountText(sa, env.Msg), 120))
	}
	if out != nil && (len(env.Data) == 0 || bytes.Equal(env.Data, []byte("null")) || json.Unmarshal(env.Data, out) != nil) {
		return errors.New("invalid growth data")
	}
	return nil
}

type cnTask struct {
	Code         string `json:"task_code"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	TaskDesc     string `json:"task_desc,omitempty"`
	Status       string `json:"accept_status"`
	Type         string `json:"task_type"`
	RewardCredit int    `json:"reward_credit"`
	RewardEnergy int    `json:"reward_energy"`
	Progress     struct {
		Current *int `json:"current"`
		Target  *int `json:"target"`
	} `json:"progress"`
	Claimable bool `json:"claimable"`
}

// Codes become one URL segment when claiming. Dots inside model names are valid.
var cnTaskCode = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_.-]*$`)

func (t *cnTask) canClaim() bool {
	if !cnTaskCode.MatchString(t.Code) {
		return false
	}
	p := t.Progress
	switch t.Status {
	case "completed":
		return true
	case "accepted", "in_progress":
	default:
		return false
	}
	return p.Target != nil && *p.Target > 0 && p.Current != nil && *p.Current >= *p.Target
}

func fetchCNTasks(sa *storedAuth) ([]cnTask, error) {
	var data struct {
		Tasks []cnTask `json:"tasks"`
	}
	if err := cnGrowthCall(sa, cnTasksPath, nil, &data); err != nil {
		return nil, err
	}
	if data.Tasks == nil {
		return nil, errors.New("missing task list")
	}
	seen := make(map[string]bool, len(data.Tasks))
	for i := range data.Tasks {
		t := &data.Tasks[i]
		if seen[t.Code] {
			return nil, errors.New("duplicate task code")
		}
		seen[t.Code] = true
		t.Claimable = t.canClaim()
	}
	return data.Tasks, nil
}

func (r *cnGrowthResult) accept(sa *storedAuth, codes []string) {
	for part := range slices.Chunk(codes, 20) {
		var data struct {
			Results []struct {
				Code    string `json:"task_code"`
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"results"`
		}
		if err := cnGrowthCall(sa, cnTasksPath+"/accept", map[string][]string{"task_codes": part}, &data); err != nil {
			for _, code := range part {
				r.fail(code, err)
			}
			continue
		}
		// Match by code, not response position: individual tasks may be omitted.
		for _, code := range part {
			reason := "missing result"
			for _, item := range data.Results {
				if item.Code != code {
					continue
				}
				switch item.Status {
				case "accepted":
					r.Accepted = append(r.Accepted, code)
					reason = ""
				case "already_accepted":
					reason = ""
				default:
					reason = truncate(redactAccountText(sa, item.Status+": "+item.Message), 120)
				}
				break
			}
			if reason != "" {
				r.fail(code, errors.New(reason))
			}
		}
	}
}

func (r *cnGrowthResult) claim(sa *storedAuth, code string) {
	var reward struct {
		Credit int `json:"credit"`
		Energy int `json:"energy"`
	}
	if err := cnGrowthCall(sa, "/activity/growth/tasks/"+code+"/claim", struct{}{}, &reward); err != nil {
		r.fail(code, err)
		return
	}
	r.Claimed = append(r.Claimed, code)
	r.Credit += reward.Credit
	r.Energy += reward.Energy
}

// The caller holds the account lock across the authoritative read and writes.
func (r *cnGrowthResult) runTasks(sa *storedAuth, op cnGrowthRequest) {
	tasks, err := fetchCNTasks(sa)
	if err != nil {
		r.fail("tasks", err)
		return
	}
	if op.Action == "claim" {
		for i := range tasks {
			if tasks[i].Code == op.TaskCode && tasks[i].Claimable {
				r.claim(sa, op.TaskCode)
				return
			}
		}
		r.Skipped = "not_claimable"
		return
	}
	var attempted map[string]bool
	if op.Action == "accept" {
		var codes []string
		if op.AutoClaim {
			attempted = make(map[string]bool)
		}
		for i := range tasks {
			t := &tasks[i]
			// The Buddy reward unlocks single tasks. Claim it first only when opted in.
			if op.AutoClaim && t.Type == "auto" && t.Claimable {
				attempted[t.Code] = true
				r.claim(sa, t.Code)
			}
			if t.Status == "not_accepted" && t.Type != "auto" && cnTaskCode.MatchString(t.Code) {
				codes = append(codes, t.Code)
			}
		}
		r.accept(sa, codes)
		if !op.AutoClaim {
			return
		}
		if len(codes) != 0 {
			tasks, err = fetchCNTasks(sa)
			if err != nil {
				r.fail("tasks", err)
				return
			}
		}
	}
	for i := range tasks {
		t := &tasks[i]
		if t.Claimable && !attempted[t.Code] {
			r.claim(sa, t.Code)
		}
	}
}
