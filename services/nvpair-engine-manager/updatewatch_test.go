// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stateChanges struct {
	mu     sync.Mutex
	states []EngineStatus
}

func (c *stateChanges) record(method string, params any) {
	if status, ok := params.(EngineStatus); ok && method == "engine:state-changed" {
		c.mu.Lock()
		c.states = append(c.states, status)
		c.mu.Unlock()
	}
}

func (c *stateChanges) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.states)
}

func dueNow(t *testing.T, e *Executor, engine string) {
	t.Helper()
	st, err := e.state(engine)
	require.NoError(t, err)
	st.mu.Lock()
	st.updateDue = time.Now().Add(-time.Second)
	st.mu.Unlock()
}

func TestUpdateWatcher_PublishesAnOfferOnceAndReschedulesTheNextCheck(t *testing.T) {
	e, _ := ollamaUpdateFixture(t, "1.1.0", false)
	changes := &stateChanges{}
	e.emit = changes.record
	dueNow(t, e, "ollama")

	e.sweepUpdates(t.Context())

	status, err := e.Status("ollama")
	require.NoError(t, err)
	require.NotNil(t, status.Update)
	assert.Equal(t, "1.1.0", status.Update.LatestVersion)
	assert.Equal(t, 1, changes.count())
	st, err := e.state("ollama")
	require.NoError(t, err)
	st.mu.Lock()
	next := time.Until(st.updateDue)
	st.mu.Unlock()
	assert.Greater(t, next, 5*time.Hour, "a successful check waits about six hours")

	dueNow(t, e, "ollama")
	e.sweepUpdates(t.Context())
	assert.Equal(t, 1, changes.count(), "an unchanged offer is not pushed again")
}

func TestUpdateWatcher_SchedulesAFirstCheckInsteadOfRunningItAtOnce(t *testing.T) {
	e, _ := ollamaUpdateFixture(t, "1.1.0", false)

	e.sweepUpdates(t.Context())

	status, err := e.Status("ollama")
	require.NoError(t, err)
	assert.Nil(t, status.Update, "the first check waits out the startup delay")
	st, err := e.state("ollama")
	require.NoError(t, err)
	st.mu.Lock()
	defer st.mu.Unlock()
	assert.False(t, st.updateDue.IsZero())
}

func TestUpdateWatcher_DropsTheOfferWhenTheUpdateIsApplied(t *testing.T) {
	e, _ := ollamaUpdateFixture(t, "1.1.0", false)
	dueNow(t, e, "ollama")
	e.sweepUpdates(t.Context())
	status, err := e.Status("ollama")
	require.NoError(t, err)
	require.NotNil(t, status.Update)

	require.NoError(t, e.UpdateEngine(t.Context(), "ollama"))

	status, err = e.Status("ollama")
	require.NoError(t, err)
	assert.Nil(t, status.Update)
}

func TestExplicitCheck_UpdatesTheOfferClientsSee(t *testing.T) {
	e, _ := ollamaUpdateFixture(t, "1.1.0", false)

	_, err := e.CheckEngineUpdate(t.Context(), "ollama")
	require.NoError(t, err)

	status, err := e.Status("ollama")
	require.NoError(t, err)
	require.NotNil(t, status.Update)
	assert.Equal(t, "1.1.0", status.Update.LatestVersion)
}

func TestUpdateWatcher_DoesNothingWhenDisabledByEnvironment(t *testing.T) {
	e, _ := ollamaUpdateFixture(t, "1.1.0", false)
	t.Setenv(disableUpdateCheckEnv, "1")
	dueNow(t, e, "ollama")
	done := make(chan struct{})

	go func() {
		e.watchUpdates(t.Context())
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watcher kept running although update checks are disabled")
	}
	status, err := e.Status("ollama")
	require.NoError(t, err)
	assert.Nil(t, status.Update)
}

func cachedOffer(t *testing.T, e *Executor, engine string) (*EngineUpdateInfo, time.Time) {
	t.Helper()
	st, err := e.state(engine)
	require.NoError(t, err)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.update, st.updateDue
}

func TestUninstall_DropsTheCachedOfferSoAReinstallIsNotAdvertisedTheOldRelease(t *testing.T) {
	e, _ := ollamaUpdateFixture(t, "1.1.0", false)
	_, err := e.CheckEngineUpdate(t.Context(), "ollama")
	require.NoError(t, err)
	offer, _ := cachedOffer(t, e, "ollama")
	require.NotNil(t, offer)

	require.NoError(t, e.Uninstall(t.Context(), "ollama"))

	offer, due := cachedOffer(t, e, "ollama")
	assert.Nil(t, offer, "a reinstall before the next sweep must not inherit the old offer")
	assert.True(t, due.IsZero(), "the replacement is checked afresh")
}

func TestRecordUpdate_DropsAResultMeasuredAgainstAReplacedInstallation(t *testing.T) {
	e, _ := ollamaUpdateFixture(t, "1.1.0", false)
	st, err := e.state("ollama")
	require.NoError(t, err)
	st.mu.Lock()
	startedAt, installGen := st.updateCheckGen, st.installGen
	st.mu.Unlock()

	retireUpdateOffer(st)
	e.recordUpdate("ollama", st, startedAt, installGen, &EngineUpdateInfo{LatestVersion: "1.1.0"}, nil)

	offer, _ := cachedOffer(t, e, "ollama")
	assert.Nil(t, offer, "a check that began before the replacement must not publish afterwards")
}

