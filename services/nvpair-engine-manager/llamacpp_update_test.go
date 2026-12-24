// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The version command waits for a child that inherits its output. The child
// reaches this server before the test cancels the parent and stays until cleanup.
func holdLlamaVersionOutput(t *testing.T) <-chan struct{} {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})
	t.Setenv("PAIR_TEST_VERSION_GATE", server.URL)
	return started
}

func TestLlamaBinaryBuild_CancellationReturnsWhileChildHoldsOutput(t *testing.T) {
	started := holdLlamaVersionOutput(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := llamaBinaryBuild(ctx, fakeEngineBin)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("probe exited before the helper opened its output: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("probe did not start its helper")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(4 * time.Second):
		t.Fatal("cancelled probe is still waiting for the child's output")
	}
}

func TestLlamaBinaryBuild_IdentifiesAShorterCallerDeadline(t *testing.T) {
	holdLlamaVersionOutput(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := llamaBinaryBuild(ctx, fakeEngineBin)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "llama-server --version")
	assert.NotContains(t, err.Error(), "timed out after")
}

func TestLlamaBinaryBuild_TimesOutAfterFiveSecondsOnWindowsAndLinux(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS has a separate first-launch allowance")
	}
	holdLlamaVersionOutput(t)
	start := time.Now()
	_, err := llamaBinaryBuild(t.Context(), fakeEngineBin)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.ErrorContains(t, err, "llama-server --version timed out after 5s")
	assert.GreaterOrEqual(t, time.Since(start), 5*time.Second)
}

func TestUpdateLlamaCpp_IdentifiesAnUnlaunchableDownloadAndKeepsServing(t *testing.T) {
	e, installed := llamaManagedFixtureWithBinary(t, "100", []byte("invalid executable"))
	t.Cleanup(e.StopAll)
	require.NoError(t, e.Start(t.Context(), "llamacpp"))
	before, err := e.Status("llamacpp")
	require.NoError(t, err)

	err = e.UpdateEngine(t.Context(), "llamacpp")
	require.ErrorContains(t, err, "could not verify the downloaded llama.cpp build: run llama-server --version:")
	assert.ErrorContains(t, err, "Your current installation is still available")
	after, err := e.Status("llamacpp")
	require.NoError(t, err)
	assert.True(t, after.Healthy)
	assert.Equal(t, before.Port, after.Port)
	build, err := llamaBinaryBuild(t.Context(), installed)
	require.NoError(t, err)
	assert.Equal(t, llamaBuild(99), build)
}

func mockLlamaRelease(t *testing.T, e *Executor, tag string, assets []githubReleaseAsset, downloads map[string][]byte) {
	t.Helper()
	release, err := json.Marshal(githubRelease{Tag: tag, Prerelease: true, Assets: assets})
	require.NoError(t, err)
	transport := e.client.Transport
	e.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body []byte
		switch req.URL.String() {
		case latestLlamaBuildURL:
			body = []byte(tag + "\n")
		case "https://api.github.com/repos/ggml-org/llama.cpp/releases/tags/" + tag:
			body = release
		default:
			if req.URL.Hostname() == "127.0.0.1" {
				return transport.RoundTrip(req)
			}
			download, exists := downloads[req.URL.String()]
			if !exists {
				return nil, fmt.Errorf("unexpected download: %s", req.URL)
			}
			body = download
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body))}, nil
	})
}

func llamaTestAsset(tag, name string, data []byte) githubReleaseAsset {
	return githubReleaseAsset{Name: name, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(data)), BrowserDownloadURL: llamaReleasesURL + "/download/" + tag + "/" + name}
}

