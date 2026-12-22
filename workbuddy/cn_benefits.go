package main

import (
	"errors"
	"strings"
	"sync"
	"time"
)

const (
	cnStreakPath  = "/activity/growth/streak"
	cnTravelPath  = "/activity/growth/buddy/travel/"
	cnLotteryPath = "/activity/growth/lottery/"
	cnBuddyPath   = "/v2/activity/growth/buddy/"
)

type cnBalance struct {
	Balance *int `json:"balance"`
}

type cnStreak struct {
	Streak struct {
		Days *int `json:"days"`
	} `json:"streak"`
	Cards      cnBalance `json:"makeup_cards"`
	Redemption struct {
		Tiers []struct {
			Tier string `json:"tier"`
		} `json:"tiers"`
		Week string `json:"tier_7d_status"`
		Two  string `json:"tier_14d_status"`
		Four string `json:"tier_28d_status"`
	} `json:"redemption_status"`
}

type cnLottery struct {
	Chances *int `json:"chances"`
}

type cnQuota struct {
	Affordable *int `json:"affordable"`
	MaxOpen    *int `json:"max_open_count"`
}

type cnTravel struct {
	State        string `json:"state"`
	LimitReached bool   `json:"daily_limit_reached"`
	RewardCredit int    `json:"reward_credit"`
}

type cnSnapshot struct {
	Tasks     []cnTask        `json:"tasks"`
	Energy    *cnBalance      `json:"energy,omitempty"`
	Streak    *cnStreak       `json:"streak,omitempty"`
	Lottery   *cnLottery      `json:"lottery,omitempty"`
	Travel    *cnTravel       `json:"travel,omitempty"`
	Quota     *cnQuota        `json:"quota,omitempty"`
	Checkin   *checkinSummary `json:"checkin,omitempty"`
	Credits   *creditsSummary `json:"credits,omitempty"`
	Exhausted bool            `json:"exhausted"`
}

// Keep independent reads in parallel. A failed source stays unknown; it must
// not turn into a zero balance or hide the rest of the account's results.
func (r *cnGrowthResult) loadSnapshot(sa *storedAuth, id string, refresh bool) {
	s := &cnSnapshot{}
	r.Snapshot = s
	var wg sync.WaitGroup
	var taskErr error
	var billingErrs []string
	wg.Go(func() { s.Tasks, taskErr = fetchCNTasks(sa) })
	wg.Go(func() { _, s.Checkin, s.Credits, billingErrs = cachedAccountDetails(id, sa, refresh) })
	reads := []struct {
		path string
		out  any
		err  error
	}{
		{"/v2/activity/growth/energy", &s.Energy, nil},
		{cnStreakPath, &s.Streak, nil},
		{cnLotteryPath + "summary", &s.Lottery, nil},
		{cnTravelPath + "status", &s.Travel, nil},
		{cnBuddyPath + "quota", &s.Quota, nil},
	}
	for i := range reads {
		q := &reads[i]
		wg.Go(func() { q.err = cnGrowthCall(sa, q.path, nil, q.out) })
	}
	wg.Wait()
	s.Exhausted = isCreditsExhausted(s.Credits)
	if taskErr != nil {
		r.fail("tasks", taskErr)
	}
	for _, q := range reads {
		if q.err != nil {
			r.fail(q.path, q.err)
		}
	}
	for _, msg := range billingErrs {
		r.fail("billing", errors.New(msg))
	}
}

func (r *cnGrowthResult) runBenefit(sa *storedAuth, action string) error {
	switch action {
	case "travel":
		return r.travel(sa)
	case "redeem", "makeup":
		var st cnStreak
		if err := cnGrowthCall(sa, cnStreakPath, nil, &st); err != nil {
			return err
		}
		if action == "redeem" {
			r.redeem(sa, &st)
			return nil
		}
		if st.Cards.Balance == nil || *st.Cards.Balance < 1 {
			r.Skipped = "no_cards"
			return nil
		}
		return r.makeup(sa)
	case "draw":
		var lot cnLottery
		if err := cnGrowthCall(sa, cnLotteryPath+"summary", nil, &lot); err != nil {
			return err
		}
		if lot.Chances == nil || *lot.Chances < 1 {
			r.Skipped = "no_chances"
			return nil
		}
		var prize struct {
			Name   string `json:"name"`
			Credit int    `json:"credit"`
			Energy int    `json:"energy"`
		}
		if err := cnGrowthCall(sa, cnLotteryPath+"draw", map[string]string{"client_token": growthClientToken()}, &prize); err != nil {
			return err
		}
		r.Done, r.Detail = "draw", prize.Name
		r.Credit, r.Energy = prize.Credit, prize.Energy
	case "open":
		var q cnQuota
		if err := cnGrowthCall(sa, cnBuddyPath+"quota", nil, &q); err != nil {
			return err
		}
		if q.Affordable == nil || *q.Affordable < 1 || q.MaxOpen == nil || *q.MaxOpen < 1 {
			r.Skipped = "no_quota"
			return nil
		}
		var box struct {
			Name    string `json:"name"`
			Buddy   any    `json:"buddy"`
			Buddies []any  `json:"buddies"`
		}
		body := map[string]any{"count": 1, "client_token": growthClientToken()}
		if err := cnGrowthCall(sa, cnBuddyPath+"open", body, &box); err != nil {
			return err
		}
		r.Done, r.Detail = "open", box.Name
		if box.Buddy == nil && len(box.Buddies) > 0 {
			box.Buddy = box.Buddies[0]
		}
		switch b := box.Buddy.(type) {
		case string:
			r.Detail = b
		case map[string]any:
			if name, ok := b["name"].(string); ok {
				r.Detail = name
			}
		}
	}
	return nil
}

