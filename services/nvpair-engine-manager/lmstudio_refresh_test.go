// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func confirmedLMStudioOffer(t *testing.T, ex *Executor, st *engineState, wantType string) *EngineUpdateInfo {
	t.Helper()
	require.NoError(t, writeInstallMarker(st.installDir, "lmstudio"))
	mockLMStudioRelease(t, ex, "daemon/", "0.0.17", "0.1.1", "2")
	offer, err := ex.CheckEngineUpdate(t.Context(), "lmstudio")
	require.NoError(t, err)
	require.NotNil(t, offer)
	require.Equal(t, wantType, offer.InstallType)
	return offer
}

func TestLMStudioStart_KeepsOfferWhenHostReadFailsAndRetriesNextSweep(t *testing.T) {
	ex, st, _ := lmStudioUpdateFixture(t, "LM Studio is not running")
	offer := confirmedLMStudioOffer(t, ex, st, "managed")
	t.Setenv("PAIR_TEST_LMS_HOST", "host status temporarily unavailable")

	require.NoError(t, ex.Start(t.Context(), "lmstudio"))
	status, err := ex.Status("lmstudio")
	require.NoError(t, err)
	assert.Equal(t, offer, status.Update)

	t.Setenv("PAIR_TEST_LMS_HOST", "llmster v0.0.17+4 is running (PID: 1234)")
	mockLMStudioRelease(t, ex, "daemon/", "0.0.17", "0.2.0", "1")
	ex.sweepUpdates(t.Context())
	status, err = ex.Status("lmstudio")
	require.NoError(t, err)
	require.NotNil(t, status.Update)
	assert.Equal(t, "0.2.0-1", status.Update.LatestVersion)
}

func TestLMStudioStatus_PublishesUpdatedActionWhenOnlyTheCLIPathChanges(t *testing.T) {
	ex, st, _ := lmStudioUpdateFixture(t, "LM Studio is not running")
	offer := confirmedLMStudioOffer(t, ex, st, "managed")
	changes := &stateChanges{}
	ex.emit = changes.record
	// The replacement CLI still sees the same versioned daemon in the vendor home.
	selectCLI := func(name string) {
		t.Helper()
		alternate := filepath.Join(filepath.Dir(st.binPath), name+exeExt())
		copyFile(t, fakeEngineBin, alternate)
		st.plat.Detect = []string{alternate}
	}
	selectCLI("alternate-lms")

	status, err := ex.Status("lmstudio")
	require.NoError(t, err)
	require.NotNil(t, status.Update)
	assert.Equal(t, "external", status.Update.InstallType)
	assert.Equal(t, offer.LatestVersion, status.Update.LatestVersion)
	require.Equal(t, 1, changes.count())
	assert.Equal(t, status.Update, changes.states[0].Update)

	selectCLI("another-external-lms")
	_, err = ex.Status("lmstudio")
	require.NoError(t, err)
	assert.Equal(t, 1, changes.count())
}

func TestLMStudioStart_RefreshesOfferWhenPAIRStartsTheServer(t *testing.T) {
	ex, st, _ := lmStudioUpdateFixture(t, "llmster v0.0.17+4 is running (PID: 1234)")
	offer := confirmedLMStudioOffer(t, ex, st, "external")

	require.NoError(t, ex.Start(t.Context(), "lmstudio"))
	status, err := ex.Status("lmstudio")
	require.NoError(t, err)
	require.NotNil(t, status.Update)
	assert.Equal(t, "managed", status.Update.InstallType)
	assert.Equal(t, offer.LatestVersion, status.Update.LatestVersion)
}

func TestLMStudioStart_RefreshesOfferWhenAdoptingAnotherDaemon(t *testing.T) {
	ex, st, _ := lmStudioUpdateFixture(t, "LM Studio is not running")
	confirmedLMStudioOffer(t, ex, st, "managed")
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	st.port = portOf(t, server.URL)
	st.plat.Runtime.Ready = &Probe{TCP: "127.0.0.1:{port}"}
	t.Setenv("PAIR_TEST_LMS_HOST", fmt.Sprintf("llmster v0.0.17+4 is running (PID: %d)", os.Getpid()))

	require.NoError(t, ex.Start(t.Context(), "lmstudio"))
	status, err := ex.Status("lmstudio")
	require.NoError(t, err)
	require.NotNil(t, status.Update)
	assert.True(t, status.Running)
	assert.Equal(t, "external", status.Update.InstallType)
	assert.Equal(t, lmStudioDaemonGuide, status.Update.DownloadURL)
}