func TestCheckLlamaCppUpdate_LinksAnAdoptedServerToTheStableBinaryRelease(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/props" || req.Header.Get(engineIdentityProbeHeader) != "1" {
			http.NotFound(w, req)
			return
		}
		_, err := io.WriteString(w, `{"role":"router","build_info":"b99-abc123"}`)
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	manifest := testEngineManifest(filepath.Join(t.TempDir(), "absent"))
	manifest.Engine = "llamacpp"
	platform := manifest.Platforms[hostKey()]
	port, err := strconv.Atoi(strings.TrimPrefix(server.URL, "http://127.0.0.1:"))
	require.NoError(t, err)
	platform.Runtime.Port = port
	platform.Runtime.Ready.HTTP = "http://127.0.0.1:{port}/props"
	manifest.Platforms[hostKey()] = platform
	e := newTestExecutor(t, manifest)
	mockLlamaRelease(t, e, "b100", nil, nil)

	update, err := e.CheckEngineUpdate(t.Context(), "llamacpp")

	require.NoError(t, err)
	wantURL := llamaReleasesURL + "/tag/b100"
	assert.Equal(t, &EngineUpdateInfo{CurrentVersion: "b99", LatestVersion: "b100", InstallType: "external", ReleaseURL: wantURL, DownloadURL: wantURL}, update)
}

func TestCheckLlamaCppUpdate_OffersNothingForAnAdoptedServerWithoutABuildNumber(t *testing.T) {
	// llama.cpp built without Git metadata reports build 0; an absent field is the other unreadable case.
	for name, props := range map[string]string{
		"build zero": `{"role":"router","build_info":"b0-unknown"}`,
		"no field":   `{"role":"router"}`,
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/props" || req.Header.Get(engineIdentityProbeHeader) != "1" {
					http.NotFound(w, req)
					return
				}
				_, err := io.WriteString(w, props)
				assert.NoError(t, err)
			}))
			t.Cleanup(server.Close)
			manifest := testEngineManifest(filepath.Join(t.TempDir(), "absent"))
			manifest.Engine = "llamacpp"
			platform := manifest.Platforms[hostKey()]
			port, err := strconv.Atoi(strings.TrimPrefix(server.URL, "http://127.0.0.1:"))
			require.NoError(t, err)
			platform.Runtime.Port = port
			platform.Runtime.Ready.HTTP = "http://127.0.0.1:{port}/props"
			manifest.Platforms[hostKey()] = platform
			e := newTestExecutor(t, manifest)
			mockLlamaRelease(t, e, "b100", nil, nil)

			update, err := e.CheckEngineUpdate(t.Context(), "llamacpp")

			require.NoError(t, err)
			assert.Nil(t, update)
			status, err := e.Status("llamacpp")
			require.NoError(t, err)
			assert.Nil(t, status.UpdateCheckFailure)
		})
	}
}

func TestLlamaUpdateRelease_RequiresEveryCompatibleCUDAArchive(t *testing.T) {
	pinURL := llamaReleasesURL + "/download/b99/"
	pinned := &Install{
		Artifacts: []InstallArtifact{
			pinnedArtifact("server", pinURL+"llama-b99-bin-win-cuda-12.4-x64.zip", nil),
			pinnedArtifact("cudart", pinURL+"cudart-llama-bin-win-cuda-12.4-x64.zip", nil),
		},
		Run: []string{"unpack"},
	}
	server := llamaTestAsset("b100", "llama-b100-bin-win-cuda-12.4-x64.zip", []byte("server"))
	runtime := llamaTestAsset("b100", "cudart-llama-bin-win-cuda-12.4-x64.zip", []byte("cudart"))
	t.Run("both matching artifacts", func(t *testing.T) {
		e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
		mockLlamaRelease(t, e, "b100", []githubReleaseAsset{server, runtime}, nil)

		target, inst, err := e.llamaUpdateRelease(t.Context(), 98, pinned)

		require.NoError(t, err)
		assert.Equal(t, llamaBuild(100), target)
		require.Len(t, inst.Artifacts, 2)
		assert.Equal(t, server.BrowserDownloadURL, inst.Artifacts[0].URL)
		assert.Equal(t, strings.TrimPrefix(runtime.Digest, "sha256:"), inst.Artifacts[1].SHA256)
		assert.Equal(t, pinURL+"cudart-llama-bin-win-cuda-12.4-x64.zip", pinned.Artifacts[1].URL)
	})
	t.Run("runtime requires a different CUDA version", func(t *testing.T) {
		e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
		newRuntime := llamaTestAsset("b100", "cudart-llama-bin-win-cuda-13.5-x64.zip", []byte("cudart"))
		mockLlamaRelease(t, e, "b100", []githubReleaseAsset{server, newRuntime}, nil)

		target, inst, err := e.llamaUpdateRelease(t.Context(), 98, pinned)

		require.NoError(t, err)
		assert.Equal(t, llamaBuild(99), target)
		assert.Equal(t, pinned, inst)
	})
}

