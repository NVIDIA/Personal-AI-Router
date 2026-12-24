// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"nvpair-shared/engines"
)

const llamaReleasesURL = "https://github.com/ggml-org/llama.cpp/releases"

// The stable release contains a short text file pointing to the numbered build
// that actually publishes the binaries, including the CUDA runtime archives.
const latestLlamaBuildURL = llamaReleasesURL + "/latest/download/nightly-tag.txt"

const macLlamaBuildTimeout = 30 * time.Second

type llamaBuild int

func (b llamaBuild) tag() string { return "b" + strconv.Itoa(int(b)) }

func parseLlamaBuild(tag string) (llamaBuild, error) {
	build, err := strconv.Atoi(strings.TrimPrefix(tag, "b"))
	if err != nil || build <= 0 || llamaBuild(build).tag() != tag {
		return 0, errors.New("unrecognized llama.cpp build number")
	}
	return llamaBuild(build), nil
}

var llamaVersionLine = regexp.MustCompile(`(?m)^version: (?:[^\s]+ \(build ([0-9]+), commit [^()\s]+\)|([0-9]+) \([^()\s]+\))\r?$`)

func llamaBinaryBuild(ctx context.Context, binPath string) (llamaBuild, error) {
	timeout := 5 * time.Second
	if runtime.GOOS == "darwin" {
		// macOS can spend several seconds assessing a new executable and its libraries.
		timeout = macLlamaBuildTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, binPath, "--version")
	// A subprocess inheriting stdout or stderr must not keep a timed-out probe waiting.
	cmd.WaitDelay = time.Second
	if runtime.GOOS == "linux" {
		// The Linux release ships libllama and its CUDA libraries beside the
		// executable. A staged probe must load that copy of the libraries.
		libraries := filepath.Dir(binPath)
		if inherited := os.Getenv("LD_LIBRARY_PATH"); inherited != "" {
			libraries += string(os.PathListSeparator) + inherited
		}
		cmd.Env = processEnvironment(binPath, map[string]string{"LD_LIBRARY_PATH": libraries})
	}
	configureSysProcAttr(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return 0, fmt.Errorf("run llama-server --version: %w", ctx.Err())
		}
		if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			return 0, fmt.Errorf("llama-server --version timed out after %s: %w", timeout, context.DeadlineExceeded)
		}
		return 0, fmt.Errorf("run llama-server --version: %w", err)
	}
	match := llamaVersionLine.FindSubmatch(out)
	if match == nil {
		return 0, errors.New("llama-server --version did not report a build number")
	}
	return parseLlamaBuild("b" + string(match[1]) + string(match[2]))
}

