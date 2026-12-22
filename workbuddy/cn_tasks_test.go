package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// Intercept every request, including unexpected writes. Tests never contact a
// real account or the version feed, even if upstream routes change.
func mockCN(t *testing.T, serve func(string, string) string) {
	t.Helper()
	stubClientVersionRefresh(t)
	t.Cleanup(setDirectTransport(executorErrorTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "copilot.tencent.com" || req.Header.Get("Accept") != "application/json" || req.Header.Get("X-Refresh-Token") != "" {
			t.Errorf("invalid CN request to %s", req.URL.Host)
		}
		var body []byte
		if req.Body != nil {
			body, _ = io.ReadAll(req.Body)
		}
		data := serve(req.Method+" "+req.URL.Path, string(body))
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	})))
}

func TestCNTaskClaimsRequireServerProgress(t *testing.T) {
	const list = `{"tasks":[
		{"task_code":"done","accept_status":"completed"},
		{"task_code":"met","accept_status":"in_progress","progress":{"current":3,"target":3}},
		{"task_code":"partial","accept_status":"accepted","progress":{"current":2,"target":3}},
		{"task_code":"zero","accept_status":"accepted","progress":{"current":1,"target":0}},
		{"task_code":"missing","accept_status":"accepted","claimable":true},
		{"task_code":"received","accept_status":"claimed","progress":{"current":3,"target":3}},
		{"task_code":"new","accept_status":"not_accepted","progress":{"current":1,"target":1}},
		{"task_code":"other","accept_status":"unknown","progress":{"current":1,"target":1}},
		{"task_code":"../wrong","accept_status":"completed"}]}`
	var calls []string
	mockCN(t, func(path, body string) string {
		if path == "GET "+cnTasksPath {
			return growthEnvelope(list)
		}
		calls = append(calls, path)
		if path == "POST /activity/growth/tasks/done/claim" && body == "{}" {
			return growthEnvelope(`{"credit":17,"energy":2}`)
		}
		return `{"code":400,"msg":"task not completed"}`
	})
	sa := checkFixtureAuth()
	var result cnGrowthResult
	result.runTasks(sa, cnGrowthRequest{Action: "claim_all"})
	if !slices.Equal(calls, []string{"POST /activity/growth/tasks/done/claim", "POST /activity/growth/tasks/met/claim"}) ||
		!slices.Equal(result.Claimed, []string{"done"}) || result.Credit != 17 || result.Energy != 2 || len(result.Errors) != 1 {
		t.Fatalf("unexpected calls or settlement: %v %+v", calls, result)
	}
	for _, code := range []string{"missing", "not-on-server", "received"} {
		var one cnGrowthResult
		one.runTasks(sa, cnGrowthRequest{Action: "claim", TaskCode: code})
		if one.Skipped != "not_claimable" || len(calls) != 2 {
			t.Fatalf("unverified claim %s: %+v", code, one)
		}
	}
}

func TestCNAcceptBatchesAndRecheck(t *testing.T) {
	for _, auto := range []bool{false, true} {
		t.Run(fmt.Sprintf("claim=%t", auto), func(t *testing.T) {
			tasks := []string{`{"task_code":"first_buddy","task_type":"auto","accept_status":"completed"}`}
			for i := range 22 {
				tasks = append(tasks, fmt.Sprintf(`{"task_code":"t%d","accept_status":"not_accepted"}`, i))
			}
			reads := 0
			var batches []int
			mockCN(t, func(path, body string) string {
				switch path {
				case "GET " + cnTasksPath:
					reads++
					if reads > 1 {
						return growthEnvelope(`{"tasks":[` + tasks[0] + `,{"task_code":"t3","accept_status":"completed"}]}`)
					}
					return growthEnvelope(`{"tasks":[` + strings.Join(tasks, ",") + `]}`)
				case "POST /activity/growth/tasks/first_buddy/claim":
					if !auto || len(batches) > 0 {
						t.Fatal("prerequisite claimed out of order or replayed")
					}
					return growthEnvelope(`{}`)
				case "POST " + cnTasksPath + "/accept":
					var params map[string][]string
					if err := json.Unmarshal([]byte(body), &params); err != nil {
						t.Fatal(err)
					}
					codes := params["task_codes"]
					batches = append(batches, len(codes))
					var items []string
					for _, code := range codes {
						switch code {
						case "t0":
							continue
						case "t1":
							items = append(items, `{"task_code":"t1","status":"denied"}`)
						case "t2":
							items = append(items, `{"task_code":"t2","status":"already_accepted"}`)
						default:
							items = append(items, fmt.Sprintf(`{"task_code":%q,"status":"accepted"}`, code))
						}
					}
					return growthEnvelope(`{"results":[` + strings.Join(items, ",") + `]}`)
				case "POST /activity/growth/tasks/t3/claim":
					return growthEnvelope(`{"credit":5}`)
				default:
					t.Fatalf("unexpected operation %s", path)
					return ""
				}
			})
			var result cnGrowthResult
			result.runTasks(checkFixtureAuth(), cnGrowthRequest{Action: "accept", AutoClaim: auto})
			if !slices.Equal(batches, []int{20, 2}) || len(result.Accepted) != 19 || len(result.Errors) != 2 {
				t.Fatalf("incorrect batch receipts: %v %+v", batches, result)
			}
			if auto && (reads != 2 || !slices.Equal(result.Claimed, []string{"first_buddy", "t3"}) || result.Credit != 5) || !auto && (reads != 1 || len(result.Claimed) != 0) {
				t.Fatalf("auto-claim mismatch: %+v", result)
			}
		})
	}
}

func TestCNClaimRechecksUnderLock(t *testing.T) {
	var claimed atomic.Int32
	mockCN(t, func(path, body string) string {
		switch path {
		case "GET " + cnTasksPath:
			if claimed.Load() > 0 {
				return growthEnvelope(`{"tasks":[]}`)
			}
			return growthEnvelope(`{"tasks":[{"task_code":"once","accept_status":"completed"}]}`)
		case "POST /activity/growth/tasks/once/claim":
			claimed.Add(1)
			return growthEnvelope(`{"credit":8}`)
		default:
			t.Errorf("unexpected write: %s", path)
			return ""
		}
	})
	entry := pluginapi.HostAuthFileEntry{AuthIndex: "cn-1", ID: "test-cn"}
	read := func(index string) (*storedAuth, *hostAuthPhysical, error) {
		return checkFixtureAuth(), &hostAuthPhysical{AuthIndex: index}, nil
	}
	var wg sync.WaitGroup
	var total atomic.Int32
	for range 8 {
		wg.Go(func() {
			r := cnGrowthAccount(cnGrowthRequest{Action: "claim_all"}, entry, read)
			total.Add(int32(r.Credit))
		})
	}
	wg.Wait()
	if claimed.Load() != 1 || total.Load() != 8 {
		t.Fatalf("%d claims, %d credits", claimed.Load(), total.Load())
	}
}
