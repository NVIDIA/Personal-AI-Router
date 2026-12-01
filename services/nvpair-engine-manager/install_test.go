// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func vllmInstallExecutor(t *testing.T, platformKey string) (*Executor, Platform) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("vLLM's POSIX installers are not supported on Windows")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("the vLLM installer requires sh")
	}
	uv, err := os.ReadFile(filepath.Join("testdata", "vllm-install-uv.sh"))
	require.NoError(t, err)
	tools, err := os.ReadFile(filepath.Join("testdata", "vllm-install-tools.sh"))
	require.NoError(t, err)
	archive := testTarGZIP(t, "uv-archive/uv", string(uv))
	digest := sha256.Sum256(archive)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTestResponse(t, w, archive)
	}))
	t.Cleanup(server.Close)
	bin := t.TempDir()
	for _, name := range []string{"nvidia-smi", "df", "uname", "sw_vers", "curl", "shasum"} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), tools, 0o755))
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("UV_VENV_CLEAR", "0")
	registry := loadWithOverrides(t, t.TempDir())
	manifest, ok := registry.Get("vllm")
	require.True(t, ok)
	selected, ok := manifest.Platforms[platformKey]
	require.True(t, ok)
	require.NotNil(t, selected.Install)
	selected.Install.Fetch = &Fetch{URL: server.URL + "/uv.tar.gz", SHA256: hex.EncodeToString(digest[:])}
	selected.Detect = []string{"{install_dir}/venv/bin/vllm"}
	selected.Runtime.Port = 0
	selected.InstallDir = filepath.Join(t.TempDir(), "engine files")
	selected.ModelsDir = t.TempDir()
	manifest.Platforms = map[string]Platform{hostKey(): selected}
	executor := newTestExecutor(t, manifest)
	executor.detectTimeout = time.Second
	return executor, selected
}

func TestVLLMInstall_RetriesAfterPackageDownloadFailure(t *testing.T) {
	test := func(name, platformKey, failedPackage string) {
		t.Run(name, func(t *testing.T) {
			executor, selected := vllmInstallExecutor(t, platformKey)
			t.Setenv("NVPAIR_TEST_VLLM_FAILED_PACKAGE", failedPackage)
			model := filepath.Join(selected.ModelsDir, "cached-model.safetensors")
			require.NoError(t, os.WriteFile(model, []byte("cached model"), 0o600))

			err := executor.Install(t.Context(), "vllm")

			require.ErrorContains(t, err, "simulated package download failure")
			require.FileExists(t, filepath.Join(selected.InstallDir, "venv", "pyvenv.cfg"))
			assert.NoFileExists(t, filepath.Join(selected.InstallDir, "venv", "bin", "vllm"))
			installed, err := executor.Detect("vllm")
			require.NoError(t, err)
			require.False(t, installed, "a failed package download must remain retryable")
			leftover := filepath.Join(selected.InstallDir, "venv", "incomplete-package")
			require.NoError(t, os.WriteFile(leftover, []byte("partial install"), 0o600))

			require.NoError(t, executor.Install(t.Context(), "vllm"))

			assert.NoFileExists(t, leftover)
			assert.FileExists(t, filepath.Join(selected.InstallDir, "venv", "bin", "vllm"))
			data, err := os.ReadFile(model)
			require.NoError(t, err)
			assert.Equal(t, "cached model", string(data))
		})
	}
	test("Linux x64", "linux/amd64", "core")
	test("Linux arm64", "linux/arm64", "core")
	test("Apple Silicon core dependency", "darwin/arm64", "core")
	test("Apple Silicon Metal dependency", "darwin/arm64", "metal")
}

func TestVLLMInstall_RefusesSymlinkedVirtualEnvironments(t *testing.T) {
	test := func(name, platformKey string) {
		t.Run(name, func(t *testing.T) {
			executor, selected := vllmInstallExecutor(t, platformKey)
			outside := t.TempDir()
			protected := filepath.Join(outside, "user-data.txt")
			require.NoError(t, os.WriteFile(protected, []byte("preserve"), 0o600))
			require.NoError(t, os.MkdirAll(selected.InstallDir, 0o755))
			link := filepath.Join(selected.InstallDir, "venv")
			require.NoError(t, os.Symlink(outside, link))

			err := executor.Install(t.Context(), "vllm")

			require.ErrorContains(t, err, "symbolic link")
			data, err := os.ReadFile(protected)
			require.NoError(t, err)
			assert.Equal(t, "preserve", string(data))
			target, err := os.Readlink(link)
			require.NoError(t, err)
			assert.Equal(t, outside, target)
		})
	}
	test("Linux x64", "linux/amd64")
	test("Linux arm64", "linux/arm64")
	test("Apple Silicon macOS", "darwin/arm64")
}

func testTarGZIP(t *testing.T, name, contents string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	compressor := gzip.NewWriter(&buffer)
	archive := tar.NewWriter(compressor)
	data := []byte(contents)
	require.NoError(t, archive.WriteHeader(&tar.Header{
		Name: name,
		Mode: 0o755,
		Size: int64(len(data)),
	}), "write tar header for %s", name)
	_, err := archive.Write(data)
	require.NoError(t, err, "write tar contents for %s", name)
	require.NoError(t, archive.Close(), "close tar archive for %s", name)
	require.NoError(t, compressor.Close(), "close gzip stream for %s", name)
	return buffer.Bytes()
}

// The executor expands OS environment references in every install argument
// after resolving placeholders, so a "$name" in a script would be replaced
// before the shell ran it. Each platform's script must survive that untouched.
func TestVLLMInstallScripts_SurviveArgumentExpansion(t *testing.T) {
	reg := loadWithOverrides(t, t.TempDir())
	manifest, ok := reg.Get("vllm")
	require.True(t, ok, "vllm manifest not loaded")
	for key, platform := range manifest.Platforms {
		t.Run(key, func(t *testing.T) {
			argv, err := resolveArgs(platform.Install.Run, map[string]string{
				"download":    "/tmp/uv.tar.gz",
				"install_dir": "/tmp/vllm",
			})

			require.NoError(t, err)
			for i := range argv {
				assert.Equal(t, argv[i], expandPathForOS(argv[i], "linux"), "the executor rewrites install argument %d, which breaks the script", i)
			}
		})
	}
}