func (e *Executor) latestLlamaBuild(ctx context.Context) (llamaBuild, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestLlamaBuildURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("check llama.cpp stable release: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 65))
	if err != nil {
		return 0, err
	}
	if len(data) > 64 {
		return 0, errors.New("invalid llama.cpp stable release pointer")
	}
	return parseLlamaBuild(strings.TrimSpace(string(data)))
}

func managedLlamaBinary(st *engineState, binPath string) bool {
	if !managedUpdateBinary(st, binPath) {
		return false
	}
	launch, err := launchForState(st, 0, false)
	if err != nil {
		return false
	}
	env := processEnvironment(binPath, launch.Env)
	if env == nil {
		env = os.Environ()
	}
	st.mu.Lock()
	proc := st.proc
	st.mu.Unlock()
	if proc != nil && !llamaModelsOutsideInstall(st, proc.cmd.Args, proc.cmd.Env) {
		return false
	}
	return llamaModelsOutsideInstall(st, launch.Args, env)
}

func llamaModelsOutsideInstall(st *engineState, args, env []string) bool {
	stores := []string{
		environmentValue(env, "LLAMA_CACHE"),
		environmentValue(env, "LLAMA_ARG_MODELS_DIR"),
		environmentValue(env, "LLAMA_ARG_MODEL"),
		environmentValue(env, "LLAMA_ARG_MODELS_PRESET"),
		environmentValue(env, "LLAMA_ARG_MMPROJ"),
	}
	for _, flag := range []string{"--models-dir", "--model", "-m", "--models-preset", "--mmproj", "-mm"} {
		if path, ok := launchFlagValue(args, flag); ok {
			stores = append(stores, path)
		}
	}
	return modelStoresOutsideInstall(st, stores...)
}

func (e *Executor) CheckLlamaCppUpdate(ctx context.Context) (*EngineUpdateInfo, error) {
	return e.checkInstalledEngineUpdate(ctx, engines.NameLlamaCPP, func(ctx context.Context, st *engineState, s engineUpdateSnapshot) (*EngineUpdateInfo, error) {
		if s.processPath != "" && !isOurEngineImage(s.processPath, s.binPath) {
			return nil, nil
		}
		var current llamaBuild
		var err error
		if s.running {
			var props struct {
				BuildInfo string `json:"build_info"`
			}
			if err := e.readRunningEngineVersion(ctx, s.port, "/props", &props); err != nil {
				return nil, err
			}
			tag, _, _ := strings.Cut(props.BuildInfo, "-")
			current, err = parseLlamaBuild(tag)
			if err != nil && s.adopted {
				// A server PAIR did not start need not report a numbered build:
				// llama.cpp built without Git metadata reports b0. There is no
				// release to compare, so there is no offer and no failed check.
				return nil, nil
			}
		} else {
			current, err = llamaBinaryBuild(ctx, s.binPath)
		}
		if err != nil {
			return nil, err
		}
		var installer *Install
		ownership := "external"
		if managedLlamaBinary(st, s.binPath) && (!s.adopted || retainedNativeUpdate(ctx, st, s.binPath, s.port)) {
			installer, ownership = st.bundledInstall, "managed"
		}
		target, _, err := e.llamaUpdateRelease(ctx, current, installer)
		if err != nil || target <= current {
			return nil, err
		}
		url := llamaReleasesURL + "/tag/" + target.tag()
		info := &EngineUpdateInfo{CurrentVersion: current.tag(), LatestVersion: target.tag(), ReleaseURL: url, InstallType: ownership}
		if installer == nil {
			info.DownloadURL = url
		}
		return info, nil
	})
}

// A managed update keeps the OS, architecture, engine variant and archive
// format of the bundled recipe, and the major version of its CUDA toolkit.
// When a build publishes no matching archives, the bundled checksummed build
// remains available to older installations.
func (e *Executor) llamaUpdateRelease(ctx context.Context, current llamaBuild, inst *Install) (llamaBuild, *Install, error) {
	latest, err := e.latestLlamaBuild(ctx)
	if err != nil || inst == nil {
		return latest, nil, err
	}
	pin, err := bundledLlamaBuild(inst)
	if err != nil || latest <= pin || current >= latest {
		return pin, inst, err
	}
	release, err := e.githubRelease(ctx, "ggml-org/llama.cpp", "tags/"+latest.tag())
	if err != nil {
		return 0, nil, err
	}
	candidate, err := llamaReleaseInstall(release.Assets, pin, latest, inst)
	if err != nil {
		slog.Info("no llama.cpp update for this platform; keeping the bundled build",
			"engine", engines.NameLlamaCPP, "bundled", pin.tag(), "latest", latest.tag(), "err", err)
		return pin, inst, nil
	}
	return latest, candidate, nil
}

// llama.cpp names a CUDA archive after the toolkit that built it, as in
// llama-b100-bin-win-cuda-13.5-arm64.zip. A platform can move to a newer
// toolkit between builds while the rest of the archive name stays the same.
var llamaCUDAToolkit = regexp.MustCompile(`-cuda-([0-9]+)\.([0-9]+)-`)

type cudaToolkit struct{ major, minor int }

func (v cudaToolkit) String() string { return strconv.Itoa(v.major) + "." + strconv.Itoa(v.minor) }

// splitLlamaCUDAName splits an archive name around its CUDA toolkit version.
// It reports false unless the name holds exactly one version in canonical form.
func splitLlamaCUDAName(name string) (prefix string, version cudaToolkit, suffix string, ok bool) {
	matches := llamaCUDAToolkit.FindAllStringSubmatchIndex(name, -1)
	if len(matches) != 1 {
		return "", cudaToolkit{}, "", false
	}
	m := matches[0]
	major, majorErr := strconv.Atoi(name[m[2]:m[3]])
	minor, minorErr := strconv.Atoi(name[m[4]:m[5]])
	version = cudaToolkit{major, minor}
	if majorErr != nil || minorErr != nil || version.String() != name[m[2]:m[5]] {
		return "", cudaToolkit{}, "", false
	}
	return name[:m[2]], version, name[m[5]:], true
}

// llamaReleaseInstall resolves every archive of the bundled recipe in a newer
// build, before an update is offered or downloaded. An archive without a CUDA
// version must exist under its renamed build. CUDA archives move together to
// the newest toolkit of the pinned major version, never older than the pin,
// that the release publishes for all of them: the server loads the CUDA runtime
// unpacked beside it, so both must come from the same toolkit.
func llamaReleaseInstall(assets []githubReleaseAsset, pin, latest llamaBuild, inst *Install) (*Install, error) {
	type archive struct {
		name, prefix, suffix string
		cuda                 bool
	}
	var archives []archive
	var pinned cudaToolkit
	usesCUDA := false
	addArchive := func(url string) error {
		name := strings.TrimPrefix(url, llamaReleasesURL+"/download/"+pin.tag()+"/")
		name = strings.ReplaceAll(name, "-"+pin.tag()+"-", "-"+latest.tag()+"-")
		prefix, version, suffix, ok := splitLlamaCUDAName(name)
		if !ok {
			archives = append(archives, archive{name: name})
			return nil
		}
		if usesCUDA && version != pinned {
			return fmt.Errorf("the bundled archives use CUDA %s and %s", pinned, version)
		}
		pinned, usesCUDA = version, true
		archives = append(archives, archive{name: name, prefix: prefix, suffix: suffix, cuda: true})
		return nil
	}
	if inst.Fetch != nil {
		if err := addArchive(inst.Fetch.URL); err != nil {
			return nil, err
		}
	}
	for _, artifact := range inst.Artifacts {
		if err := addArchive(artifact.URL); err != nil {
			return nil, err
		}
	}

	toolkits := []cudaToolkit{pinned}
	for _, asset := range assets {
		prefix, version, suffix, ok := splitLlamaCUDAName(asset.Name)
		if !ok || version.major != pinned.major || version.minor <= pinned.minor || slices.Contains(toolkits, version) {
			continue
		}
		if slices.ContainsFunc(archives, func(a archive) bool { return a.cuda && a.prefix == prefix && a.suffix == suffix }) {
			toolkits = append(toolkits, version)
		}
	}
	slices.SortFunc(toolkits, func(a, b cudaToolkit) int { return cmp.Compare(b.minor, a.minor) })

	resolve := func(toolkit cudaToolkit) (*Install, error) {
		fetches := make([]*Fetch, len(archives))
		for i, a := range archives {
			name := a.name
			if a.cuda {
				name = a.prefix + toolkit.String() + a.suffix
			}
			fetch, err := githubReleaseAssetFetch(assets, name, llamaReleasesURL+"/download/"+latest.tag()+"/"+name)
			if err != nil {
				return nil, err
			}
			fetches[i] = fetch
		}
		candidate := *inst
		if inst.Fetch != nil {
			candidate.Fetch, fetches = fetches[0], fetches[1:]
		}
		candidate.Artifacts = slices.Clone(inst.Artifacts)
		for i, fetch := range fetches {
			candidate.Artifacts[i].URL, candidate.Artifacts[i].SHA256 = fetch.URL, fetch.SHA256
		}
		return &candidate, nil
	}
	var newestErr error
	for _, toolkit := range toolkits {
		candidate, err := resolve(toolkit)
		if err == nil {
			return candidate, nil
		}
		if newestErr == nil {
			newestErr = err
		}
	}
	return nil, newestErr
}

func bundledLlamaBuild(inst *Install) (llamaBuild, error) {
	var build llamaBuild
	check := func(url, checksum string) bool {
		tail, ok := strings.CutPrefix(url, llamaReleasesURL+"/download/")
		tag, name, hasFile := strings.Cut(tail, "/")
		version, err := parseLlamaBuild(tag)
		if !ok || !hasFile || name == "" || strings.Contains(name, "/") || !sha256Re.MatchString(checksum) || err != nil || (build != 0 && build != version) {
			return false
		}
		build = version
		return true
	}
	invalid := errors.New("the bundled llama.cpp installer must pin every archive to one checksummed build")
	if inst.ModeOrDefault() != "user" || len(inst.Run) == 0 || len(inst.Script) != 0 {
		return 0, invalid
	}
	if inst.Fetch != nil && !check(inst.Fetch.URL, inst.Fetch.SHA256) {
		return 0, invalid
	}
	for _, artifact := range inst.Artifacts {
		if !check(artifact.URL, artifact.SHA256) {
			return 0, invalid
		}
	}
	if build == 0 {
		return 0, invalid
	}
	return build, nil
}

func (e *Executor) UpdateLlamaCpp(ctx context.Context) error {
	return e.updateStagedEngine(ctx, engines.NameLlamaCPP, managedLlamaBinary, func(ctx context.Context, st *engineState, binPath, staging string) (bool, error) {
		current, err := llamaBinaryBuild(ctx, binPath)
		if err != nil {
			return false, err
		}
		target, inst, err := e.llamaUpdateRelease(ctx, current, st.bundledInstall)
		if err != nil || target <= current {
			return false, err
		}
		if err := e.installArchives(ctx, engines.NameLlamaCPP, inst, map[string]string{"install_dir": staging}); err != nil {
			return false, err
		}
		candidate, err := stagedEngineBinary(st, staging, binPath)
		if err != nil {
			return false, err
		}
		version, err := llamaBinaryBuild(ctx, candidate)
		if err != nil {
			return false, fmt.Errorf("could not verify the downloaded llama.cpp build: %w. Your current installation is still available", err)
		}
		if version != target {
			return false, fmt.Errorf("the downloaded llama.cpp reports build %s, expected %s", version.tag(), target.tag())
		}
		return true, nil
	})
}
