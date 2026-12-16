// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func releaseAssetRow(path, name, digest string) string {
	return fmt.Sprintf(`<li><a href="%s"></a><clipboard-copy aria-label="Copy to clipboard digest for %s" value="%s"></clipboard-copy></li>`, path, name, digest)
}

func slowOllamaRelease(apiDelay, assetDelay time.Duration) roundTripFunc {
	return func(req *http.Request) (*http.Response, error) {
		respond := func(delay time.Duration, status int, headers http.Header, body string) (*http.Response, error) {
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-time.After(delay):
				return releaseAPIResponse(status, headers, body)
			}
		}
		switch req.URL.String() {
		case latestOllamaReleaseURL:
			return respond(apiDelay, http.StatusForbidden, http.Header{"X-Ratelimit-Remaining": {"0"}}, "")
		case "https://github.com/ollama/ollama/releases/latest":
			return respond(4*time.Second, http.StatusFound, http.Header{"Location": {"/ollama/ollama/releases/tag/v1.1.0"}}, "")
		case "https://github.com/ollama/ollama/releases/expanded_assets/v1.1.0":
			const name = "ollama.zip"
			row := releaseAssetRow("/ollama/ollama/releases/download/v1.1.0/"+name, name, "sha256:"+strings.Repeat("a", 64))
			return respond(assetDelay, http.StatusOK, nil, row)
		default:
			return nil, fmt.Errorf("unexpected URL %s", req.URL)
		}
	}
}

func TestGitHubRelease_SharesPublicReleaseAfterSlowQuotaResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
		// The API takes three seconds. The public redirect and asset list take four each.
		feed := slowOllamaRelease(3*time.Second, 4*time.Second)
		var requests atomic.Int32
		e.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests.Add(1)
			return feed(req)
		})
		start := time.Now()
		var first *githubRelease
		var firstErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			first, firstErr = e.latestGitHubRelease(t.Context(), "ollama/ollama")
		}()
		synctest.Wait()

		second, err := e.latestGitHubRelease(t.Context(), "ollama/ollama")
		<-done

		require.NoError(t, firstErr)
		require.NoError(t, err)
		require.NotNil(t, first)
		assert.Equal(t, "v1.1.0", first.Tag)
		require.Len(t, first.Assets, 1)
		assert.Equal(t, "sha256:"+strings.Repeat("a", 64), first.Assets[0].Digest)
		assert.Equal(t, first, second)
		assert.Equal(t, int32(3), requests.Load(), "both callers should share one API request, redirect and asset list")
		assert.Equal(t, 11*time.Second, time.Since(start))
	})
}

func TestGitHubRelease_CountsQueueTimeTowardTheOverallLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
		e.client.Transport = slowOllamaRelease(3*time.Second, 8*time.Second)
		start := time.Now()
		first := make(chan error, 1)
		go func() {
			_, err := e.latestGitHubRelease(t.Context(), "ollama/ollama")
			first <- err
		}()
		synctest.Wait()

		// The first check takes 13 seconds. The waiter has seven seconds left
		// to retry the public lookup using the cached quota response.
		release, err := e.latestGitHubRelease(t.Context(), "ollama/ollama")

		var firstLimit, secondLimit *githubRateLimit
		require.ErrorAs(t, <-first, &firstLimit)
		require.ErrorAs(t, err, &secondLimit)
		assert.Equal(t, firstLimit.retryAt, secondLimit.retryAt)
		assert.ErrorContains(t, err, context.DeadlineExceeded.Error())
		assert.Nil(t, release)
		assert.Equal(t, 20*time.Second, time.Since(start))
	})
}

func TestGitHubRelease_BoundsTheAPILookupBeforeRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
		e.client.Transport = slowOllamaRelease(11*time.Second, time.Second)
		start := time.Now()

		release, err := e.latestGitHubRelease(t.Context(), "ollama/ollama")

		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Nil(t, release)
		assert.Equal(t, 10*time.Second, time.Since(start))
	})
}

func TestGitHubRelease_BoundsTheEntirePublicLookup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deadline time.Duration
		elapsed  time.Duration
	}{
		{"redirect and assets share ten seconds after the API", time.Minute, 13 * time.Second},
		{"caller deadline expires during asset lookup", 8 * time.Second, 8 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
				e.client.Transport = slowOllamaRelease(3*time.Second, 8*time.Second)
				ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
				defer cancel()
				start := time.Now()

				release, err := e.latestGitHubRelease(ctx, "ollama/ollama")

				var limit *githubRateLimit
				require.ErrorAs(t, err, &limit)
				assert.True(t, limit.primary)
				assert.ErrorContains(t, err, context.DeadlineExceeded.Error())
				assert.Nil(t, release)
				assert.Equal(t, tc.elapsed, time.Since(start))
			})
		})
	}
}

