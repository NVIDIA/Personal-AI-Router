// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"os"
	"reflect"
	"strings"
	"time"
)

const (
	// disableUpdateCheckEnv matches the terminal interface's switch for its own
	// update check, which is inherited by the broker it starts.
	disableUpdateCheckEnv = "NVPAIR_NO_UPDATE_CHECK"

	updateCheckInterval = 6 * time.Hour
	updateRetryInterval = 30 * time.Minute
	updateSweepInterval = time.Minute
	// The first check waits a little, so starting many nodes at once does not
	// send every one of them to the vendor in the same second.
	updateStartupDelay = 30 * time.Second
)

// watchUpdates asks the vendor for each installed engine's newest release on a
// jittered schedule and publishes any change through engine:state-changed. It
// is the only scheduler: clients render the offer in EngineStatus and may ask
// for an immediate check, but never poll. It runs until ctx is cancelled.
func (e *Executor) watchUpdates(ctx context.Context) {
	if strings.TrimSpace(os.Getenv(disableUpdateCheckEnv)) != "" {
		return
	}
	t := time.NewTicker(updateSweepInterval)
	defer t.Stop()
	for {
		e.sweepUpdates(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (e *Executor) sweepUpdates(ctx context.Context) {
	for engine := range engineUpdaters {
		if ctx.Err() != nil {
			return
		}
		// Status refreshes the installed and starting flags the schedule reads.
		status, err := e.Status(engine)
		if err != nil {
			continue // no block for this host
		}
		st, err := e.state(engine)
		if err != nil {
			continue
		}
		now := time.Now()
		st.mu.Lock()
		switch {
		case !st.installed:
			st.clearUpdateCheckLocked()
			st.mu.Unlock()
			continue
		case status.Starting:
			st.mu.Unlock()
			continue
		case st.updateDue.IsZero():
			st.updateDue = now.Add(jitter(updateStartupDelay))
		}
		due := !now.Before(st.updateDue)
		st.mu.Unlock()
		if !due {
			continue
		}
		if _, err := e.CheckEngineUpdate(ctx, engine); err != nil && ctx.Err() == nil {
			slog.Debug("engine update check failed", "engine", engine, "err", err)
		}
	}
}

// jitter spreads d by up to ±10%.
func jitter(d time.Duration) time.Duration {
	return d + time.Duration((rand.Float64()*0.2-0.1)*float64(d))
}

// Publish the result only if it still describes the current installation and check.
func (e *Executor) recordUpdate(engine string, st *engineState, gen, installGen uint64, info *EngineUpdateInfo, checkErr error) {
	st.mu.Lock()
	if st.updateCheckGen != gen || st.installGen != installGen {
		st.mu.Unlock()
		return
	}
	if !st.installed {
		changed := st.update != nil || st.updateCheckFailure != nil
		st.clearUpdateCheckLocked()
		st.mu.Unlock()
		if changed {
			e.emitState(engine)
		}
		return
	}
	now := time.Now()
	if errors.Is(checkErr, errUpdateCheckDeferred) {
		// No release result applies to this installation. Keep its last
		// published status and let the next sweep check again.
		st.updateDue = now
		st.mu.Unlock()
		return
	}
	changed := true
	if checkErr == nil {
		changed = st.updateCheckFailure != nil || !reflect.DeepEqual(st.update, info)
		st.update, st.updateCheckFailure = info, nil
		st.lastUpdateSuccess = now.UnixMilli()
		st.updateDue = now.Add(jitter(updateCheckInterval))
	} else {
		failure := &EngineUpdateCheckFailure{Reason: "check-failed", LastSuccessAt: st.lastUpdateSuccess}
		due := now.Add(jitter(updateRetryInterval))
		var limit *githubRateLimit
		if errors.As(checkErr, &limit) {
			failure.Reason = "github-rate-limit"
			if limit.retryAt.After(now) {
				due = limit.retryAt.Add(time.Duration(rand.Float64() * float64(updateSweepInterval)))
			}
		}
		if strings.TrimSpace(os.Getenv(disableUpdateCheckEnv)) == "" {
			failure.NextRetryAt = due.UnixMilli()
		}
		st.updateCheckFailure, st.updateDue = failure, due
	}
	st.mu.Unlock()
	if changed {
		e.emitState(engine)
	}
}

func (st *engineState) clearUpdateCheckLocked() {
	st.update, st.updateCheckFailure, st.updateDue = nil, nil, time.Time{}
	st.lastUpdateSuccess = 0
	st.updateCheckGen++
	st.installGen++
}

// A replacement installation starts with a fresh schedule and check history.
func retireUpdateOffer(st *engineState) {
	st.mu.Lock()
	st.clearUpdateCheckLocked()
	st.mu.Unlock()
}
