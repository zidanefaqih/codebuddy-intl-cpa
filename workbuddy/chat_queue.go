package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"
)

const (
	chatQueueCapacity = 16 // waiting requests per realm, excluding active attempts
	maxChatQueueWait  = 30 * time.Second
)

// Protected by chatGateMu alongside slot releases. Only the head of each
// queue is notified. New requests can still use an immediately eligible slot.
var chatWaiters = map[string][]chan struct{}{}

func notifyChatWaiterLocked(realm string) {
	if waiters := chatWaiters[realm]; len(waiters) > 0 {
		select {
		case waiters[0] <- struct{}{}:
		default:
		}
	}
}

// chatAdmission walks the existing ordered failover candidates. Only the first
// attempt can wait, so an upstream failure never puts a request back in line.
type chatAdmission struct {
	candidates  []*failoverCandidate
	next        int
	busy        bool
	queueable   bool
	tierModel   string
	tierBlocked bool
}

func (a *chatAdmission) tryNext(ctx context.Context, waiting bool) (*failoverCandidate, func(), error) {
	for a.next < len(a.candidates) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		cand := a.candidates[a.next]
		a.next++
		if blocked, model := candidateProOnlyBlocked(cand); blocked {
			a.tierBlocked, a.tierModel = true, model
			continue
		}
		// A request waits for local capacity, never for a cooldown probe.
		if waiting && cand.RecoveryProbe && candidateOnCooldown(cand) {
			continue
		}
		release, err := admitCandidateAttempt(ctx, cand)
		if errors.Is(err, errAccountBusy) {
			a.busy = true
			a.queueable = a.queueable || !candidateOnCooldown(cand)
			continue
		}
		if err != nil || release != nil {
			return cand, release, err
		}
	}
	return nil, nil, nil
}

func (a *chatAdmission) acquire(ctx context.Context) (*failoverCandidate, func(), error) {
	first := a.next == 0
	cand, release, err := a.tryNext(ctx, false)
	if !first || err != nil || release != nil || !a.queueable {
		return cand, release, err
	}
	// Both failover pool builders supply candidates from a single realm.
	realm := accountRegion(a.candidates[0].Auth)
	return a.wait(ctx, realm)
}

func (a *chatAdmission) wait(ctx context.Context, realm string) (*failoverCandidate, func(), error) {
	ready := make(chan struct{}, 1)

	chatGateMu.Lock()
	timeout := chatQueueWaitLocked()
	if timeout == 0 {
		chatGateMu.Unlock()
		return nil, nil, nil
	}
	stopped := chatQueueStopped
	if len(chatWaiters[realm]) >= chatQueueCapacity {
		chatGateMu.Unlock()
		return nil, nil, &upstreamStatusError{status: http.StatusTooManyRequests, body: "workbuddy chat queue is full; retry later"}
	}
	chatWaiters[realm] = append(chatWaiters[realm], ready)
	// Recheck as soon as we become head, including when a slot was released
	// between the first admission pass and our registration.
	if len(chatWaiters[realm]) == 1 {
		notifyChatWaiterLocked(realm)
	}
	chatGateMu.Unlock()

	defer func() {
		chatGateMu.Lock()
		defer chatGateMu.Unlock()
		waiters := chatWaiters[realm]
		for i, waiter := range waiters {
			if waiter == ready {
				waiters = slices.Delete(waiters, i, i+1)
				if len(waiters) == 0 {
					delete(chatWaiters, realm)
				} else {
					chatWaiters[realm] = waiters
					if i == 0 {
						notifyChatWaiterLocked(realm)
					}
				}
				break
			}
		}
	}()

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		select {
		case <-stopped:
			return nil, nil, chatQueueDisabledError()
		case <-ready:
			a.next, a.busy, a.queueable = 0, false, false
			cand, release, err := a.tryNext(waitCtx, true)
			select {
			case <-stopped:
				if release != nil {
					release()
				}
				return nil, nil, chatQueueDisabledError()
			default:
			}
			if waitCtx.Err() == nil {
				if release != nil || err != nil || !a.queueable {
					return cand, release, err
				}
				continue
			}
			if release != nil {
				release()
			}
		case <-waitCtx.Done():
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		return nil, nil, &upstreamStatusError{status: http.StatusTooManyRequests, body: "workbuddy chat queue wait timed out; retry later"}
	}
}

func chatQueueDisabledError() error {
	return &upstreamStatusError{status: http.StatusTooManyRequests, body: "workbuddy chat queue was disabled; retry later"}
}
