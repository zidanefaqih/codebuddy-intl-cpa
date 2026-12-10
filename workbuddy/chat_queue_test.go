package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func holdChatSlot(t *testing.T, cand *failoverCandidate) func() {
	t.Helper()
	release, err := admitCandidateAttempt(t.Context(), cand)
	if err != nil || release == nil {
		t.Fatalf("reserve chat slot: %v", err)
	}
	t.Cleanup(release)
	return release
}

func awaitChatQueue(t *testing.T, cand *failoverCandidate, want int) {
	t.Helper()
	realm := accountRegion(cand.Auth)
	deadline := time.Now().Add(3 * time.Second)
	for {
		chatGateMu.Lock()
		got := len(chatWaiters[realm])
		chatGateMu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue length = %d, want %d", got, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func awaitChatResult(t *testing.T, done <-chan failoverResult) failoverResult {
	t.Helper()
	select {
	case res := <-done:
		return res
	case <-time.After(3 * time.Second):
		t.Fatal("chat admission did not return")
		return failoverResult{}
	}
}

func TestChatQueueWaitsForStreamCompletion(t *testing.T) {
	t.Setenv("WB_CHAT_QUEUE_WAIT", "5s")
	cands := exhaustedCandidates(t)
	cand := cands[0]
	unblock := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, streamDone := make(chan struct{}), make(chan failoverResult, 1)
	go func() {
		streamDone <- runStreamFailover(cands[:1], func(*failoverCandidate) (bool, int, error) {
			close(started)
			select {
			case <-unblock:
			case <-ctx.Done():
			}
			return true, http.StatusOK, nil
		}, ctx)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not acquire a slot")
	}
	holdChatSlot(t, cand)

	// A free peer should be preferred to waiting.
	peer := runFailover(cands, func(*failoverCandidate) (attemptOutcome, int, string, error) {
		return outcomeSuccess, 0, "", nil
	})
	if peer.AuthID != cands[1].AuthID {
		t.Fatalf("did not use free peer: %+v", peer)
	}
	done := make(chan failoverResult, 1)
	go func() {
		done <- runFailover(cands[:1], func(*failoverCandidate) (attemptOutcome, int, string, error) {
			return outcomeSuccess, 0, "", nil
		}, ctx)
	}()
	awaitChatQueue(t, cand, 1)
	select {
	case res := <-done:
		t.Fatalf("queued chat ran before the stream completed: %+v", res)
	default:
	}
	close(unblock)
	if res := awaitChatResult(t, streamDone); res.Err != nil {
		t.Fatal(res.Err)
	}
	if res := awaitChatResult(t, done); res.Err != nil || res.AuthID != cand.AuthID {
		t.Fatalf("waiter did not acquire the released slot: %+v", res)
	}
	awaitChatQueue(t, cand, 0)
}

func TestChatQueueDeadlineAndDefault(t *testing.T) {
	cands := exhaustedCandidates(t)[:1]
	holdChatSlot(t, cands[0])
	holdChatSlot(t, cands[0])
	for _, tc := range []struct{ config, body string }{
		{"", "accounts are busy"},
		{"31s", "accounts are busy"},
		{"15ms", "queue wait timed out"},
	} {
		t.Setenv("WB_CHAT_QUEUE_WAIT", tc.config)
		res := runFailover(cands, func(*failoverCandidate) (attemptOutcome, int, string, error) {
			t.Fatal("unexpected upstream attempt")
			return outcomeSuccess, 0, "", nil
		}, t.Context())
		if res.Status != http.StatusTooManyRequests || !strings.Contains(res.Body, tc.body) {
			t.Fatalf("wait=%q: %+v", tc.config, res)
		}
		awaitChatQueue(t, cands[0], 0)
	}
}

func TestChatQueueCapacityAndCancellation(t *testing.T) {
	t.Setenv("WB_CHAT_QUEUE_WAIT", "5s")
	cands := exhaustedCandidates(t)[:1]
	holdChatSlot(t, cands[0])
	holdChatSlot(t, cands[0])
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	unexpected := errors.New("unexpected upstream attempt")
	attempt := func(*failoverCandidate) (attemptOutcome, int, string, error) {
		return outcomeStop, 0, "", unexpected
	}
	done := make(chan failoverResult, chatQueueCapacity)
	for range chatQueueCapacity {
		go func() { done <- runFailover(cands, attempt, ctx) }()
	}
	awaitChatQueue(t, cands[0], chatQueueCapacity)
	full := runFailover(cands, attempt, t.Context())
	if full.Status != http.StatusTooManyRequests || !strings.Contains(full.Body, "queue is full") {
		t.Fatalf("expected local queue overflow: %+v", full)
	}
	cancel()
	for range chatQueueCapacity {
		if res := awaitChatResult(t, done); !errors.Is(res.Err, context.Canceled) || len(res.Tried) != 0 {
			t.Fatalf("cancelled request was not discarded: %+v", res)
		}
	}
	awaitChatQueue(t, cands[0], 0)
}

func TestChatQueueRechecksQuarantineBeforeDispatch(t *testing.T) {
	t.Setenv("WB_CHAT_QUEUE_WAIT", "5s")
	cands := exhaustedCandidates(t)[:1]
	cand := cands[0]
	release := holdChatSlot(t, cand)
	holdChatSlot(t, cand)
	done := make(chan failoverResult, 1)
	go func() {
		done <- runFailover(cands, func(*failoverCandidate) (attemptOutcome, int, string, error) {
			return outcomeSuccess, 0, "", nil
		}, t.Context())
	}()
	awaitChatQueue(t, cand, 1)
	markCandidateUnavailable(cand, outcomeAccountExhausted, "")
	release()
	res := awaitChatResult(t, done)
	if res.Status != http.StatusTooManyRequests || len(res.Tried) != 0 || strings.Contains(res.Body, "queue wait timed out") {
		t.Fatalf("quarantined account should promptly leave the queue: %+v", res)
	}
	awaitChatQueue(t, cand, 0)
}

func TestChatQueueWakesWaitersInOrder(t *testing.T) {
	t.Setenv("WB_CHAT_QUEUE_WAIT", "5s")
	cands := exhaustedCandidates(t)[:1]
	cand := cands[0]
	release := holdChatSlot(t, cand)
	holdChatSlot(t, cand)
	unblock := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, headDone, tailDone := make(chan struct{}), make(chan failoverResult, 1), make(chan failoverResult, 1)
	go func() {
		headDone <- runStreamFailover(cands, func(*failoverCandidate) (bool, int, error) {
			close(started)
			select {
			case <-unblock:
			case <-ctx.Done():
			}
			return true, http.StatusOK, nil
		}, ctx)
	}()
	awaitChatQueue(t, cand, 1)
	go func() {
		tailDone <- runFailover(cands, func(*failoverCandidate) (attemptOutcome, int, string, error) {
			return outcomeSuccess, 0, "", nil
		}, ctx)
	}()
	awaitChatQueue(t, cand, 2)
	release()
	select {
	case <-started:
	case res := <-tailDone:
		t.Fatalf("tail dispatched before head: %+v", res)
	case <-time.After(3 * time.Second):
		t.Fatal("head did not acquire the released slot")
	}
	close(unblock)
	for _, done := range []chan failoverResult{headDone, tailDone} {
		if res := awaitChatResult(t, done); res.Err != nil || res.AuthID != cand.AuthID {
			t.Fatalf("unexpected queued result: %+v", res)
		}
	}
	awaitChatQueue(t, cand, 0)
}
