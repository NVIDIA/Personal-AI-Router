// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

const vllmCheckTimeout = 3 * time.Minute
const vllmMinCUDA = 130

const vllmCompatibilityID = "engine-manager:vllm-update-compatibility"

// Keep the hash-locked dependencies with the offer on the node that owns it.
type vllmPlan struct {
	requiredCUDA int // Minimum supported driver capability for this Linux wheel; zero on Metal.
	version      string
	requirements string
	metalWheels  []string // Verified roots whose source dependencies need an explicit update.
}
type vllmWheel struct {
	Filename string
	URL      string
	Digests  struct{ SHA256 string }
	Yanked   bool
}
type vllmPlatform struct {
	tags  []string
	cuda  int // NVIDIA's major * 10 + minor (cu132 is CUDA 13.2).
	metal bool
}

type vllmIncompatible struct{ reason string }

func (e *vllmIncompatible) Error() string { return e.reason }

func vllmPlatformFor(ctx context.Context, python string) (vllmPlatform, error) {
	var host vllmPlatform
	host.metal = runtime.GOOS == "darwin"
	// Use the actual interpreter's PEP 425 tags, including glibc and macOS deployment targets.
	out, err := exec.CommandContext(ctx, python, "-I", "-c", "from packaging.tags import sys_tags; print(' '.join(map(str, sys_tags())))").Output()
	if err != nil {
		return host, fmt.Errorf("read vLLM Python wheel compatibility: %w", err)
	}
	host.tags = strings.Fields(string(out))
	if !host.metal {
		out, err = exec.CommandContext(ctx, "nvidia-smi", "-q").Output()
		if err != nil {
			return host, &vllmIncompatible{"Could not read NVIDIA driver CUDA support from nvidia-smi."}
		}
		match := cudaDriverVersion.FindStringSubmatch(string(out))
		if match == nil {
			return host, &vllmIncompatible{"The NVIDIA driver did not report its supported CUDA version."}
		}
		major, _ := strconv.Atoi(match[1])
		minor, _ := strconv.Atoi(match[2])
		host.cuda = major*10 + minor
		if host.cuda < vllmMinCUDA {
			return host, &vllmIncompatible{"PAIR’s Linux vLLM installer requires an NVIDIA driver supporting CUDA 13 or newer."}
		}
	}
	return host, nil
}