func TestLMStudioPresence_PublishesManagedOfferAfterConfirmedRefusal(t *testing.T) {
	ex, st, _ := lmStudioUpdateFixture(t, fmt.Sprintf("llmster v0.0.17+4 is running (PID: %d)", os.Getpid()))
	st.running, st.adopted = true, true
	confirmedLMStudioOffer(t, ex, st, "external")
	changes := &stateChanges{}
	ex.emit = changes.record
	port, err := freePort()
	require.NoError(t, err)
	st.plat.Runtime.Ready = &Probe{TCP: "127.0.0.1:{port}"}
	t.Setenv("PAIR_TEST_LMS_HOST", "LM Studio is not running")

	presence := ex.reconcilePresence(t.Context(), "lmstudio", st, true, port, false)
	assert.False(t, presence.Occupied)
	require.Equal(t, 1, changes.count())
	stopped := changes.states[0]
	assert.False(t, stopped.Running)
	require.NotNil(t, stopped.Update)
	assert.Equal(t, "managed", stopped.Update.InstallType)
}

func TestLMStudioStart_DiscardsOfferForDifferentProductOrVersion(t *testing.T) {
	check := func(name, host string) {
		t.Run(name, func(t *testing.T) {
			ex, st, _ := lmStudioUpdateFixture(t, "LM Studio is not running")
			confirmedLMStudioOffer(t, ex, st, "managed")
			t.Setenv("PAIR_TEST_LMS_HOST", host)

			require.NoError(t, ex.Start(t.Context(), "lmstudio"))
			status, err := ex.Status("lmstudio")
			require.NoError(t, err)
			assert.Nil(t, status.Update)
			_, due := cachedOffer(t, ex, "lmstudio")
			assert.False(t, due.IsZero())
			assert.False(t, due.After(time.Now()))
		})
	}
	check("desktop app with the same version", "LM Studio v0.0.17+4 is running (PID: 1234)")
	check("daemon with a different version", "llmster v0.0.18+1 is running (PID: 1234)")
}

func TestLMStudioRefresh_DiscardsReleaseCheckStartedForPreviousHost(t *testing.T) {
	ex, st, _ := lmStudioUpdateFixture(t, "LM Studio is not running")
	confirmedLMStudioOffer(t, ex, st, "managed")
	mockLMStudioRelease(t, ex, "daemon/", "0.0.17", "0.2.0", "1")
	feed := ex.client.Transport
	ex.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		// Refresh ownership after discovery read the host and before the feed answers.
		t.Setenv("PAIR_TEST_LMS_HOST", "LM Studio v0.0.17+4 is running (PID: 1234)")
		ex.refreshLMStudioOffer(req.Context(), st)
		return feed.RoundTrip(req)
	})

	_, err := ex.CheckEngineUpdate(t.Context(), "lmstudio")
	require.ErrorContains(t, err, "changed during the update check")
	status, err := ex.Status("lmstudio")
	require.NoError(t, err)
	assert.Nil(t, status.Update)
}

func TestLMStudioRefresh_DiscardsFailureMeasuredForPreviousHost(t *testing.T) {
	ex, st, _ := lmStudioUpdateFixture(t, "LM Studio is not running")
	confirmedLMStudioOffer(t, ex, st, "managed")
	st.mu.Lock()
	checkGen, installGen := st.updateCheckGen, st.installGen
	st.mu.Unlock()

	// The host changes after the release lookup finishes but before its result is published.
	t.Setenv("PAIR_TEST_LMS_HOST", "LM Studio v0.0.17+4 is running (PID: 1234)")
	require.True(t, ex.refreshLMStudioOffer(t.Context(), st))
	ex.recordUpdate("lmstudio", st, checkGen, installGen, nil, errors.New("vendor unavailable"))

	status, err := ex.Status("lmstudio")
	require.NoError(t, err)
	assert.Nil(t, status.Update)
	assert.Nil(t, status.UpdateCheckFailure)
	_, due := cachedOffer(t, ex, "lmstudio")
	assert.False(t, due.After(time.Now()), "the new host is checked on the next sweep")
}

func TestLMStudioCheck_RemovingAndRestoringCLIDoesNotReviveOldOffer(t *testing.T) {
	ex, st, _ := lmStudioUpdateFixture(t, "LM Studio is not running")
	confirmedLMStudioOffer(t, ex, st, "managed")
	cli := st.binPath
	require.NoError(t, os.Rename(cli, cli+".saved"))

	offer, err := ex.CheckEngineUpdate(t.Context(), "lmstudio")
	require.NoError(t, err)
	require.Nil(t, offer)
	require.NoError(t, os.Rename(cli+".saved", cli))
	status, err := ex.Status("lmstudio")
	require.NoError(t, err)
	assert.True(t, status.Installed)
	assert.Nil(t, status.Update)
}