// llama.cpp names each CUDA archive after the CUDA toolkit that built it. The
// arm64 builds moved from CUDA 13.4 to 13.5 without changing anything else in
// the archive names, so an exact name lookup found no update.
func TestLlamaUpdateRelease_OffersArm64BuildsMovedToANewerCUDAMinorVersion(t *testing.T) {
	pinURL := llamaReleasesURL + "/download/b99/"
	tests := []struct {
		name          string
		pinnedServer  string
		pinnedRuntime string
		newServer     string
		newRuntime    string
	}{
		{
			name:          "Windows arm64",
			pinnedServer:  "llama-b99-bin-win-cuda-13.4-arm64.zip",
			pinnedRuntime: "cudart-llama-bin-win-cuda-13.4-arm64.zip",
			newServer:     "llama-b100-bin-win-cuda-13.5-arm64.zip",
			newRuntime:    "cudart-llama-bin-win-cuda-13.5-arm64.zip",
		},
		{
			name:          "Linux arm64",
			pinnedServer:  "llama-b99-bin-ubuntu-cuda-13.4-arm64.tar.gz",
			pinnedRuntime: "cudart-llama-b99-bin-ubuntu-cuda-13.4-arm64.tar.gz",
			newServer:     "llama-b100-bin-ubuntu-cuda-13.5-arm64.tar.gz",
			newRuntime:    "cudart-llama-b100-bin-ubuntu-cuda-13.5-arm64.tar.gz",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pinned := &Install{
				Artifacts: []InstallArtifact{
					pinnedArtifact("server", pinURL+test.pinnedServer, nil),
					pinnedArtifact("cudart", pinURL+test.pinnedRuntime, nil),
				},
				Run: []string{"unpack"},
			}
			server := llamaTestAsset("b100", test.newServer, []byte("server"))
			cudart := llamaTestAsset("b100", test.newRuntime, []byte("cudart"))
			e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
			mockLlamaRelease(t, e, "b100", []githubReleaseAsset{
				llamaTestAsset("b100", "llama-b100-bin-win-cuda-12.4-x64.zip", []byte("x64 server")),
				server,
				llamaTestAsset("b100", "llama-b100-bin-win-vulkan-arm64.zip", []byte("vulkan server")),
				cudart,
			}, nil)

			target, inst, err := e.llamaUpdateRelease(t.Context(), 98, pinned)

			require.NoError(t, err)
			assert.Equal(t, llamaBuild(100), target)
			require.Len(t, inst.Artifacts, 2)
			assert.Equal(t, server.BrowserDownloadURL, inst.Artifacts[0].URL)
			assert.Equal(t, strings.TrimPrefix(server.Digest, "sha256:"), inst.Artifacts[0].SHA256)
			assert.Equal(t, cudart.BrowserDownloadURL, inst.Artifacts[1].URL)
			assert.Equal(t, strings.TrimPrefix(cudart.Digest, "sha256:"), inst.Artifacts[1].SHA256)
		})
	}
}

// The bundled Windows arm64 recipe pins build b99, built with CUDA 13.4.
func llamaWindowsArm64Pin() *Install {
	pinURL := llamaReleasesURL + "/download/b99/"
	return &Install{
		Artifacts: []InstallArtifact{
			pinnedArtifact("server", pinURL+"llama-b99-bin-win-cuda-13.4-arm64.zip", nil),
			pinnedArtifact("cudart", pinURL+"cudart-llama-bin-win-cuda-13.4-arm64.zip", nil),
		},
		Run: []string{"unpack"},
	}
}

