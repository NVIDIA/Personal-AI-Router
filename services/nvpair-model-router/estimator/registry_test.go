// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package estimator

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeRegistry(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "models.yaml")
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	return path
}

func TestLoadSpeedRegistry_ReadsThePrefillSpeedOfEachModel(t *testing.T) {
	path := writeRegistry(t, `models:
  - name: qwen3.8-27b
    tag: edge
    price: 0
    speed:
      prefill_tps: 367.8
      decode_tps: 50
      source: measured
  - name: gemma-4-26b-a4b
    speed:
      prefill_tps: 1039.0157723319653
      decode_tps: 40
      source: measured
`)

	speeds, err := LoadSpeedRegistry(path)

	require.NoError(t, err)
	assert.Equal(t, speedRegistry{"qwen3.8-27b": 367.8, "gemma-4-26b-a4b": 1039.0157723319653}, speeds)
}

func TestLoadSpeedRegistry_LeavesOutModelsWhosePrefillSpeedIsUnknown(t *testing.T) {
	path := writeRegistry(t, `models:
  - name: qwen3.8-27b
    speed:
      prefill_tps: 367.8
  - name: model-without-speed
    price: 0
  - name: model-with-zero-speed
    speed:
      prefill_tps: 0
`)

	speeds, err := LoadSpeedRegistry(path)

	require.NoError(t, err)
	assert.Equal(t, speedRegistry{"qwen3.8-27b": 367.8}, speeds)
}

func TestLoadSpeedRegistry_FailsWhenNoModelHasAPrefillSpeed(t *testing.T) {
	path := writeRegistry(t, "models: []\n")

	_, err := LoadSpeedRegistry(path)

	assert.ErrorContains(t, err, "no model with a prefill speed")
}

func TestLoadSpeedRegistry_FailsWhenThePathIsNotSet(t *testing.T) {
	_, err := LoadSpeedRegistry("")

	assert.ErrorContains(t, err, EnvRegistryPath)
}

func TestLoadSpeedRegistry_FailsWhenAModelIsListedTwice(t *testing.T) {
	path := writeRegistry(t, `models:
  - name: qwen3.8-27b
    speed:
      prefill_tps: 367.8
  - name: qwen3.8-27b
    speed:
      prefill_tps: 400
`)

	_, err := LoadSpeedRegistry(path)

	assert.ErrorContains(t, err, `"qwen3.8-27b"`)
}
