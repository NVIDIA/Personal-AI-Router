// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeploymentValidation_AcceptsOnlyANamedGroupOfMachines(t *testing.T) {
	test := func(name string, deployment *Deployment, wantErr string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			m := validManifest()
			m.Deployment = deployment
			err := m.Validate()
			if wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), wantErr)
		})
	}

	test("no deployment", nil, "")
	test("two machines", &Deployment{Name: "Spark Cluster", Nodes: []string{"Spark", "Spark2"}}, "")
	test("missing name", &Deployment{Nodes: []string{"Spark", "Spark2"}}, "deployment.name")
	test("padded name", &Deployment{Name: " Spark Cluster", Nodes: []string{"Spark", "Spark2"}}, "deployment.name")
	test("one machine is not a group", &Deployment{Name: "Spark Cluster", Nodes: []string{"Spark"}}, "2 to 16 machines")
	test("too many machines", &Deployment{Name: "Spark Cluster", Nodes: strings.Split("a b c d e f g h i j k l m n o p q", " ")}, "2 to 16 machines")
	test("the same machine twice", &Deployment{Name: "Spark Cluster", Nodes: []string{"Spark", "spark"}}, "more than once")
	test("empty machine", &Deployment{Name: "Spark Cluster", Nodes: []string{"Spark", ""}}, "deployment.nodes")
	test("control character", &Deployment{Name: "Spark\nCluster", Nodes: []string{"Spark", "Spark2"}}, "control characters")
	test("overlong name", &Deployment{Name: strings.Repeat("x", 65), Nodes: []string{"Spark", "Spark2"}}, "at most 64")
}

// A deployment is declared in the per-user override, beside the settings the
// editor saves, and merges onto the bundled manifest like any other key.
func TestDeploymentOverride_MergesOntoTheBundledManifest(t *testing.T) {
	dir := t.TempDir()
	override := map[string]any{
		"engine":     "tensorfold",
		"runtime":    map[string]any{"port": 8888},
		"deployment": map[string]any{"name": "Spark Cluster", "nodes": []string{"Spark", "Spark2"}},
	}
	raw, err := json.Marshal(override)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tensorfold.json"), raw, 0o600))

	reg := loadWithOverrides(t, dir)
	m, ok := reg.Get("tensorfold")
	require.True(t, ok, "tensorfold manifest")
	require.NotNil(t, m.Deployment, "deployment")
	assert.Equal(t, Deployment{Name: "Spark Cluster", Nodes: []string{"Spark", "Spark2"}}, *m.Deployment)
	_, ok = m.Actions["loaded_models"]
	assert.True(t, ok, "the bundled actions are kept")
}

// Every client reads engines through engine:status and engine:get-installed,
// a paired peer included, so the group travels with the status.
func TestEngineStatus_ReportsTheDeclaredDeployment(t *testing.T) {
	deployment := &Deployment{Name: "Spark Cluster", Nodes: []string{"Spark", "Spark2"}}
	st := &engineState{manifest: &Manifest{DisplayName: "TensorFold", Deployment: deployment}, running: true, healthy: true, port: 8888}
	status := statusLocked("tensorfold", st, true)
	assert.Equal(t, deployment, status.Deployment)

	raw, err := json.Marshal(status)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"deployment":{"name":"Spark Cluster","nodes":["Spark","Spark2"]}`)

	st.manifest.Deployment = nil
	raw, err = json.Marshal(statusLocked("tensorfold", st, true))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "deployment", "an engine without a group reports none")
}
