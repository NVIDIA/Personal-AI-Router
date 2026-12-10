// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateLlamaCpp_AcceptsSlowFirstVersionCheckOnMac(t *testing.T) {
	// A freshly extracted executable can take longer to launch than a warm copy.
	candidate := []byte("#!/bin/sh\nsleep 7\ncat \"$0.version-output\"\n")
	e, installed := llamaManagedFixtureWithBinary(t, "100", candidate)

	require.NoError(t, e.UpdateEngine(t.Context(), "llamacpp"))
	data, err := os.ReadFile(installed)
	require.NoError(t, err)
	assert.Equal(t, candidate, data)
}

func TestUpdateLlamaCpp_KeepsServingWhenCandidateValidationFailsOnMac(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command string
		message string
		timeout bool
	}{
		{"candidate hangs", "exec sleep 120", "timed out after 30s", true},
		{"candidate is killed before the deadline", "kill -KILL $$", "signal: killed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, installed := llamaManagedFixtureWithBinary(t, "100", []byte("#!/bin/sh\n"+tc.command+"\n"))
			t.Cleanup(e.StopAll)
			require.NoError(t, e.Start(t.Context(), "llamacpp"))
			before, err := e.Status("llamacpp")
			require.NoError(t, err)

			err = e.UpdateEngine(t.Context(), "llamacpp")
			require.ErrorContains(t, err, "downloaded llama.cpp")
			assert.ErrorContains(t, err, tc.message)
			assert.Equal(t, tc.timeout, errors.Is(err, context.DeadlineExceeded))

			after, err := e.Status("llamacpp")
			require.NoError(t, err)
			assert.True(t, after.Healthy)
			assert.Equal(t, before.Port, after.Port)
			build, err := llamaBinaryBuild(t.Context(), installed)
			require.NoError(t, err)
			assert.Equal(t, llamaBuild(99), build)
		})
	}
}