func TestGitHubRelease_CancelsPublicLookupWithCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
		e.client.Transport = slowOllamaRelease(3*time.Second, 4*time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		time.AfterFunc(8*time.Second, cancel)

		release, err := e.latestGitHubRelease(ctx, "ollama/ollama")

		assert.Nil(t, release)
		assert.ErrorContains(t, err, context.Canceled.Error())
		assert.Equal(t, 8*time.Second, time.Since(start))
	})
}

func TestGitHubRelease_ChecksBothWindowsPackagesDuringSharedQuotaExhaustion(t *testing.T) {
	e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
	const server = "llama-b12977-bin-win-cuda-12.4-x64.zip"
	const runtime = "cudart-llama-bin-win-cuda-12.4-x64.zip"
	const archive = "ollama-windows-amd64.zip"
	const llamaPath = "/ggml-org/llama.cpp/releases/download/b12977/"
	const ollamaPath = "/ollama/ollama/releases/download/v1.1.0/"
	serverDigest, runtimeDigest, archiveDigest := strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)
	var apiCalls, publicCalls int
	e.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "api.github.com" {
			apiCalls++
			headers := make(http.Header)
			headers.Set("X-RateLimit-Remaining", "0")
			headers.Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
			return releaseAPIResponse(http.StatusForbidden, headers, "")
		}
		require.Equal(t, "github.com", req.URL.Host)
		publicCalls++
		switch req.URL.Path {
		case "/ggml-org/llama.cpp/releases/latest/download/nightly-tag.txt":
			return releaseAPIResponse(http.StatusOK, nil, "b12977")
		case "/ggml-org/llama.cpp/releases/expanded_assets/b12977":
			return releaseAPIResponse(http.StatusOK, nil, "<ul>"+releaseAssetRow(llamaPath+server, server, "sha256:"+serverDigest)+releaseAssetRow(llamaPath+runtime, runtime, "sha256:"+runtimeDigest)+"</ul>")
		case "/ollama/ollama/releases/latest":
			require.Equal(t, http.MethodHead, req.Method)
			return releaseAPIResponse(http.StatusFound, http.Header{"Location": {"/ollama/ollama/releases/tag/v1.1.0"}}, "")
		case "/ollama/ollama/releases/expanded_assets/v1.1.0":
			return releaseAPIResponse(http.StatusOK, nil, "<ul>"+releaseAssetRow(ollamaPath+archive, archive, "sha256:"+archiveDigest)+"</ul>")
		default:
			return nil, fmt.Errorf("unexpected path %s", req.URL.Path)
		}
	})
	const pinURL = llamaReleasesURL + "/download/b11146/"
	inst := &Install{Artifacts: []InstallArtifact{
		pinnedArtifact("server", pinURL+"llama-b11146-bin-win-cuda-12.4-x64.zip", nil),
		pinnedArtifact("cudart", pinURL+runtime, nil),
	}, Run: []string{"unpack"}}
	target, update, err := e.llamaUpdateRelease(t.Context(), 11146, inst)
	require.NoError(t, err)
	require.Equal(t, llamaBuild(12977), target)
	assert.Equal(t, serverDigest, update.Artifacts[0].SHA256)
	assert.Equal(t, runtimeDigest, update.Artifacts[1].SHA256)

	release, err := e.latestOllamaRelease(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "1.1.0", release.Version)
	fetch, err := release.archiveFor(&Install{Fetch: &Fetch{URL: "https://ollama.com/download/" + archive}, Run: []string{"unpack"}})
	require.NoError(t, err)
	assert.Equal(t, &Fetch{URL: "https://github.com" + ollamaPath + archive, SHA256: archiveDigest}, fetch)
	_, err = e.latestOllamaRelease(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, apiCalls, "the second engine observes the shared API backoff")
	assert.Equal(t, 4, publicCalls, "a repeat lookup uses the checksummed release cache")
}

func TestPublicReleaseAssets_RejectsUnverifiedMetadata(t *testing.T) {
	const path = "/ollama/ollama/releases/download/v1.1.0/ollama.zip"
	const name = "ollama.zip"
	digest := "sha256:" + strings.Repeat("f", 64)
	row := releaseAssetRow(path, name, digest)
	for _, tc := range []struct{ name, rows string }{
		{"unrecognized response", "<p>unavailable</p>"},
		{"digest missing", releaseAssetRow(path, name, "")},
		{"invalid digest", releaseAssetRow(path, name, "sha256:abc")},
		{"digest belongs to another asset", releaseAssetRow(path, "other.zip", digest)},
		{"download URL outside the selected release", releaseAssetRow("https://example.org/ollama.zip", name, digest)},
		{"duplicate release asset", row + row},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assets, err := publicReleaseAssets(strings.NewReader("<ul>"+tc.rows+"</ul>"), "ollama/ollama", "v1.1.0")
			require.Error(t, err)
			assert.Nil(t, assets)
		})
	}
}