var cudaDriverVersion = regexp.MustCompile(`(?im)^\s*CUDA (?:UMD )?Version\s*:\s*([0-9]{1,2})\.([0-9])\b`)
var stableVLLM = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:\.post[0-9]+)?$`)

func (e *Executor) managedVLLMPlan(ctx context.Context, st *engineState, bin string, installed vllmVersions) (*vllmPlan, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://pypi.org/pypi/vllm/json", nil)
	if err != nil {
		return nil, "", err
	}
	var index struct{ Releases map[string][]vllmWheel }
	if err = readEngineVersionJSON(e.client, req, &index); err != nil {
		return nil, "", fmt.Errorf("check vLLM releases: %w", err)
	}
	if len(index.Releases) == 0 {
		return nil, "", errors.New("PyPI returned no vLLM release metadata")
	}
	var versions []string
	for version, wheels := range index.Releases {
		if !stableVLLM.MatchString(version) || !slices.ContainsFunc(wheels, func(w vllmWheel) bool { return !w.Yanked }) {
			continue
		}
		older, err := installed.olderPackage(version, runtime.GOOS == "darwin")
		if err != nil {
			return nil, "", err
		}
		if older != "" {
			versions = append(versions, version)
		}
	}
	slices.SortFunc(versions, func(a, b string) int {
		ka, _ := vllmVersionKey(a)
		kb, _ := vllmVersionKey(b)
		return slices.Compare(kb[:], ka[:])
	})
	if len(versions) == 0 {
		return nil, "", nil
	}
	python, err := vllmPython(bin)
	if err != nil {
		return nil, "", err
	}
	host, err := vllmPlatformFor(ctx, python)
	var incompatible *vllmIncompatible
	if errors.As(err, &incompatible) {
		return nil, incompatible.reason, nil
	}
	if err != nil {
		return nil, "", err
	}
	var blocked string
	for _, v := range versions {
		args, requiredCUDA, err := e.vllmWheelRequirements(ctx, v, host, index.Releases[v])
		plan := &vllmPlan{version: v, requiredCUDA: requiredCUDA}
		if err == nil {
			uv := filepath.Join(st.installDir, "uv", "uv")
			plan.requirements, err = compileVLLMRequirements(ctx, uv, python, v, args)
			if host.metal && errors.Is(err, errMetalSourceMetadata) {
				// Never run source build hooks in a scheduled check. Validate the
				// wheel pair now and finish resolution before interrupting service.
				plan.metalWheels = args
				plan.requirements, err = compileVLLMRequirements(ctx, uv, python, v, args, "--no-deps")
			}
		}
		if err == nil {
			return plan, blocked, nil
		}
		if !errors.As(err, &incompatible) {
			return nil, "", err
		}
		if blocked == "" {
			blocked = fmt.Sprintf("vLLM %s: %s", v, incompatible.reason)
		}
	}
	return nil, blocked, nil
}

var errMetalSourceMetadata = errors.New("Metal source dependencies require build metadata")
var metalSourceRequirement = regexp.MustCompile(`^(?:mlx-lm @ git\+https://github\.com/ml-explore/mlx-lm|mlx-vlm @ git\+https://github\.com/Blaizzy/mlx-vlm)@[a-f0-9]{40}$`)

// Use uv from the managed installation to solve dependencies for its Python.
// Binary-only resolution prevents a background check from running package builds.
func compileVLLMRequirements(ctx context.Context, uv, python, version string, requirements []string, options ...string) (string, error) {
	args := []string{"--no-config", "pip", "compile", "--python", python, "--default-index", "https://pypi.org/simple", "--only-binary", ":all:", "--generate-hashes", "--no-annotate", "--no-header"}
	cmd := exec.CommandContext(ctx, uv, append(append(args, options...), "-")...)
	inputs := requirements
	// PyPI serves standalone metadata by package name. Resolving the URL
	// directly could download a GPU wheel during an idle background check.
	if len(requirements) == 1 {
		inputs = []string{"vllm==" + version}
	}
	cmd.Stdin = strings.NewReader(strings.Join(inputs, "\n") + "\n")
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		var failure *exec.ExitError
		if errors.As(err, &failure) {
			msg := string(failure.Stderr)
			for _, line := range strings.Split(msg, "\n") {
				dep, ok := strings.CutPrefix(line, "error: Failed to download and build `")
				if ok && metalSourceRequirement.MatchString(strings.TrimSuffix(dep, "`")) && strings.Contains(msg, "Building source distributions for") {
					return "", errMetalSourceMetadata
				}
			}
			if strings.Contains(msg, "No solution found") || strings.Contains(msg, "Building source distributions for") {
				return "", &vllmIncompatible{"The Python package dependencies cannot be resolved together on this node."}
			}
		}
		return "", fmt.Errorf("resolve vLLM package dependencies: %w", err)
	}
	lock := strings.TrimSpace(string(out))
	// Restrict each engine package to the wheel whose platform and digest we checked.
	lines := strings.Split(strings.ReplaceAll(lock, " \\\n", " "), "\n")
	for _, req := range requirements {
		dist, _, direct := strings.Cut(req, " @ ")
		if !direct {
			continue
		}
		_, digest, ok := strings.Cut(req, "#sha256=")
		if !ok || !sha256Re.MatchString(digest) {
			return "", errors.New("invalid vLLM wheel digest")
		}
		found := false
		for i, line := range lines {
			if !strings.HasPrefix(line, dist+" @ ") && !strings.HasPrefix(line, dist+"=="+version+" ") {
				continue
			}
			if !slices.Contains(strings.Fields(line), "--hash=sha256:"+digest) {
				return "", errors.New("resolved vLLM wheel checksum differs from release metadata")
			}
			lines[i] = req + " --hash=sha256:" + digest
			found = true
			break
		}
		if !found {
			return "", fmt.Errorf("vLLM dependency resolution omitted %s", dist)
		}
	}
	return strings.Join(lines, "\n"), nil
}

func wheelMatches(name, prefix string, tags []string) bool {
	suffix, ok := strings.CutPrefix(name, prefix+"-")
	tag, okWheel := strings.CutSuffix(suffix, ".whl")
	if !ok || !okWheel {
		return false
	}
	python, rest, ok := strings.Cut(tag, "-")
	if !ok {
		return false
	}
	abi, platform, ok := strings.Cut(rest, "-")
	if !ok {
		return false
	}
	// A wheel may compress multiple platform or interpreter tags with dots.
	for _, py := range strings.Split(python, ".") {
		for _, a := range strings.Split(abi, ".") {
			for _, osTag := range strings.Split(platform, ".") {
				if slices.Contains(tags, py+"-"+a+"-"+osTag) {
					return true
				}
			}
		}
	}
	return false
}

func (e *Executor) vllmWheelRequirements(ctx context.Context, v string, host vllmPlatform, wheels []vllmWheel) ([]string, int, error) {
	if host.metal {
		inputs, err := e.vllmMetalRequirements(ctx, v, host.tags)
		return inputs, 0, err
	}

	for _, w := range wheels {
		if w.Yanked || !wheelMatches(w.Filename, "vllm-"+v, host.tags) {
			continue
		}
		u, err := url.Parse(w.URL)
		if err != nil || u.Scheme != "https" || u.Host != "files.pythonhosted.org" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || path.Base(u.Path) != w.Filename || !sha256Re.MatchString(w.Digests.SHA256) {
			return nil, 0, errors.New("invalid vLLM wheel URL or SHA-256 from PyPI")
		}
		requiredCUDA, err := e.vllmWheelCUDA(ctx, v, w.Filename, host.cuda)
		if err != nil {
			return nil, 0, err
		}
		return []string{"vllm @ " + w.URL + "#sha256=" + w.Digests.SHA256}, max(vllmMinCUDA, requiredCUDA), nil
	}
	return nil, 0, &vllmIncompatible{"PyPI has no matching Linux wheel for this CPU architecture, Python and glibc version."}
}

