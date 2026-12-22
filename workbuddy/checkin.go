// checkin.go implements daily check-in for CN accounts: the manual
// handleManualCheckin endpoint, the 09:00 / 21:00 auto scheduler, and the
// per-account mutex that prevents duplicate check-ins from racing browser
// tabs. Global accounts are excluded — they use one-shot trial claims instead.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

var (
	schedulerStop chan struct{}
	schedulerMu   sync.Mutex
)

func ensureScheduler() {
	schedulerMu.Lock()
	defer schedulerMu.Unlock()
	if schedulerStop != nil {
		return // already running
	}
	schedulerStop = make(chan struct{})
	go schedulerLoop(schedulerStop)
}

// Note: there is deliberately no stopCheckinScheduler. The plugin shutdown
// export is a no-op (see cliproxyPluginShutdown) because the host invokes it
// during its own runtime teardown, where touching Go sync primitives from the
// plugin's c-shared runtime caused SIGSEGV on every restart.

func nextCheckinTime(now time.Time) time.Time {
	var earliest time.Time
	// Consider checkin, keepalive and Global-daily-reward schedules so the timer
	// wakes up for whichever fires first (e.g. 21:00 checkin vs 22:00 keepalive →
	// 21:00 wins, then the 22:00 tick handles keepalive).
	hours := append([]int{}, checkinHours...)
	hours = append(hours, keepaliveHours...)
	hours = append(hours, dailyBonusHours...)
	for _, h := range hours {
		t := time.Date(now.Year(), now.Month(), now.Day(), h, 0, 0, 0, now.Location())
		if !t.After(now) {
			t = t.Add(24 * time.Hour) // slot already passed today → tomorrow
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	return earliest
}

func schedulerLoop(stop chan struct{}) {
	for {
		next := nextCheckinTime(time.Now())
		timer := time.NewTimer(time.Until(next))
		select {
		case <-stop:
			timer.Stop()
			return
		case <-timer.C:
			now := time.Now()
			// The wake-up timer includes all schedule families. Only run each
			// family inside its own one-hour window; otherwise daily-bonus slots
			// would also trigger CN check-in and lifecycle work.
			if shouldRunCheckinNow(now) {
				runAutoCheckin()
			}
			// Fire keepalive if the current tick falls within its scheduled
			// window (e.g. 22:00 keepalive fires on the 22:00 tick even though
			// the previous checkin tick was 21:00).
			if shouldRunKeepaliveNow(now) && keepaliveEnabled() {
				runTokenKeepalive()
			}
			// Same idea for the Global daily reward. It is idempotent per account
			// per day, so extra slots only cost a heatmap read once the day is lit.
			if shouldRunDailyBonusNow(now) && dailyBonusEnabled() {
				runDailyBonus()
			}
		}
	}
}

// runAutoCheckin is the scheduled lifecycle tick (09:00 / 21:00).
// CN: optional daily check-in, then reconcile (disable exhausted / reenable after credits).
// Global: no auto trial (one-shot claim is manual only); reconcile may delete exhausted auths.
//
// v0.6.31: per-account work runs concurrently (sem=4) — was serial, so N accounts
// meant 3N serial HTTP round-trips on the billing API. Matches the pattern used
// by buildDashboardEx and handleManualCheckin.
func runAutoCheckin() {
	checkinAutoMu.RLock()
	doCheckin := checkinAuto
	checkinAutoMu.RUnlock()
	// Lifecycle may still run when check-in is off (credit gate).
	if !doCheckin && !lifecycleEnabled() {
		return
	}
	files, err := hostAuthList()
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for _, f := range files {
		f := f
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			processAutoCheckinAccount(f, doCheckin)
		}()
	}
	wg.Wait()
}

// processAutoCheckinAccount handles one account's scheduled tick. Extracted so
// runAutoCheckin can fan out per-account work without duplicating logic.
func processAutoCheckinAccount(f pluginapi.HostAuthFileEntry, doCheckin bool) {
	// A-24: only fetch sa when needed (checkin). For lifecycle-only paths,
	// let reconcileOneAccount do the single hostAuthGetBundle internally.
	if doCheckin {
		// Serialize the account read and check-in sequence with manual check-in,
		// token refresh, and lifecycle writes. Release before reconcile because
		// lifecycle mutation helpers acquire the same per-account lock.
		unlock := lockAuthMutation(f.AuthIndex, f.ID)
		var loaded bool
		func() {
			defer unlock()
			sa, err := hostAuthGet(f.AuthIndex)
			if err != nil || sa.manualDisabled {
				return
			}
			loaded = true
			if isGlobalDomain(sa.Auth.Domain) {
				// Global: never check-in or auto-claim trial. Lifecycle only.
				// Invalidate cache (copy entry, set credits=nil, keep plan/checkin).
				if v, ok := accountCache.Load(f.ID); ok {
					if e, ok2 := v.(*accountCacheEntry); ok2 {
						fresh := *e
						fresh.credits = nil
						fresh.fetched = time.Now()
						accountCache.Store(f.ID, &fresh)
					}
				}
				return
			}
			// CN: daily check-in when enabled.
			ci, err := fetchCheckinStatus(sa)
			switch {
			case err != nil:
				fmt.Fprintf(os.Stderr, "[workbuddy] checkin: auth=%s status=failed detail=%s\n",
					traceSafeID(f.AuthIndex), truncateRedacted(err.Error(), 160))
			case ci == nil || !ci.Active:
				fmt.Fprintf(os.Stderr, "[workbuddy] checkin: auth=%s status=inactive\n", traceSafeID(f.AuthIndex))
			case ci.TodayCheckedIn:
				fmt.Fprintf(os.Stderr, "[workbuddy] checkin: auth=%s status=already streak=%d\n",
					traceSafeID(f.AuthIndex), ci.StreakDays)
			}
			if err == nil && ci != nil && ci.Active && !ci.TodayCheckedIn {
				if _, callErr := performCheckinCall(sa); callErr == nil {
					// Refresh once after a successful checkin call so cache reflects
					// the post-call state. If the status call fails keep the pre-call
					// snapshot rather than dropping it.
					if ci2, _ := fetchCheckinStatus(sa); ci2 != nil {
						ci = ci2
					}
					// Check-in grants credits; refresh the cache immediately.
					if cr2, crErr := fetchUserResource(sa); crErr == nil && cr2 != nil {
						if v, ok := accountCache.Load(f.ID); ok {
							if prev, ok2 := v.(*accountCacheEntry); ok2 {
								fresh := *prev
								fresh.credits = cr2
								fresh.fetched = time.Now()
								accountCache.Store(f.ID, &fresh)
							}
						}
					}
					fmt.Fprintf(os.Stderr, "[workbuddy] checkin: auth=%s status=checked credit=%d streak=%d\n",
						traceSafeID(f.AuthIndex), ci.DailyCredit, ci.StreakDays)
				} else {
					fmt.Fprintf(os.Stderr, "[workbuddy] checkin: auth=%s status=failed detail=%s\n",
						traceSafeID(f.AuthIndex), truncateRedacted(callErr.Error(), 160))
				}
			}
			// Refresh cache with latest checkin status (merge, don't wipe credits/plan).
			if ci != nil {
				var prev *accountCacheEntry
				if v, ok := accountCache.Load(f.ID); ok {
					prev, _ = v.(*accountCacheEntry)
				}
				entry := &accountCacheEntry{checkin: ci, fetched: time.Now()}
				if prev != nil {
					entry.credits = prev.credits
					entry.plan = prev.plan
					entry.daily = prev.daily // keep the growth-day state
				}
				accountCache.Store(f.ID, entry)
			}
		}()
		if loaded && lifecycleEnabled() {
			_, _ = reconcileOneAccount(f.AuthIndex, f.ID, true)
		}
		return
	}
	// Lifecycle-only (checkin off): reconcile handles its own get.
	if lifecycleEnabled() {
		_, _ = reconcileOneAccount(f.AuthIndex, f.ID, true)
	}
}

// handleManualCheckin serves POST /checkin.
//
// Single-account mode (body.auth_index set): runs checkinOneAccount directly —
// one hostAuthGet + at most two upstream calls (status, then check-in). The
// old three-phase classify/execute/summarize pipeline ran the same framework
// for one account as for thirty (4 RPC + 5 HTTP + lock-held re-reads), which
// routinely blew past the 30s management API timeout: the check-in succeeded
// upstream but the response never reached the panel.
//
// Batch mode (empty auth_index): fans out checkinOneAccount per account
// (sem=4), preserving input order and the {results, summary} response shape
// the panel depends on.
func handleManualCheckin(req pluginapi.ManagementRequest) map[string]any {
	var body struct {
		AuthIndex string `json:"auth_index"`
	}
	_ = json.Unmarshal(req.Body, &body)
	authIndex := strings.TrimSpace(body.AuthIndex)
	single := authIndex != ""

	files, err := hostAuthList()
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	var targets []pluginapi.HostAuthFileEntry
	for _, f := range files {
		if !single || f.AuthIndex == authIndex {
			targets = append(targets, f)
		}
	}
	if len(targets) == 0 {
		return map[string]any{"error": "no matching account"}
	}

	results := make([]map[string]any, len(targets))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, f := range targets {
		wg.Add(1)
		go func(i int, f pluginapi.HostAuthFileEntry) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = checkinOneAccount(f)
		}(i, f)
	}
	wg.Wait()

	fmt.Fprintf(os.Stderr, "[workbuddy] checkin: done accounts=%d\n", len(targets))

	// Summary counters (field names are a panel contract — panel.html
	// checkinAll reads success/already/fail/skipped_global/eligible).
	successN, failN, alreadyN, globalN, eligibleN := 0, 0, 0, 0, 0
	for _, out := range results {
		if out == nil {
			continue
		}
		if out["error"] != nil {
			failN++
			continue
		}
		reason, _ := out["reason"].(string)
		switch reason {
		case "disabled":
			continue
		case "already":
			alreadyN++
			continue
		case "global":
			globalN++
			continue
		}
		eligibleN++
		if out["success"] == true {
			successN++
		} else {
			failN++
		}
	}
	return map[string]any{
		"results": results,
		"summary": map[string]any{
			"total":          len(targets),
			"eligible":       eligibleN,
			"success":        successN,
			"already":        alreadyN,
			"skipped_global": globalN,
			"fail":           failN,
			"attempted":      eligibleN,
		},
	}
}

