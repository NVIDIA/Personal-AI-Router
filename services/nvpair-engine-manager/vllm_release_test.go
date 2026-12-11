// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const vllmTestWheel = "vllm-0.35.0-cp38-abi3-manylinux_2_28_aarch64.whl"

func setVLLMTestCUDA(t *testing.T, dir, version string) {
	t.Helper()
	smi := filepath.Join(dir, "uv", "nvidia-smi")
	require.NoError(t, os.WriteFile(smi, []byte("#!/bin/sh\necho 'CUDA Version : "+version+"'\n"), 0700))
}

func mockVLLMManagedRelease(t *testing.T, e *Executor, dir string) {
	t.Helper()
	digest := strings.Repeat("a", 64)
	const version = "0.35.0"
	tools := filepath.Join(dir, "uv")
	require.NoError(t, os.MkdirAll(tools, 0700))
	setVLLMTestCUDA(t, dir, "13.2")
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	// The dependency resolver hashes each requested package. All downloads stay in the fixture.
	require.NoError(t, os.WriteFile(filepath.Join(tools, "uv"), []byte("#!/bin/sh\nwhile read -r requirement; do printf '%s --hash=sha256:%s\\n' \"$requirement\" '"+digest+"'; done\n"), 0700))
	e.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://pypi.org/pypi/vllm/json":
			wheel := vllmWheel{Filename: vllmTestWheel, URL: "https://files.pythonhosted.org/packages/" + vllmTestWheel}
			wheel.Digests.SHA256 = digest
			data, err := json.Marshal(map[string]any{"releases": map[string][]vllmWheel{version: {wheel}}})
			require.NoError(t, err)
			return releaseAPIResponse(http.StatusOK, nil, string(data))
		case "https://wheels.vllm.ai/0.35.0/":
			return releaseAPIResponse(http.StatusOK, nil, `<a href="cu132/">CUDA</a>`)
		case "https://wheels.vllm.ai/0.35.0/vllm/", "https://wheels.vllm.ai/0.35.0/cu132/vllm/":
			return releaseAPIResponse(http.StatusOK, nil, `<a href="/commit/`+vllmTestWheel+`">wheel</a>`)
		}
		for repo, name := range map[string]string{"vllm-project/vllm-metal": "vllm_metal-0.35.0-cp312-cp312-macosx_15_0_arm64.whl", "vllm-project/vllm": "vllm-0.35.0+cpu-cp38-abi3-macosx_11_0_arm64.whl"} {
			if req.URL.String() == "https://api.github.com/repos/"+repo+"/releases/tags/v"+version {
				payload, err := json.Marshal(githubRelease{Tag: "v" + version, Assets: []githubReleaseAsset{{Name: name, Digest: "sha256:" + digest, BrowserDownloadURL: "https://github.com/" + repo + "/releases/download/v" + version + "/" + name}}})
				require.NoError(t, err)
				return releaseAPIResponse(http.StatusOK, nil, string(payload))
			}
		}
		return nil, fmt.Errorf("unexpected request %s", req.URL)
	})
}

func TestVLLMCUDAWheel_RequiresACompatiblePublishedBuild(t *testing.T) {
	e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
	mockVLLMManagedRelease(t, e, t.TempDir())
	required, err := e.vllmWheelCUDA(t.Context(), "0.35.0", vllmTestWheel, 133)
	require.NoError(t, err)
	assert.Equal(t, 132, required)
	_, err = e.vllmWheelCUDA(t.Context(), "0.35.0", vllmTestWheel, 130)
	var blocked *vllmIncompatible
	require.ErrorAs(t, err, &blocked)
	assert.Contains(t, blocked.reason, "13.0")
	assert.Contains(t, blocked.reason, "13.2")
}

func TestVLLMWheelCUDA_ReturnsLowestPublishedVariantWithTheSameWheel(t *testing.T) {
	e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
	e.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/0.35.0/":
			return releaseAPIResponse(http.StatusOK, nil, `<a href="cu133/">13.3</a><a href="cu130/">13.0</a><a href="cu131/">13.1</a><a href="cu132/">13.2</a>`)
		case "/0.35.0/vllm/", "/0.35.0/cu132/vllm/", "/0.35.0/cu133/vllm/":
			return releaseAPIResponse(http.StatusOK, nil, `<a href="/selected/`+vllmTestWheel+`">wheel</a>`)
		case "/0.35.0/cu130/vllm/":
			return releaseAPIResponse(http.StatusOK, nil, `<a href="/different/`+vllmTestWheel+`">wheel</a>`)
		case "/0.35.0/cu131/vllm/":
			return releaseAPIResponse(http.StatusNotFound, nil, "")
		default:
			return nil, fmt.Errorf("unexpected wheel index %s", req.URL.Path)
		}
	})

	required, err := e.vllmWheelCUDA(t.Context(), "0.35.0", vllmTestWheel, 133)
	require.NoError(t, err)
	assert.Equal(t, 132, required)
}

func TestVLLMMetal_RequiresBothCompatibleWheels(t *testing.T) {
	e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
	mockVLLMManagedRelease(t, e, t.TempDir())
	host := vllmPlatform{metal: true, tags: []string{"cp312-cp312-macosx_15_0_arm64"}}
	_, _, err := e.vllmWheelRequirements(t.Context(), "0.35.0", host, nil)
	var blocked *vllmIncompatible
	require.ErrorAs(t, err, &blocked)
	host.tags = append(host.tags, "cp38-abi3-macosx_11_0_arm64")
	deps, requiredCUDA, err := e.vllmWheelRequirements(t.Context(), "0.35.0", host, nil)
	require.NoError(t, err)
	assert.Zero(t, requiredCUDA)
	assert.Len(t, deps, 2)
	assert.Contains(t, deps[0], "vllm-metal @ https://github.com/vllm-project/vllm-metal/")
	assert.Contains(t, deps[1], "#sha256=")
}

func TestWriteVLLMRequirements_RestrictsMetalSourcesToPinnedUpstreamCommits(t *testing.T) {
	hash := strings.Repeat("a", 64)
	wheel := "vllm==0.34.0 --hash=sha256:" + hash
	repo := "mlx-lm @ git+https://github.com/ml-explore/mlx-lm@"
	pinned := repo + strings.Repeat("b", 40)
	t.Run("separate source file for an exact Metal commit", func(t *testing.T) {
		files, err := writeVLLMRequirements(t.TempDir(), wheel+"\n"+pinned, true)
		require.NoError(t, err)
		require.Len(t, files, 2)
		for i, want := range []string{wheel, pinned} {
			data, err := os.ReadFile(files[i])
			require.NoError(t, err)
			assert.Equal(t, want+"\n", string(data))
		}
	})
	t.Run("a moving branch cannot be installed", func(t *testing.T) {
		_, err := writeVLLMRequirements(t.TempDir(), wheel+"\n"+repo+"main", true)
		require.Error(t, err)
	})
	t.Run("Linux requires hashes for every dependency", func(t *testing.T) {
		_, err := writeVLLMRequirements(t.TempDir(), wheel+"\n"+pinned, false)
		require.Error(t, err)
	})
	t.Run("unhashed registry dependency", func(t *testing.T) {
		_, err := writeVLLMRequirements(t.TempDir(), wheel+"\nmlx==1.0.0", true)
		require.Error(t, err)
	})
}