// The server loads the CUDA runtime unpacked beside it, so both archives must
// come from the same CUDA toolkit.
func TestLlamaUpdateRelease_UsesTheNewestCUDAVersionPublishedForBothArchives(t *testing.T) {
	tests := []struct {
		name        string
		assets      []string
		wantServer  string
		wantRuntime string
	}{
		{
			name: "newest version with both archives",
			assets: []string{
				"llama-b100-bin-win-cuda-13.5-arm64.zip", "cudart-llama-bin-win-cuda-13.5-arm64.zip",
				"llama-b100-bin-win-cuda-13.6-arm64.zip", "cudart-llama-bin-win-cuda-13.6-arm64.zip",
			},
			wantServer:  "llama-b100-bin-win-cuda-13.6-arm64.zip",
			wantRuntime: "cudart-llama-bin-win-cuda-13.6-arm64.zip",
		},
		{
			name: "skips a newer server without its runtime",
			assets: []string{
				"llama-b100-bin-win-cuda-13.5-arm64.zip", "cudart-llama-bin-win-cuda-13.5-arm64.zip",
				"llama-b100-bin-win-cuda-13.6-arm64.zip",
			},
			wantServer:  "llama-b100-bin-win-cuda-13.5-arm64.zip",
			wantRuntime: "cudart-llama-bin-win-cuda-13.5-arm64.zip",
		},
		{
			name: "keeps the pinned version while it is still published",
			assets: []string{
				"llama-b100-bin-win-cuda-13.4-arm64.zip", "cudart-llama-bin-win-cuda-13.4-arm64.zip",
				"cudart-llama-bin-win-cuda-13.6-arm64.zip",
			},
			wantServer:  "llama-b100-bin-win-cuda-13.4-arm64.zip",
			wantRuntime: "cudart-llama-bin-win-cuda-13.4-arm64.zip",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var assets []githubReleaseAsset
			for _, name := range test.assets {
				assets = append(assets, llamaTestAsset("b100", name, []byte(name)))
			}
			e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
			mockLlamaRelease(t, e, "b100", assets, nil)

			target, inst, err := e.llamaUpdateRelease(t.Context(), 98, llamaWindowsArm64Pin())

			require.NoError(t, err)
			assert.Equal(t, llamaBuild(100), target)
			require.Len(t, inst.Artifacts, 2)
			assert.Equal(t, llamaReleasesURL+"/download/b100/"+test.wantServer, inst.Artifacts[0].URL)
			assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(test.wantServer))), inst.Artifacts[0].SHA256)
			assert.Equal(t, llamaReleasesURL+"/download/b100/"+test.wantRuntime, inst.Artifacts[1].URL)
			assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(test.wantRuntime))), inst.Artifacts[1].SHA256)
		})
	}
}

func TestLlamaUpdateRelease_KeepsTheBundledBuildWithoutACompatibleCUDAPair(t *testing.T) {
	server := func(version string) githubReleaseAsset {
		return llamaTestAsset("b100", "llama-b100-bin-win-cuda-"+version+"-arm64.zip", []byte("server"))
	}
	runtime := func(version string) githubReleaseAsset {
		return llamaTestAsset("b100", "cudart-llama-bin-win-cuda-"+version+"-arm64.zip", []byte("cudart"))
	}
	unverifiedRuntime := runtime("13.5")
	unverifiedRuntime.Digest = ""
	tests := []struct {
		name   string
		assets []githubReleaseAsset
	}{
		// A new major CUDA version can require a newer GPU driver.
		{name: "only a newer major CUDA version", assets: []githubReleaseAsset{server("14.0"), runtime("14.0")}},
		{name: "only an older CUDA version", assets: []githubReleaseAsset{server("13.1"), runtime("13.1")}},
		{name: "server and runtime from different CUDA versions", assets: []githubReleaseAsset{server("13.5"), runtime("13.6")}},
		{name: "runtime without a checksum", assets: []githubReleaseAsset{server("13.5"), unverifiedRuntime}},
		{name: "another architecture", assets: []githubReleaseAsset{
			llamaTestAsset("b100", "llama-b100-bin-win-cuda-13.5-x64.zip", []byte("server")),
			llamaTestAsset("b100", "cudart-llama-bin-win-cuda-13.5-x64.zip", []byte("cudart")),
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
			mockLlamaRelease(t, e, "b100", test.assets, nil)
			pinned := llamaWindowsArm64Pin()

			target, inst, err := e.llamaUpdateRelease(t.Context(), 98, pinned)

			require.NoError(t, err)
			assert.Equal(t, llamaBuild(99), target)
			assert.Equal(t, pinned, inst)
		})
	}
}