func TestPublicGitHubRelease_RejectsLatestRedirectsOutsideTheOllamaRelease(t *testing.T) {
	e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
	calls := 0
	e.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return releaseAPIResponse(http.StatusFound, http.Header{"Location": {"https://example.org/ollama/ollama/releases/tag/v1.1.0"}}, "")
	})
	release, err := e.publicGitHubRelease(t.Context(), "ollama/ollama", "latest")
	require.ErrorContains(t, err, "unexpected latest release location")
	assert.Nil(t, release)
	assert.Equal(t, 1, calls)
}

func TestPublicGitHubRelease_ValidatesMetalReleaseAndWheelDuringQuotaExhaustion(t *testing.T) {
	const repo = "vllm-project/vllm"
	const base = "https://github.com/" + repo + "/releases/"
	const tag = "v0.34.0"
	const wheel = "vllm-0.34.0+cpu-cp38-abi3-macosx_11_0_arm64.whl"
	digest := "sha256:" + strings.Repeat("a", 64)
	assetPath := "/" + repo + "/releases/download/" + tag + "/" + strings.ReplaceAll(wheel, "+", "%2B")
	fragment := `<include-fragment src="` + base + "expanded_assets/" + tag + `"></include-fragment>`
	for _, tc := range []struct {
		name, header string
		status       int
		prerelease   bool
	}{
		{"stable tag with a checksummed wheel", fragment, http.StatusOK, false},
		{"stable-looking tag marked as prerelease", fragment + `<span class="Label">Pre-release</span>`, http.StatusOK, true},
		{"missing tag", "", http.StatusNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
			e.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.String() {
				case "https://api.github.com/repos/" + repo + "/releases/tags/" + tag:
					return releaseAPIResponse(http.StatusForbidden, http.Header{"X-Ratelimit-Remaining": {"0"}}, "")
				case base + "tag/" + tag:
					return releaseAPIResponse(tc.status, nil, tc.header)
				case base + "expanded_assets/" + tag:
					require.False(t, tc.prerelease)
					return releaseAPIResponse(http.StatusOK, nil, releaseAssetRow(assetPath, wheel, digest))
				default:
					return nil, fmt.Errorf("unexpected URL %s", req.URL)
				}
			})
			release, err := e.githubRelease(t.Context(), repo, "tags/"+tag)
			if tc.status == http.StatusNotFound {
				require.ErrorIs(t, err, errGitHubReleaseMissing)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.prerelease, release.Prerelease)
			if !tc.prerelease {
				assert.Equal(t, []githubReleaseAsset{{Name: wheel, Digest: digest, BrowserDownloadURL: "https://github.com" + assetPath}}, release.Assets)
			}
		})
	}
}

func TestPublicGitHubRelease_UsesTheStableTagForExternalVLLM(t *testing.T) {
	for _, repo := range []string{"vllm-project/vllm", "vllm-project/vllm-metal"} {
		t.Run(repo, func(t *testing.T) {
			e := newTestExecutor(t, testEngineManifest(fakeEngineBin))
			e.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "api.github.com" {
					return releaseAPIResponse(http.StatusTooManyRequests, http.Header{"X-Ratelimit-Remaining": {"0"}}, "")
				}
				require.Equal(t, http.MethodHead, req.Method)
				require.Equal(t, "/"+repo+"/releases/latest", req.URL.Path)
				return releaseAPIResponse(http.StatusFound, http.Header{"Location": {"/" + repo + "/releases/tag/v0.34.0"}}, "")
			})
			release, err := e.latestGitHubRelease(t.Context(), repo)
			require.NoError(t, err)
			assert.Equal(t, "v0.34.0", release.Tag)
		})
	}
}

func TestPublicReleaseAssets_AcceptsATagWithOnlySourceArchives(t *testing.T) {
	const archive = "/vllm-project/vllm/archive/refs/tags/v0.33.0"
	html := `<ul><li><a href="` + archive + `.zip">Source (zip)</a></li><li><a href="` + archive + `.tar.gz">Source (tar.gz)</a></li></ul>`
	assets, err := publicReleaseAssets(strings.NewReader(html), "vllm-project/vllm", "v0.33.0")
	require.NoError(t, err)
	assert.Empty(t, assets)
}