// checkinOneAccount performs the daily check-in for one account with the
// minimum number of round-trips:
//
//	hostAuthGet ×1 (RPC) → domain gate → fetchCheckinStatus ×1 (failure
//	tolerated, upstream is idempotent) → performCheckinCall ×1.
//
// No lock-held re-reads, no lifecycle reconcile (that is the scheduled
// runAutoCheckin path's job), no redundant status refetches. Cache updates
// merge into the previous entry so credits/plan survive.
func checkinOneAccount(f pluginapi.HostAuthFileEntry) map[string]any {
	out := map[string]any{"auth_index": f.AuthIndex}
	// Every exit path is logged, including the early "already checked in" one.
	defer func() { logCheckinOutcome(f.AuthIndex, out) }()
	unlock := lockAuthMutation(f.AuthIndex, f.ID)
	defer unlock()

	sa, err := hostAuthGet(f.AuthIndex)
	if err != nil {
		out["error"] = err.Error()
		return out
	}
	return checkinLocked(f, sa, out)
}

// checkinLocked reuses the caller's account lock and credential snapshot.
func checkinLocked(f pluginapi.HostAuthFileEntry, sa *storedAuth, out map[string]any) map[string]any {
	out["nickname"] = sa.Account.Nickname
	if sa.manualDisabled {
		out["skipped"], out["reason"], out["message"] = true, "disabled", "account manually disabled"
		return out
	}

	if isGlobalDomain(sa.Auth.Domain) {
		out["success"] = false
		out["skipped"] = true
		out["reason"] = "global"
		out["message"] = "国际版账号不支持签到，请使用领取专家加油包"
		return out
	}

	// Status probe: a failure here is NOT fatal — the check-in call below is
	// idempotent upstream and its business message tells us "already" anyway.
	ci, ciErr := fetchCheckinStatus(sa)
	if ciErr == nil && ci != nil && ci.TodayCheckedIn {
		mergeCheckinCache(f.ID, ci)
		out["success"] = true
		out["skipped"] = true
		out["reason"] = "already"
		out["message"] = "already checked in today"
		out["streak_days"] = ci.StreakDays
		out["daily_credit"] = ci.DailyCredit
		return out
	}

	res, err := performCheckinCall(sa)
	if err != nil {
		out["error"] = err.Error()
		out["success"] = false
		return out
	}
	for k, v := range res {
		out[k] = v
	}
	// Business soft-fail ("already checked in" family) → done, not failure.
	if msg, _ := out["message"].(string); msg != "" && out["success"] == false {
		low := strings.ToLower(msg)
		if strings.Contains(low, "already") || strings.Contains(msg, "已签") || strings.Contains(msg, "今日") {
			out["success"] = true
			out["skipped"] = true
			out["reason"] = "already"
		}
	}
	if _, ok := out["success"]; !ok {
		out["success"] = true
	}

	// Post-call cache refresh: one extra status fetch at most; on failure
	// write a TodayCheckedIn placeholder rather than leaving the panel stale.
	if ci2, err2 := fetchCheckinStatus(sa); err2 == nil && ci2 != nil {
		mergeCheckinCache(f.ID, ci2)
	} else {
		mergeCheckinCache(f.ID, &checkinSummary{TodayCheckedIn: true})
	}
	return out
}