func llamaManagedFixture(t *testing.T, stagedVersion string) (*Executor, string) {
	t.Helper()
	binary, err := os.ReadFile(fakeEngineBin)
	require.NoError(t, err)
	return llamaManagedFixtureWithBinary(t, stagedVersion, binary)
}

func llamaManagedFixtureWithBinary(t *testing.T, stagedVersion string, binary []byte) (*Executor, string) {
	t.Helper()
	name := "llama-server" + filepath.Ext(fakeEngineBin)
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	add := func(path string, data []byte) {
		t.Helper()
		require.NoError(t, writer.WriteHeader(&tar.Header{Name: path, Mode: 0755, Size: int64(len(data))}))
		_, err := writer.Write(data)
		require.NoError(t, err)
	}
	add(name, binary)
	add(name+".version-output", []byte("version: 1.0.0 (build "+stagedVersion+", commit 12abcd)\n"))
	require.NoError(t, writer.Close())
	asset := llamaTestAsset("b100", "llama-b100-bin-test.tar", archive.Bytes())
	pin := llamaTestAsset("b90", "llama-b90-bin-test.tar", nil)

	manifest := testEngineManifest(filepath.Join("{install_dir}", name))
	manifest.Engine = "llamacpp"
	manifest.DisplayName = "llama.cpp"
	platform := manifest.Platforms[hostKey()]
	platform.ModelsDir = t.TempDir()
	platform.Install = &Install{
		Fetch: &Fetch{URL: pin.BrowserDownloadURL, SHA256: strings.TrimPrefix(pin.Digest, "sha256:")},
		Run:   []string{"tar", "-xf", "{download}", "-C", "{install_dir}"},
	}
	manifest.Platforms[hostKey()] = platform
	e := newTestExecutor(t, manifest)
	bundled, err := json.Marshal(manifest)
	require.NoError(t, err)
	e.reg.bundledRaw["llamacpp"] = bundled
	st, err := e.state("llamacpp")
	require.NoError(t, err)
	require.NoError(t, writeInstallMarker(st.installDir, "llamacpp"))
	installed := filepath.Join(st.installDir, name)
	copyFile(t, fakeEngineBin, installed)
	require.NoError(t, os.WriteFile(installed+".version-output", []byte("version: 99 (349cd7)\r\nbuilt with cc for test\n"), 0600))
	mockLlamaRelease(t, e, "b100", []githubReleaseAsset{asset}, map[string][]byte{asset.BrowserDownloadURL: archive.Bytes()})
	return e, installed
}

func TestUpdateLlamaCpp_UpdatesAStoppedEngineToTheAdvertisedBuild(t *testing.T) {
	e, _ := llamaManagedFixture(t, "100")
	st, err := e.state("llamacpp")
	require.NoError(t, err)
	model := filepath.Join(st.modelsDir, "saved.gguf")
	require.NoError(t, os.WriteFile(model, []byte("weights"), 0600))
	projector := filepath.Join(t.TempDir(), "projector.gguf")
	require.NoError(t, os.WriteFile(projector, []byte("projector weights"), 0600))
	t.Setenv("LLAMA_ARG_MMPROJ", projector)
	update, err := e.CheckEngineUpdate(t.Context(), "llamacpp")
	require.NoError(t, err)
	require.NotNil(t, update)
	assert.Equal(t, "managed", update.InstallType)
	assert.Equal(t, "b100", update.LatestVersion)

	// Applying the advertised build still works if GitHub's API has since
	// rate-limited the node. The archive is available on the download host.
	downloads := e.client.Transport
	e.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "api.github.com" {
			return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Retry-After": {"60"}}, Body: http.NoBody}, nil
		}
		return downloads.RoundTrip(req)
	})
	require.NoError(t, e.UpdateEngine(t.Context(), "llamacpp"))

	update, err = e.CheckEngineUpdate(t.Context(), "llamacpp")
	require.NoError(t, err)
	assert.Nil(t, update)
	status, err := e.Status("llamacpp")
	require.NoError(t, err)
	assert.False(t, status.Running)
	saved, err := os.ReadFile(model)
	require.NoError(t, err)
	assert.Equal(t, "weights", string(saved))
	savedProjector, err := os.ReadFile(projector)
	require.NoError(t, err)
	assert.Equal(t, "projector weights", string(savedProjector))
}

