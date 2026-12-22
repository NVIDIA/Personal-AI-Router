// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"

	"nvpair-shared/engines"
)

const engineUpdateCheckTimeout = 20 * time.Second
const githubReleasePhaseTimeout = 10 * time.Second

type engineUpdateSnapshot struct {
	binPath     string
	processPath string
	port        int
	running     bool
	adopted     bool
}

var errGitHubReleaseMissing = errors.New("GitHub release not found")
var errUpdateCheckDeferred = errors.New("update check deferred")

type githubReleaseAsset struct {
	Name               string `json:"name"`
	Digest             string `json:"digest"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type githubRelease struct {
	Tag        string               `json:"tag_name"`
	Assets     []githubReleaseAsset `json:"assets"`
	Draft      bool                 `json:"draft"`
	Prerelease bool                 `json:"prerelease"`
}

// Each upstream has one entry. A new tagged release replaces the old entry.
// The gate lets concurrent clients share a lookup and cancel their own wait.
type cachedGitHubRelease struct {
	gate    chan struct{}
	ref     string
	release *githubRelease
	expires time.Time
}

// A version probe can read a local executable or listener and then wait on a
// remote release feed. Keep that I/O outside the lifecycle lock and discard
// the result if the installation changed while the check was in flight.
func (e *Executor) checkInstalledEngineUpdate(
	ctx context.Context,
	engine string,
	check func(context.Context, *engineState, engineUpdateSnapshot) (*EngineUpdateInfo, error),
) (info *EngineUpdateInfo, checkErr error) {
	manifest, ok := e.reg.Get(engine)
	if !ok {
		return nil, nil
	}
	if _, ok := manifest.HostPlatform(); !ok {
		return nil, nil
	}
	timeout := engineUpdateCheckTimeout
	switch {
	case engine == engines.NameVLLM:
		// Resolving Python dependencies may need several metadata requests.
		timeout = vllmCheckTimeout
	case engine == engines.NameLlamaCPP && runtime.GOOS == "darwin":
		// A stopped installation must report its build before release lookup starts.
		timeout += macLlamaBuildTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	st, err := e.state(engine)
	if err != nil {
		return nil, err
	}
	st.mu.Lock()
	st.updateCheckGen++
	gen := st.updateCheckGen
	installGen := st.installGen
	busy := st.opDone != nil
	st.mu.Unlock()
	defer func() {
		if ctx.Err() == nil {
			e.recordUpdate(engine, st, gen, installGen, info, checkErr)
		}
	}()
	if busy {
		return nil, fmt.Errorf("%s is changing state: %w", engine, errUpdateCheckDeferred)
	}
	_, err = e.statusWithContext(probeCtx, engine, 0, true)
	st.mu.Lock()
	if st.opDone != nil {
		st.mu.Unlock()
		return nil, fmt.Errorf("%s is changing state: %w", engine, errUpdateCheckDeferred)
	}
	if err != nil {
		st.mu.Unlock()
		return nil, err
	}
	// Presence reconciliation can adopt a retained daemon. Publish against
	// the installation as observed, including any change in eligibility.
	installGen = st.installGen
	if !st.installed {
		st.mu.Unlock()
		return nil, nil
	}
	snapshot := engineUpdateSnapshot{binPath: st.binPath, port: st.port, running: st.running, adopted: st.adopted}
	if st.proc != nil {
		snapshot.processPath = st.proc.cmd.Path
	}
	revision := st.revision
	st.mu.Unlock()

	result, err := check(probeCtx, st, snapshot)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.revision != revision || st.installGen != installGen {
		return nil, fmt.Errorf("%s changed during the update check: %w", engine, errUpdateCheckDeferred)
	}
	return result, err
}

func readEngineVersionJSON(client *http.Client, req *http.Request, result any) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(result)
}

// Use the node's original loopback port. A PAIR proxy marks identity probes
// as unsupported, and a redirect could supply a different engine's version.
func (e *Executor) readRunningEngineVersion(ctx context.Context, port int, path string, result any) error {
	endpoint := url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port), Path: path}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set(engineIdentityProbeHeader, "1")
	client := *e.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return readEngineVersionJSON(&client, req, result)
}

func (e *Executor) latestGitHubRelease(ctx context.Context, repo string) (*githubRelease, error) {
	return e.githubRelease(ctx, repo, "latest")
}

// Providers choose their upstream repository. A provider that resolves an
// exact vendor-recommended tag may accept a release GitHub labels prerelease.
func (e *Executor) githubRelease(ctx context.Context, repo, ref string) (*githubRelease, error) {
	tag, tagged := strings.CutPrefix(ref, "tags/")
	if ref != "latest" && (!tagged || tag == "" || tag == "." || tag == ".." || url.PathEscape(tag) != tag) {
		return nil, fmt.Errorf("invalid GitHub release reference %q", ref)
	}
	// A concurrent caller can wait for both the API and public lookup.
	// Time spent waiting still counts toward its overall deadline.
	ctx, cancel := context.WithTimeout(ctx, 2*githubReleasePhaseTimeout)
	defer cancel()
	e.mu.Lock()
	entry := e.githubReleases[repo]
	if entry == nil {
		entry = &cachedGitHubRelease{gate: make(chan struct{}, 1)}
		e.githubReleases[repo] = entry
	}
	e.mu.Unlock()
	select {
	case entry.gate <- struct{}{}:
		defer func() { <-entry.gate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if entry.ref == ref && time.Now().Before(entry.expires) {
		return entry.release, nil
	}
	apiCtx, cancelAPI := context.WithTimeout(ctx, githubReleasePhaseTimeout)
	release, err := e.githubAPIRelease(apiCtx, repo, ref)
	cancelAPI()
	var limit *githubRateLimit
	publicSource := (repo == "ollama/ollama" && ref == "latest") || (repo == "ggml-org/llama.cpp" && tagged) || isVLLMReleaseRepo(repo)
	if publicSource && errors.As(err, &limit) && limit.primary {
		var publicErr error
		publicCtx, cancelPublic := context.WithTimeout(ctx, githubReleasePhaseTimeout)
		release, publicErr = e.publicGitHubRelease(publicCtx, repo, ref)
		cancelPublic()
		if errors.Is(publicErr, errGitHubReleaseMissing) {
			return nil, publicErr
		}
		if publicErr != nil {
			return nil, fmt.Errorf("%w (public release metadata unavailable: %v)", err, publicErr)
		}
		err = nil
	}
	if err != nil {
		return nil, err
	}
	if release.Tag == "" || release.Draft || (!tagged && release.Prerelease) || (tagged && release.Tag != tag) {
		return nil, fmt.Errorf("%s did not return the requested release %q", repo, ref)
	}
	// The vendor's stable pointer is still read on each llama.cpp check.
	// Reuse its exact build and checksums through the six-hour check window.
	ttl := 15 * time.Minute
	if tagged {
		ttl = 6 * time.Hour
	}
	entry.ref, entry.release, entry.expires = ref, release, time.Now().Add(ttl)
	return entry.release, nil
}

type githubRateLimit struct {
	retryAt          time.Time
	primary          bool
	secondaryBackoff time.Duration // Delay for consecutive secondary limits without a server deadline.
}

// The deadline travels as Unix milliseconds so each desktop can display it locally.
func githubUpdateRetryAt(err error) int64 {
	var limit *githubRateLimit
	if errors.As(err, &limit) {
		return limit.retryAt.UnixMilli()
	}
	return 0
}

func (limit *githubRateLimit) Error() string {
	return fmt.Sprintf("GitHub's API rate limit was reached. Retry after %s", limit.retryAt.UTC().Format(time.RFC1123))
}

func (e *Executor) githubAPIRelease(ctx context.Context, repo, ref string) (*githubRelease, error) {
	e.mu.Lock()
	previous := e.githubLimit
	e.mu.Unlock()
	if time.Now().Before(previous.retryAt) {
		return nil, &previous
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+repo+"/releases/"+ref, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("check %s releases: %w", repo, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if limit, limited := githubResponseLimit(resp, previous.secondaryBackoff); limited {
			e.mu.Lock()
			// A concurrent secondary limit takes precedence over using the public feed.
			if time.Now().Before(e.githubLimit.retryAt) {
				limit.primary = limit.primary && e.githubLimit.primary
				limit.secondaryBackoff = max(limit.secondaryBackoff, e.githubLimit.secondaryBackoff)
				if e.githubLimit.retryAt.After(limit.retryAt) {
					limit.retryAt = e.githubLimit.retryAt
				}
			}
			e.githubLimit = limit
			e.mu.Unlock()
			return nil, fmt.Errorf("check %s releases: HTTP %d: %w", repo, resp.StatusCode, &limit)
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%s %s: %w", repo, ref, errGitHubReleaseMissing)
		}
		if resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("GitHub denied access to %s release metadata (HTTP 403). Check this node's access to api.github.com", repo)
		}
		return nil, fmt.Errorf("check %s releases: HTTP %d", repo, resp.StatusCode)
	}
	var release githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&release); err != nil {
		return nil, fmt.Errorf("check %s releases: %w", repo, err)
	}
	if previous.secondaryBackoff != 0 {
		e.mu.Lock()
		if e.githubLimit == previous {
			e.githubLimit = githubRateLimit{}
		}
		e.mu.Unlock()
	}
	return &release, nil
}

func githubResponseLimit(resp *http.Response, previousBackoff time.Duration) (githubRateLimit, bool) {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return githubRateLimit{}, false
	}
	now := time.Now()
	retry := resp.Header.Get("Retry-After")
	if seconds, err := strconv.ParseUint(retry, 10, 32); err == nil {
		return githubRateLimit{retryAt: now.Add(time.Duration(seconds) * time.Second)}, true
	}
	if at, err := http.ParseTime(retry); err == nil && at.After(now) {
		return githubRateLimit{retryAt: at}, true
	}
	var details struct{ Message string }
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&details)
	message := strings.ToLower(details.Message)
	exhausted := resp.Header.Get("X-RateLimit-Remaining") == "0"
	if !exhausted && resp.StatusCode == http.StatusForbidden && !strings.Contains(message, "rate limit") {
		return githubRateLimit{}, false
	}
	limit := githubRateLimit{primary: exhausted && retry == "" && !strings.Contains(message, "secondary")}
	if exhausted {
		if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && reset > now.Unix() {
			limit.retryAt = time.Unix(reset, 0)
			return limit, true
		}
	}
	delay := updateRetryInterval
	if !limit.primary {
		delay = min(max(delay, 2*previousBackoff), updateCheckInterval)
		limit.secondaryBackoff = delay
	}
	limit.retryAt = now.Add(delay)
	return limit, true
}