func TestUpdateWatcher_KeepsTheOfferWhenALaterCheckFails(t *testing.T) {
	e, _ := ollamaUpdateFixture(t, "1.1.0", false)
	dueNow(t, e, "ollama")
	e.sweepUpdates(t.Context())
	offer, _ := cachedOffer(t, e, "ollama")
	require.NotNil(t, offer)

	e.mu.Lock()
	clear(e.githubReleases) // the release cache would otherwise answer without a request
	e.mu.Unlock()
	e.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("offline")
	})
	dueNow(t, e, "ollama")
	e.sweepUpdates(t.Context())

	kept, due := cachedOffer(t, e, "ollama")
	assert.Equal(t, offer, kept, "a transient failure keeps the last confirmed offer")
	assert.Less(t, time.Until(due), time.Hour, "a failed check is retried soon")
	status, err := e.Status("ollama")
	require.NoError(t, err)
	require.NotNil(t, status.UpdateCheckFailure)
	assert.Equal(t, "check-failed", status.UpdateCheckFailure.Reason)
	assert.Positive(t, status.UpdateCheckFailure.LastSuccessAt)
	assert.Equal(t, due.UnixMilli(), status.UpdateCheckFailure.NextRetryAt)
}

func TestUpdateWatcher_PublishesGitHubRateLimitAndClearsItAfterRecovery(t *testing.T) {
	e, _ := ollamaUpdateFixture(t, "1.1.0", false)
	releaseTransport := e.client.Transport
	changes := &stateChanges{}
	e.emit = changes.record
	reset := time.Now().Add(time.Hour).Truncate(time.Second)
	e.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "api.github.com" {
			headers := make(http.Header)
			headers.Set("X-RateLimit-Remaining", "0")
			headers.Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
			return releaseAPIResponse(http.StatusForbidden, headers, "")
		}
		if req.URL.Host == "github.com" {
			return releaseAPIResponse(http.StatusServiceUnavailable, nil, "")
		}
		return releaseTransport.RoundTrip(req)
	})
	dueNow(t, e, "ollama")
	e.sweepUpdates(t.Context())

	require.NotZero(t, changes.count(), "a failed first check must reach the desktop")
	status, err := e.Status("ollama")
	require.NoError(t, err)
	assert.Nil(t, status.Update)
	require.NotNil(t, status.UpdateCheckFailure)
	assert.Equal(t, "github-rate-limit", status.UpdateCheckFailure.Reason)
	assert.GreaterOrEqual(t, status.UpdateCheckFailure.NextRetryAt, reset.UnixMilli())
	assert.Zero(t, status.UpdateCheckFailure.LastSuccessAt)

	e.githubLimit = githubRateLimit{} // simulate expiration of the shared quota window
	e.client.Transport = releaseTransport
	dueNow(t, e, "ollama")
	e.sweepUpdates(t.Context())

	status, err = e.Status("ollama")
	require.NoError(t, err)
	assert.Nil(t, status.UpdateCheckFailure)
	require.NotNil(t, status.Update)
	assert.Equal(t, "1.1.0", status.Update.LatestVersion)
	assert.Equal(t, 2, changes.count())
}

func TestUpdateWatcher_RetriesBusyEngineWithoutLosingItsOffer(t *testing.T) {
	e, _ := ollamaUpdateFixture(t, "1.1.0", false)
	offer, err := e.CheckEngineUpdate(t.Context(), "ollama")
	require.NoError(t, err)
	require.NotNil(t, offer)
	st, err := e.state("ollama")
	require.NoError(t, err)

	st.lockOperation()
	_, err = e.CheckEngineUpdate(t.Context(), "ollama")
	st.unlockOperation()
	require.ErrorIs(t, err, errUpdateCheckDeferred)
	status, err := e.Status("ollama")
	require.NoError(t, err)
	assert.Equal(t, offer, status.Update)
	assert.Nil(t, status.UpdateCheckFailure)
	_, due := cachedOffer(t, e, "ollama")
	assert.False(t, due.After(time.Now()))

	e.sweepUpdates(t.Context())
	_, due = cachedOffer(t, e, "ollama")
	assert.Greater(t, time.Until(due), 5*time.Hour)
}

func TestUpdateWatcher_RetriesChangedEngineOnNextSweep(t *testing.T) {
	e, _ := ollamaUpdateFixture(t, "1.1.0", false)
	st, err := e.state("ollama")
	require.NoError(t, err)
	feed := e.client.Transport
	e.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		// The engine completes a lifecycle operation while the release request is in flight.
		st.lockOperation()
		st.unlockOperation()
		return feed.RoundTrip(req)
	})
	dueNow(t, e, "ollama")
	e.sweepUpdates(t.Context())
	status, err := e.Status("ollama")
	require.NoError(t, err)
	assert.Nil(t, status.UpdateCheckFailure)
	assert.Nil(t, status.Update)

	e.client.Transport = feed
	e.sweepUpdates(t.Context())
	status, err = e.Status("ollama")
	require.NoError(t, err)
	require.NotNil(t, status.Update)
	assert.Equal(t, "1.1.0", status.Update.LatestVersion)
}
