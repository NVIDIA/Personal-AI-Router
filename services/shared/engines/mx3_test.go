// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package engines

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMX3Inventory_AdvertisesOnlyReadyNativeModels(t *testing.T) {
	models, ok := MX3ReadyModelIDs([]byte(`{"data":[{"id":"mx3:face","hardware_ready":true},{"id":"mx3:pose","hardware_ready":false},{"id":"chat","hardware_ready":true},{"id":"mx3:unknown"},{"id":"mx3:","hardware_ready":true}]}`))
	require.True(t, ok)
	require.Equal(t, []string{"mx3:face"}, models)
	_, ok = MX3ReadyModelIDs([]byte(`{"data":null}`))
	require.False(t, ok)
	models, ok = MX3ReadyModelIDs([]byte(`{"data":[]}`))
	require.True(t, ok)
	require.Empty(t, models)
}