func TestUpdateLlamaCpp_RejectsAnArchiveReportingADifferentBuild(t *testing.T) {
	e, binPath := llamaManagedFixture(t, "98")
	err := e.UpdateEngine(t.Context(), "llamacpp")
	require.ErrorContains(t, err, "reports build b98, expected b100")

	build, err := llamaBinaryBuild(t.Context(), binPath)
	require.NoError(t, err)
	assert.Equal(t, llamaBuild(99), build)
}

func TestUpdateLlamaCpp_RestartsARunningEngineAtItsPreviousPort(t *testing.T) {
	e, installed := llamaManagedFixture(t, "100")
	t.Cleanup(e.StopAll)
	require.NoError(t, e.Start(t.Context(), "llamacpp"))
	before, err := e.Status("llamacpp")
	require.NoError(t, err)

	require.NoError(t, e.UpdateEngine(t.Context(), "llamacpp"))

	after, err := e.Status("llamacpp")
	require.NoError(t, err)
	assert.True(t, after.Running)
	assert.Equal(t, before.Port, after.Port)
	build, err := llamaBinaryBuild(t.Context(), installed)
	require.NoError(t, err)
	assert.Equal(t, llamaBuild(100), build)
}

func TestUpdateLlamaCpp_RefusesACacheInsideTheEngineDirectory(t *testing.T) {
	e, binary := llamaManagedFixture(t, "100")
	t.Setenv("LLAMA_CACHE", filepath.Join(filepath.Dir(binary), "cached-models"))
	require.ErrorContains(t, e.UpdateEngine(t.Context(), "llamacpp"), "PAIR-managed")
}

func TestUpdateLlamaCpp_PreservesProjectorsInsideTheInstallation(t *testing.T) {
	test := func(name string, configure func(*testing.T, *Executor, *Runtime, string)) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			e, binary := llamaManagedFixture(t, "100")
			st, err := e.state("llamacpp")
			require.NoError(t, err)
			st.plat.Runtime.EditableLaunch = &EditableLaunch{}
			projector := filepath.Join(st.installDir, "projector.gguf")
			require.NoError(t, os.WriteFile(projector, []byte("projector weights"), 0600))
			configure(t, e, &st.plat.Runtime, projector)

			require.ErrorContains(t, e.UpdateEngine(t.Context(), "llamacpp"), "PAIR-managed")

			build, err := llamaBinaryBuild(t.Context(), binary)
			require.NoError(t, err)
			assert.Equal(t, llamaBuild(99), build)
			data, err := os.ReadFile(projector)
			require.NoError(t, err)
			assert.Equal(t, "projector weights", string(data))
		})
	}
	test("saved environment", func(_ *testing.T, _ *Executor, rt *Runtime, projector string) {
		rt.LaunchEnv = []string{"LLAMA_ARG_MMPROJ=" + projector}
	})
	test("long argument", func(_ *testing.T, _ *Executor, rt *Runtime, projector string) {
		rt.LaunchArgs = []string{"--mmproj", projector}
	})
	test("short argument", func(_ *testing.T, _ *Executor, rt *Runtime, projector string) {
		rt.LaunchArgs = []string{"-mm", projector}
	})
	test("argument through an external filesystem link", func(t *testing.T, _ *Executor, rt *Runtime, projector string) {
		link := filepath.Join(t.TempDir(), "linked.gguf")
		if runtime.GOOS == "windows" {
			// A directory junction can be created without symlink privileges.
			dir := filepath.Join(t.TempDir(), "linked-assets")
			out, err := exec.Command("cmd", "/c", "mklink", "/J", dir, filepath.Dir(projector)).CombinedOutput()
			require.NoError(t, err, "%s", out)
			link = filepath.Join(dir, filepath.Base(projector))
		} else {
			require.NoError(t, os.Symlink(projector, link))
		}
		rt.LaunchArgs = []string{"--mmproj=" + link}
	})
	test("only the running process uses the projector", func(t *testing.T, e *Executor, _ *Runtime, projector string) {
		t.Setenv("LLAMA_ARG_MMPROJ", projector)
		t.Cleanup(e.StopAll)
		require.NoError(t, e.Start(t.Context(), "llamacpp"))
		t.Setenv("LLAMA_ARG_MMPROJ", "")
	})
}
