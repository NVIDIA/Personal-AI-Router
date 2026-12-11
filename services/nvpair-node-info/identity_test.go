// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"nvpair-shared/nodeid"
)

// TestResolveHostUUIDFlagWins: an explicit --node-id (the
// broker's already-resolved b.nodeID) is reported verbatim, so node-info stays
// on the fleet's identity even when a fallback resolve of a custom data root
// would return something else.
func TestResolveHostUUIDFlag_Wins(t *testing.T) {
	base := t.TempDir()
	seeded := nodeid.Resolve(base) // a different identity persisted under base
	if seeded == "4a696a01-0847-4f51-8ab4-d1cb0d8e1df6" {
		t.Skip("astronomically unlikely uuid collision with the flag literal")
	}
	require.Equal(t, "4a696a01-0847-4f51-8ab4-d1cb0d8e1df6", resolveHostUUID("4a696a01-0847-4f51-8ab4-d1cb0d8e1df6", filepath.Join(base, "cluster")), "flag should win over any resolved identity:")
}

// TestResolveHostUUIDFallsBackToClusterRoot: standalone (no --node-id) node-info
// resolves the identity under the --cluster-dir parent — the same custom root
// the broker's resolveLocalNodeID uses — so both agree. This is the custom-root
// equality the broker relies on when it passes b.nodeID.
func TestResolveHostUUID_FallsBackToClusterRoot(t *testing.T) {
	base := t.TempDir()
	want := nodeid.Resolve(base)
	require.Equal(t, want, resolveHostUUID("", filepath.Join(base, "cluster")), "fallback resolve")
}