func (r *cnGrowthResult) travel(sa *storedAuth) error {
	var status cnTravel
	if err := cnGrowthCall(sa, cnTravelPath+"status", nil, &status); err != nil {
		return err
	}
	switch status.State {
	case "arrived":
		var reward cnTravel
		if err := cnGrowthCall(sa, cnTravelPath+"claim", struct{}{}, &reward); err != nil {
			return err
		}
		r.Done, r.Credit = "returned", reward.RewardCredit
	case "idle":
		if status.LimitReached {
			r.Skipped = "daily_limit"
			return nil
		}
		var cfg struct {
			Locations []struct {
				ID int `json:"id"`
			} `json:"locations"`
		}
		if err := cnGrowthCall(sa, cnTravelPath+"config", nil, &cfg); err != nil {
			return err
		}
		if len(cfg.Locations) == 0 || cfg.Locations[0].ID <= 0 {
			return errors.New("missing travel destination")
		}
		var trip struct {
			Location struct {
				Name string `json:"name"`
			} `json:"location"`
		}
		body := map[string]int{"location_id": cfg.Locations[0].ID}
		if err := cnGrowthCall(sa, cnTravelPath+"depart", body, &trip); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "no active buddy") {
				r.Skipped = "need_buddy"
				return nil
			}
			return err
		}
		r.Done, r.Detail = "departed", trip.Location.Name
	case "traveling":
		r.Skipped = "traveling"
	default:
		r.Skipped = "unknown"
	}
	return nil
}

func (r *cnGrowthResult) redeem(sa *storedAuth, st *cnStreak) {
	red := &st.Redemption
	for _, level := range []struct {
		tier   string
		days   int
		status string
	}{{"7d", 7, red.Week}, {"14d", 14, red.Two}, {"28d", 28, red.Four}} {
		if st.Streak.Days == nil || *st.Streak.Days < level.days {
			continue
		}
		switch level.status {
		case "available", "claimable", "redeemable", "unlocked", "ready":
		default:
			continue
		}
		for _, offer := range red.Tiers {
			if offer.Tier != level.tier {
				continue
			}
			body := map[string]string{"tier": offer.Tier, "client_token": growthClientToken()}
			if err := cnGrowthCall(sa, "/activity/growth/redeem", body, nil); err != nil {
				r.fail(offer.Tier, err)
			} else {
				r.Redeemed = append(r.Redeemed, offer.Tier)
			}
			break
		}
	}
}

// Like fetchGrowthToday, use the last heatmap cell as the server's day.
// A missing day or a missing score is not proof of a missed check-in.
func (r *cnGrowthResult) makeup(sa *storedAuth) error {
	var hm struct {
		Cells []struct {
			Date  string `json:"date"`
			Score *int   `json:"score"`
		} `json:"cells"`
	}
	if err := cnGrowthCall(sa, growthHeatmapPath, nil, &hm); err != nil {
		return err
	}
	n := len(hm.Cells)
	if n < 2 {
		return errors.New("missing heatmap days")
	}
	today, err := time.Parse(time.DateOnly, hm.Cells[n-1].Date)
	yesterday := hm.Cells[n-2]
	if err != nil || yesterday.Date != today.AddDate(0, 0, -1).Format(time.DateOnly) || yesterday.Score == nil {
		return errors.New("invalid heatmap days")
	}
	if *yesterday.Score != 0 {
		r.Skipped = "no_gap"
		return nil
	}
	body := map[string]string{"target_date": yesterday.Date}
	if err := cnGrowthCall(sa, "/activity/growth/makeup-cards/use", body, nil); err != nil {
		return err
	}
	r.Done, r.Detail = "makeup", yesterday.Date
	return nil
}