func (e *Executor) vllmMetalRequirements(ctx context.Context, v string, tags []string) ([]string, error) {
	var inputs []string
	for _, p := range []struct{ repo, prefix, dist string }{{"vllm-project/vllm-metal", "vllm_metal-" + v, "vllm-metal"}, {"vllm-project/vllm", "vllm-" + v + "+cpu", "vllm"}} {
		release, err := e.githubRelease(ctx, p.repo, "tags/v"+v)
		if errors.Is(err, errGitHubReleaseMissing) {
			return nil, &vllmIncompatible{"A matching stable vLLM core and Metal plugin release is unavailable."}
		}
		if err != nil {
			return nil, err
		}
		if release.Prerelease {
			return nil, &vllmIncompatible{"The matching macOS release is a prerelease."}
		}
		var input string
		for _, a := range release.Assets {
			if !wheelMatches(a.Name, p.prefix, tags) {
				continue
			}
			base := "https://github.com/" + p.repo + "/releases/download/v" + v + "/"
			// GitHub may encode the '+' in the browser download URL.
			if a.BrowserDownloadURL != base+a.Name && a.BrowserDownloadURL != base+strings.ReplaceAll(a.Name, "+", "%2B") {
				continue
			}
			fetch, err := githubReleaseAssetFetch(release.Assets, a.Name, a.BrowserDownloadURL)
			if err != nil {
				return nil, err
			}
			input = p.dist + " @ " + fetch.URL + "#sha256=" + fetch.SHA256
			break
		}
		if input == "" {
			return nil, &vllmIncompatible{"The release has no matching core and Metal wheels for this Mac’s Python and macOS version."}
		}
		inputs = append(inputs, input)
	}
	return inputs, nil
}

// Compare the default wheel's URL with the vendor's CUDA-specific indexes.
// A filename alone does not identify which toolkit built PyPI's default wheel.
func (e *Executor) vllmWheelCUDA(ctx context.Context, v, name string, cuda int) (int, error) {
	base := "https://wheels.vllm.ai/" + v + "/"
	platforms, err := e.vllmIndexLinks(ctx, base)
	if err != nil {
		return 0, err
	}
	defaults, err := e.vllmIndexLinks(ctx, base+"vllm/")
	if err != nil {
		return 0, err
	}
	var wheel string
	for _, u := range defaults {
		if path.Base(u.Path) == name {
			wheel = u.String()
			break
		}
	}
	var variants []int
	for _, u := range platforms {
		variant, ok := strings.CutPrefix(u.String(), base+"cu")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSuffix(variant, "/"))
		if err != nil || "cu"+strconv.Itoa(n)+"/" != strings.TrimPrefix(u.String(), base) {
			continue
		}
		variants = append(variants, n)
	}
	// Several indexes can point to the same artifact. Keep the lowest
	// published CUDA variant that actually contains the selected wheel.
	slices.Sort(variants)
	var available []string
	for _, n := range variants {
		available = append(available, fmt.Sprintf("%d.%d", n/10, n%10))
		if n > cuda || wheel == "" {
			continue
		}
		files, err := e.vllmIndexLinks(ctx, fmt.Sprintf("%scu%d/vllm/", base, n))
		var missing *vllmIncompatible
		if errors.As(err, &missing) {
			continue // This variant has no vLLM wheel index.
		}
		if err != nil {
			return 0, err
		}
		if slices.ContainsFunc(files, func(link *url.URL) bool { return link.String() == wheel }) {
			return n, nil
		}
	}
	if len(available) == 0 {
		return 0, &vllmIncompatible{"Upstream has not identified a CUDA build for this release."}
	}
	return 0, &vllmIncompatible{fmt.Sprintf("The driver supports CUDA %d.%d. The default wheel could not be matched to a supported toolkit (published CUDA variants: %s).", cuda/10, cuda%10, strings.Join(available, ", "))}
}

func (e *Executor) vllmIndexLinks(ctx context.Context, endpoint string) ([]*url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, &vllmIncompatible{"Upstream has not published a CUDA wheel index for this release."}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("vLLM wheel index: HTTP %d", resp.StatusCode)
	}
	doc, err := html.Parse(http.MaxBytesReader(nil, resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var links []*url.URL
	for n := range doc.Descendants() {
		if n.Type != html.ElementNode || n.Data != "a" {
			continue
		}
		for _, a := range n.Attr {
			if a.Key != "href" {
				continue
			}
			u, err := req.URL.Parse(a.Val)
			if err == nil && u.Scheme == "https" && u.Host == "wheels.vllm.ai" {
				links = append(links, u)
			}
		}
	}
	return links, nil
}
