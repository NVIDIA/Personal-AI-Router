// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMX3WorkloadLifecycle_PreservesNativeTensorKind(t *testing.T) {
	raw := json.RawMessage(`{"workloadInfo":{"id":"1","model":"mx3:pose","engine":"memryx","kind":"native-tensor","state":"completed","originatedFrom":"node-a","scheduledOn":"node-b"}}`)
	work, err := parseLifecycle(raw)
	require.NoError(t, err)
	require.Equal(t, "memryx", work.Engine)
	require.Equal(t, "native-tensor", work.Kind)
	require.Equal(t, "node-b", work.ScheduledOn)
	body, err := json.Marshal(lifecycleParams{WorkloadInfo: work})
	require.NoError(t, err)
	require.Contains(t, string(body), `"kind":"native-tensor"`)
}
