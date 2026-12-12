// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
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
		case !status.Installed:
			st.update, st.updateDue = nil, time.Time{}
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
		next := updateCheckInterval
		st.mu.Lock()
		gen := st.installGen
		st.mu.Unlock()
		if _, err := e.CheckEngineUpdate(ctx, engine); err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Debug("engine update check failed", "engine", engine, "err", err)
			next = updateRetryInterval
		}
		st.mu.Lock()
		if st.installGen == gen {
			st.updateDue = time.Now().Add(jitter(next))
		}
		st.mu.Unlock()
	}
}

// jitter spreads d by up to ±10%.
func jitter(d time.Duration) time.Duration {
	return d + time.Duration((rand.Float64()*0.2-0.1)*float64(d))
}

// recordUpdate stores an engine's latest offer and tells clients when it differs.
// A result measured against an installation that has since been replaced is dropped.
func (e *Executor) recordUpdate(engine string, st *engineState, gen uint64, info *EngineUpdateInfo) {
	st.mu.Lock()
	if st.installGen != gen {
		st.mu.Unlock()
		return
	}
	changed := !reflect.DeepEqual(st.update, info)
	st.update = info
	st.mu.Unlock()
	if changed {
		e.emitState(engine)
	}
}

// retireUpdateOffer forgets the offer and its schedule when an install,
// uninstall or update replaces the installation it was measured against. The
// watcher then checks the replacement afresh.
func retireUpdateOffer(st *engineState) {
	st.mu.Lock()
	st.update, st.updateDue = nil, time.Time{}
	st.installGen++
	st.mu.Unlock()
}