// logCheckinOutcome emits one line per account for both the scheduled and the
// manual path, so a check-in can be verified from `docker logs` instead of being
// inferred from credits.
func logCheckinOutcome(authIndex string, out map[string]any) {
	if out == nil {
		return
	}
	status := "checked"
	switch {
	case out["error"] != nil:
		status = "failed"
	case out["reason"] == "global":
		status = "unsupported" // Global has no check-in; it uses the growth report
	case out["reason"] == "already" || out["skipped"] == true:
		status = "already"
	}
	detail := ""
	if msg, _ := out["message"].(string); msg != "" && status != "checked" {
		detail = " detail=" + truncateRedacted(msg, 120)
	}
	streak := int64(0)
	if v, ok := out["streak_days"].(int64); ok {
		streak = v
	} else if v, ok := out["streak_days"].(int); ok {
		streak = int64(v)
	}
	fmt.Fprintf(os.Stderr, "[workbuddy] checkin: auth=%s status=%s streak=%d%s\n",
		traceSafeID(authIndex), status, streak, detail)
}

// mergeCheckinCache stores the latest check-in snapshot while preserving the
// credits/plan fields of any previous cache entry (merge, not replace).
func mergeCheckinCache(authID string, ci *checkinSummary) {
	var prev *accountCacheEntry
	if v, ok := accountCache.Load(authID); ok {
		prev, _ = v.(*accountCacheEntry)
	}
	entry := &accountCacheEntry{checkin: ci, fetched: time.Now()}
	if prev != nil {
		entry.credits = prev.credits
		entry.plan = prev.plan
	}
	accountCache.Store(authID, entry)
}

// pruneCheckinLocks removes idle lock entries for accounts no longer known to
// the host. The registry itself keeps entries that are held or awaited, so a
// prune cannot create a second mutex for an account currently in use.
func pruneCheckinLocks() {
	files, err := hostAuthList()
	if err != nil {
		return
	}
	live := make(map[string]struct{}, len(files)*2)
	for _, f := range files {
		live[f.ID] = struct{}{}
		live[f.AuthIndex] = struct{}{}
		live[f.Name] = struct{}{}
		if uid := authUIDFromFilename(f.Name); uid != "" {
			live[uid] = struct{}{}
		}
	}
	pruneAuthMutationLocks(live)
}
