// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// ManifestSchemaVersion is the highest manifest_version this binary
// understands. A manifest declaring a higher version is rejected (the
// author is asking for fields/behavior we don't have); unknown
// optional fields within a supported version are ignored so additive
// schema growth stays backward compatible.
const ManifestSchemaVersion = 1

const (
	actionHTTPParamsBody  = "body"
	actionHTTPParamsQuery = "query"
)

// allowedPlaceholders is the set of `{token}`s the runner can resolve
// at execution time. Validation rejects any other token so a typo in
// a manifest fails at load with a clear message rather than at run
// time with a mangled command line.
var allowedPlaceholders = map[string]bool{
	"bin":         true,
	"cli":         true,
	"host":        true,
	"port":        true,
	"download":    true,
	"install_dir": true,
	"models_dir":  true,
}

// hfHubCachePlaceholder is the Hugging Face hub cache the engine itself uses,
// resolved from its launch environment the way huggingface_hub resolves it
// (see hfEnv.hubCache). It is available only in the dir of an hf_cache or
// hf_pull action, whose files must be the ones the engine reads.
const hfHubCachePlaceholder = "hf_hub_cache"

var placeholderRe = regexp.MustCompile(`\{([a-zA-Z_][a-zA-Z0-9_]*)\}`)

// resultFieldNameRe matches one element field name, such as "root".
var resultFieldNameRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*$`)

var resultMatchFieldPathRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*(?:\.[a-zA-Z_][a-zA-Z0-9_-]*)*$`)
var artifactNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
var sha256Re = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)

// engineNameRe restricts engine names to a safe charset — the name is
// used as a filesystem path component (the per-engine install dir), so
// it must not contain separators (and "."/".." are rejected separately).
var engineNameRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// Manifest is one engine's declarative definition. Behavior lives in
// JSON; the engine-agnostic runner executes it. The bundled manifests
// under manifests/ are the authoring reference.
type Manifest struct {
	Engine          string              `json:"engine"`
	DisplayName     string              `json:"display_name"`
	ManifestVersion int                 `json:"manifest_version"`
	Platforms       map[string]Platform `json:"platforms"`
	Actions         map[string]Action   `json:"actions,omitempty"`
	// AdvertisedModels says which models this node tells its peers and its own
	// proxy it can serve: "list" (the default) advertises list_models, "loaded"
	// advertises loaded_models; "available" advertises cached models while enabled
	// and prepares them on request. An engine that serves one model per process
	// can list many models it has on disk but only answer for the one it is
	// running, and the proxy sends a request to any node advertising its model.
	AdvertisedModels string `json:"advertised_models,omitempty"`
}

// Platform is the per-`<goos>/<goarch>` block. Variance lives here
// first; OS-specific Go code is the fallback only for primitives a
// manifest cannot express (process termination, console hiding).
type Platform struct {
	// InstallDir overrides the default app-data-root engine directory. It is a
	// literal user path with the same ~ and OS environment expansion as detect
	// paths; its resolved value is exposed to the manifest as {install_dir}.
	InstallDir string   `json:"install_dir,omitempty"`
	Detect     []string `json:"detect,omitempty"`
	// Conflicts lists paths whose presence means the engine is already on this
	// machine by a route PAIR does not own — the vendor's own application bundle,
	// most often. A hit here does not make the engine read as installed, the way
	// detect does: PAIR cannot start what it only found a folder of. It stops an
	// install, because a second copy of an engine that shares one model library
	// and one port is worse than no install at all, and a package manager would
	// otherwise write it without being asked to. Paths get the same ~ and OS
	// environment expansion as detect paths.
	Conflicts []string   `json:"conflicts,omitempty"`
	Install   *Install   `json:"install,omitempty"`
	Uninstall *Uninstall `json:"uninstall,omitempty"`
	Runtime   Runtime    `json:"runtime"`
	// ModelsDir is the engine's on-disk model store, referenced elsewhere as
	// {models_dir}. Nothing this service removes may delete it: Uninstall skips
	// it, validation keeps it outside an explicit managed install directory, and
	// the bundled-manifest tests keep it outside the app data root. App reset
	// removes both kinds of managed application path.
	// Declare the engine's real default — the path it would use on its own —
	// so PAIR and a user's own copy of the engine share one library.
	ModelsDir string `json:"models_dir,omitempty"`
}

// Install describes how to obtain the engine in user mode. Fetch may be
// unpinned, but every member of Artifacts is checksum-verified before `run`
// executes. All downloads are HTTPS-only outside loopback.
type Install struct {
	Fetch     *Fetch            `json:"fetch,omitempty"`
	Artifacts []InstallArtifact `json:"artifacts,omitempty"`
	Run       []string          `json:"run,omitempty"`
	// Script is an escape hatch for vendors that only ship a script
	// installer. It runs without checksum verification — strictly opt-in
	// and logged as unpinned. Prefer fetch+run whenever the vendor publishes
	// a script or artifact so remote content is downloaded before execution.
	Script []string `json:"script,omitempty"`
	// Pkg installs through a package manager the machine already has, which is
	// how a vendor that ships no installer is still installable. It is
	// exclusive with Script/Fetch/Artifacts/Run: the package manager does its
	// own fetching, so there is nothing for PAIR to download or verify, and it
	// chooses where its files go, so the install stays outside PAIR's ownership.
	Pkg *PkgInstall `json:"pkg,omitempty"`
	// Mode defaults to "user" (user-scoped, no elevation). "admin" is
	// an explicit, rarely-used exception the runner surfaces loudly
	// rather than silently escalating.
	Mode string `json:"mode,omitempty"`
}

// PkgInstall names the package manager and the package to install through it.
// Manager must be one of the managers this build can drive (see
// packageManagerKinds); Formula is the package name, which a tap qualifies; Tap
// is "<user>/<repository>" when the package does not come from the manager's own
// repository. There is deliberately no version field: a package manager resolves
// its own dependencies, so pinning one package name would still leave two Macs
// building different things from the same manifest.
type PkgInstall struct {
	Manager string `json:"manager"`
	Tap     string `json:"tap,omitempty"`
	Formula string `json:"formula"`
}

// Uninstall removes a user-mode install. Run is for work only a command can do
// — stopping the engine's own daemon, or invoking a vendor uninstaller. Remove
// lists the trees this service deletes itself, which is how model weights
// survive: the runner always skips the platform's ModelsDir, so a Remove entry
// that contains the model store takes everything except the models. Prefer
// Remove over an `rm -rf` in Run; a shell string cannot be checked.
type Uninstall struct {
	Run    []string `json:"run,omitempty"`
	Remove []string `json:"remove,omitempty"`
}

// Fetch is an engine download. SHA256, when set, pins it (verified
// before run); when empty the download is HTTPS-only with a warning.
type Fetch struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

// InstallArtifact is one checksum-pinned member of a multi-file install.
// Its download is available to install.run as {download_<name>}.
type InstallArtifact struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

// Runtime is how to launch + probe the engine. By default the launched
// engine binds loopback; an engine may set Bind (substituted as {host})
// to listen elsewhere — inference engines use "0.0.0.0" to serve the
// cluster — and a per-call bind (engine:start) overrides it. Readiness
// and health probes always target 127.0.0.1, which a 0.0.0.0 listener
// also answers. The open default is an interim exception to loopback-only and
// should be narrowed once authenticated inference transport is available.
//
// Mode selects the lifecycle model:
//   - "process" (default): the engine is a foreground process this
//     service spawns and owns; liveness = the process is alive.
//   - "command": the engine is a daemon brought up/down by commands
//     (e.g. LM Studio's `lms`); liveness = the readiness/health probe,
//     and Stop.Cmd brings it down.
type Runtime struct {
	// WaitForModel keeps an installed engine enabled without starting a serving
	// process until the user selects a model through its launch_model action.
	WaitForModel bool `json:"wait_for_model,omitempty"`
	// ModelSource selects llama.cpp's model catalogue and download provider.
	ModelSource string `json:"model_source,omitempty"`
	// EditableLaunch declares which startup arguments and environment controls
	// PAIR can safely expose through engine settings.
	EditableLaunch *EditableLaunch `json:"editable_launch,omitempty"`
	// LaunchArgs holds literal user arguments appended after PAIR-managed
	// arguments. Nil inherits the manifest's Args or editable Start command;
	// a non-nil empty slice keeps only fixed and managed arguments. Use
	// omitzero to omit nil while preserving explicit empty arrays in JSON.
	LaunchArgs []string `json:"launch_args,omitzero"`
	// AutoLaunch lets the manager add startup arguments that depend on the model
	// being served and the machine, at every start. Arguments the user saved
	// always win, and nothing added here is written back to saved settings.
	AutoLaunch *AutoLaunch `json:"auto_launch,omitempty"`
	// UnsupportedWeights names weight formats this platform's engine cannot
	// load. A start or download of such a model is refused with its reason,
	// before the engine spends minutes downloading or loading it only to fail.
	UnsupportedWeights *UnsupportedWeights `json:"unsupported_weights,omitempty"`
	// Mode selects the lifecycle model: "process" means PAIR owns the launched
	// foreground process; "command" means PAIR invokes commands that manage a
	// separate daemon. Empty defaults to "process".
	Mode string `json:"mode,omitempty"`
	// Bin is the executable template for process mode.
	Bin string `json:"bin,omitempty"`
	// Args are the manifest's default argument templates, resolved at launch.
	Args []string `json:"args,omitempty"`
	// Env and LaunchEnv form the child process environment in two layers. Env
	// contains manifest defaults whose placeholders are resolved at launch.
	// LaunchEnv contains literal user assignments that override matching
	// defaults; nil means no saved environment override, while a non-nil empty
	// slice means saved environment settings with no user assignments.
	// These are applied to the manager's environment.
	// Env looks like "env": {"ADDRESS": "{host}:{port}"}
	// LaunchEnv looks like "launch_env": ["MODEL_DIR=D:/models"]
	Env       map[string]string `json:"env,omitempty"`
	LaunchEnv []string          `json:"launch_env,omitzero"`
	// Port is the configured service port; zero requests an available loopback
	// port.
	Port int `json:"port"`
	// PortSource names a file where the engine keeps the port it really listens
	// on, for engines whose own application lets the user pick one. PAIR probes
	// that port beside its configured one, so an instance the user started
	// themselves is found wherever their app happens to keep it instead of being
	// mistaken for an empty port.
	PortSource *PortSource `json:"port_source,omitempty"`
	// ProbePorts lists loopback ports worth probing beside the configured one,
	// because the engine's own software either looks there for a server that is
	// already up or lands there when its preferred port is taken. The configured
	// port is where a copy PAIR launches would go, which is not the same question
	// as where an engine already running keeps itself.
	ProbePorts []int `json:"probe_ports,omitempty"`
	// ProbeRun bounds how far the search walks upward from a port that answers,
	// counting the port it starts from. An engine that relocates when its port is
	// taken takes the next bindable port, so a server pushed off the port it
	// wanted leaves a run of listeners behind it, and the port it ended on is
	// somewhere inside that run. Zero asks the declared ports alone.
	ProbeRun int `json:"probe_run,omitempty"`
	// Bind is the default listener address, used as the value of {host}.
	// Empty defaults to loopback; a per-call bind can override it.
	Bind string `json:"bind,omitempty"`
	// Start is the ordered list of daemon bring-up commands in command mode.
	Start [][]string `json:"start,omitempty"`
	// CLI is the engine's control-CLI path for this platform, referenced
	// elsewhere as {cli}. It lets the manifest's global actions resolve
	// to the correct per-OS binary (e.g. lms.exe vs lms).
	CLI string `json:"cli,omitempty"`
	// Ready is the probe used to decide whether startup has completed.
	Ready *Probe `json:"ready,omitempty"`
	// Stop describes the process signal/grace period or daemon stop command.
	Stop *StopSpec `json:"stop,omitempty"`
	// Health is the periodic availability probe for a running engine.
	Health *Probe `json:"health,omitempty"`
}

// PortSource points at an engine's own settings file for the port it listens
// on. File is a path template with the same ~ and OS environment expansion as
// detect paths; Field is a dotted object path into that JSON file and defaults
// to "port". A file that is missing, unreadable, or holds no usable port simply
// tells PAIR nothing, which is the ordinary case.
type PortSource struct {
	File  string `json:"file"`
	Field string `json:"field,omitempty"`
}

// AutoLaunch configures start-time launch arguments. The only kind is
// "hf_context": read the model's config.json from the Hugging Face cache and
// set the context length, any rope scaling it needs, and the GPU memory share.
type AutoLaunch struct {
	Kind string `json:"kind"`
	// ContextTokens is the context window to aim for. Models that natively
	// support less are extended where that is safe; models that support more are
	// capped here so the KV cache stays affordable.
	ContextTokens int `json:"context_tokens"`
	// MaxNumSeqs caps how many requests the engine runs at once
	// (--max-num-seqs). vLLM's default of 256 suits a server; on a desktop GPU a
	// hybrid model such as Qwen3.5 cannot fit one state block per sequence for
	// 256 of them and refuses to start. 0 leaves the engine's default.
	MaxNumSeqs int `json:"max_num_seqs,omitempty"`
	// EagerSafetensors adds --safetensors-load-strategy eager unless the user set
	// it. The default memory-mapped load is very slow on integrated-GPU machines
	// such as DGX Spark. It is a launch-time argument rather than a manifest
	// default so installs with saved launch arguments get it too.
	EagerSafetensors bool `json:"eager_safetensors,omitempty"`
}

const autoLaunchHFContext = "hf_context"

// UnsupportedWeights is a weight format a platform's engine cannot load, read
// from a Hugging Face checkpoint the way vLLM reads it (see weightFormat).
type UnsupportedWeights struct {
	// Formats are the refused formats. The only one is "fp8": FP8 weights or an
	// FP8 KV cache.
	Formats []string `json:"formats"`
	// ExceptModelTypes are config.json model_type values the engine loads in
	// these formats anyway.
	ExceptModelTypes []string `json:"except_model_types,omitempty"`
	// Reason is what the refusal tells the user, including what to choose instead.
	Reason string `json:"reason"`
}

const weightFormatFP8 = "fp8"

type EditableLaunch struct {
	FixedArgs  []string        `json:"fixed_args"`
	Controls   []LaunchControl `json:"controls"`
	StartIndex int             `json:"start_index,omitempty"`
}

// LaunchControl binds CLI/environment syntax to PAIR policy fields. Value is a
// format such as "{server.port}" or "{server.host}:{server.port}". Implicit is
// the value supplied by flag presence; environment sources always take a value.
type LaunchControl struct {
	Flags    []string `json:"flags,omitempty"`
	Env      []string `json:"env,omitempty"`
	Value    string   `json:"value"`
	Implicit *string  `json:"implicit,omitempty"`
}

func (r *Runtime) modeOrDefault() string {
	if r.Mode == "" {
		return "process"
	}
	return r.Mode
}

// hasCustomLaunch reports whether the user supplied any literal argument or
// environment assignment. A saved override writes both keys, so the untouched
// one persists as an empty — not absent — slice. This reports whether the user
// supplied any values; nil versus empty still matters when resolving the launch.
func (r *Runtime) hasCustomLaunch() bool {
	return len(r.LaunchArgs) > 0 || len(r.LaunchEnv) > 0
}

// ProbeJSONMatch optionally identifies an HTTP service by a field in its JSON
// response body. Field supports the same validated dotted object path syntax as
// action result filters.
//
// Value names the field's value the way the service writes it, not the way Go
// would spell it: "router" is the string router, "true" the boolean true, "8" the
// number 8. A field holding a string is compared after decoding, anything else by
// the JSON text it holds. This exists because the engines that collide on /health
// identify themselves with non-strings — MTPLX answers "ok": true — and a matcher
// that could only compare strings left such an engine with no way to be recognised
// as itself.
type ProbeJSONMatch struct {
	Field string `json:"field"`
	Value string `json:"value"`
}

// identityAnswer is one manifest's claim about how its engine answers an identity
// probe: this field holding this value means the service on that port is that
// engine.
type identityAnswer struct {
	field string
	value string
}

// declaredIdentityAnswers collects the identity claims of every loaded manifest,
// read from each platform block's readiness and ongoing-health probes.
//
// A probe that declares no identity of its own consults this, which is how a port
// answering somebody else's question stops being read as an answer to PAIR's. The
// knowledge lives here rather than in the manifest that gets it wrong so that
// declaring "MTPLX answers ok:true" is enough on its own: no engine has to name
// the engines it might be confused with, and that list would have been out of date
// the moment someone added another router.
//
// Every platform block is read, not only the host's. The question a probe asks is
// about a port, and what answers there does not depend on which platforms the other
// engine's manifest happens to describe.
func (r *Registry) declaredIdentityAnswers() []identityAnswer {
	var out []identityAnswer
	add := func(p *Probe) {
		if p == nil || p.JSONMatch == nil {
			return
		}
		answer := identityAnswer{field: p.JSONMatch.Field, value: p.JSONMatch.Value}
		if !slices.Contains(out, answer) {
			out = append(out, answer)
		}
	}
	for _, name := range r.Names() {
		m, ok := r.Get(name)
		if !ok {
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(m.Platforms)) {
			platform := m.Platforms[key]
			add(platform.Runtime.Ready)
			add(platform.Runtime.Health)
		}
	}
	return out
}

// Probe is an HTTP or TCP reachability check. Exactly one of HTTP/TCP should be
// set; HTTP wins if both are. JSONMatch is valid only for HTTP probes.
type Probe struct {
	HTTP      string          `json:"http,omitempty"`   // url template, e.g. "http://127.0.0.1:{port}/"
	TCP       string          `json:"tcp,omitempty"`    // host:port template, e.g. "127.0.0.1:{port}"
	Status    int             `json:"status,omitempty"` // expected HTTP status (default 200)
	TimeoutS  int             `json:"timeout_s,omitempty"`
	IntervalS int             `json:"interval_s,omitempty"`
	JSONMatch *ProbeJSONMatch `json:"json_match,omitempty"`
}

// StopSpec is how to terminate the engine. Default is a graceful
// signal followed by a forced kill after grace.
type StopSpec struct {
	Signal string   `json:"signal,omitempty"` // "term" (default) | "kill"
	Cmd    []string `json:"cmd,omitempty"`    // optional explicit stop command
	GraceS int      `json:"grace_s,omitempty"`
}

// Action is a config-declared operation exposed over engine:action.
// Exactly one of HTTP (call the engine's loopback control API), Cmd
// (run a CLI command, e.g. `lms get`), or RemovePath (guarded filesystem
// delete) is set. Only a Cmd action templates the action's params as
// placeholders (e.g. {model}); an HTTP action sends params in its declared
// body or query location.
type Action struct {
	Description string            `json:"description,omitempty"`
	HTTP        *ActionHTTP       `json:"http,omitempty"`
	Cmd         []string          `json:"cmd,omitempty"`
	RemovePath  *ActionRemovePath `json:"remove_path,omitempty"`
	// HFCache lists the models in a Hugging Face hub cache directory. It reads
	// the disk and needs no running engine, so an engine that serves one model
	// per process can still show everything it could be switched to.
	HFCache *ActionHFCache `json:"hf_cache,omitempty"`
	// LaunchModel makes the action switch the model an engine is serving, for an
	// engine that has no load call because the model is a launch argument.
	LaunchModel *ActionLaunchModel `json:"launch_model,omitempty"`
	// HFPull downloads a Hugging Face repository into the hub cache with the
	// engine's own `hf` tool, reporting byte progress. Only pull_model uses it.
	HFPull *ActionHFPull `json:"hf_pull,omitempty"`
	// StopEngine makes the action stop the engine. It is how an engine that serves
	// one model per process ejects that model: the process cannot drop its model
	// and keep running, but stopping it frees all of its GPU memory. Only
	// unload_model may set it.
	StopEngine bool `json:"stop_engine,omitempty"`
	// ProgressProtocol selects a narrowly defined streaming adapter for an
	// asynchronous pull HTTP action. Empty keeps the ordinary response-stream
	// behavior; named protocols are validated so a typo cannot silently fall
	// back to the wrong completion semantics.
	ProgressProtocol string `json:"progress_protocol,omitempty"`
	// ModelResolution, when set, expands or resolves the model param:
	//   - "lms-get" on Cmd actions: try as-given → Hub id → Hugging Face URL.
	//   - "lms-disk-path" on RemovePath actions: map logical ids to on-disk
	//     files via `lms ls --json`.
	ModelResolution string `json:"model_resolution,omitempty"`
	// Result, when set, declares how to extract a normalized string list from
	// this action's JSON response — the top-level array field to iterate and the
	// string field to pull from each element. engine:models uses it to turn
	// engine-specific list_models shapes (Ollama {models:[{name}]}, LM Studio
	// {models:[{key}]}) into a flat []string with no per-engine code in the runner.
	Result *ActionResult `json:"result,omitempty"`
	// RestartAfter restarts the engine once this action succeeds, for an action
	// that changes state the engine only reads at startup. LM Studio's
	// delete_model removes the files, but its server keeps serving the model
	// from an index it builds at startup and exposes no rescan operation, so
	// only a restart makes the deletion visible to clients. A stopped engine is
	// left stopped; a restart failure fails the action.
	RestartAfter bool `json:"restart_after,omitempty"`
	// StopBefore, for a manifest whose engine keeps the pack it serves inside a
	// running process, makes the action stop that engine first and wait for its
	// port to stop answering, unless the engine answers clearly that it is not
	// serving what the action removes. It means "this action removes something the
	// running engine may have mapped": what is removed is still whatever else the
	// action declares. See Executor.stopBeforeAction.
	StopBefore bool `json:"stop_before,omitempty"`
}

// ActionResult is the list-extraction spec on an Action (see Action.Result).
type ActionResult struct {
	Array string `json:"array"` // top-level array field, e.g. "models" / "data"
	Field string `json:"field"` // string field per element, e.g. "name" / "id"
	// Match, when set, keeps only array elements that pass the ResultMatch
	// filter. It lets loaded_models reuse the same extractor as list_models
	// across engines whose list endpoint tags residency (LM Studio's
	// /api/v1/models models[].loaded_instances nonempty, or a string state
	// field) rather than returning a presence-only list (Ollama's /api/ps,
	// every row of which is resident and so needs no Match).
	Match *ResultMatch `json:"match,omitempty"`
	// InventoryField, valid only on the loaded_models action of an engine with
	// advertised_models "loaded", names the element field that identifies each
	// loaded model the way list_models does. vLLM's /v1/models gives the name a
	// request uses as "id" (a --served-model-name alias when one is set) and the
	// model it loaded as "root" (its --model): peers and the proxy are told the
	// id, and the loaded marker on the model list uses the root.
	InventoryField string `json:"inventory_field,omitempty"`
	// Residency, when set, declares how to join the answer this spec extracts
	// onto the pack that answer sits in. Only loaded_models may declare it: the
	// join starts from what is being served, and it is only worth making for an
	// engine that serves one whole pack at a time, where "what is served" and
	// "what is cached" are two different questions with two different answers.
	Residency *ActionResidency `json:"residency,omitempty"`
}

// ResultMatch is the optional row filter on an ActionResult. Exactly one of
// In or Nonempty must be set:
//   - In: keep the element when the dot-separated object path Field (decoded as
//     a JSON string) equals one of In.
//   - Nonempty: keep the element when Field resolves to a JSON array with length
//     > 0 (LM Studio's /api/v1/models models[].loaded_instances).
type ResultMatch struct {
	Field    string   `json:"field"`              // element field to test, e.g. "state" / "loaded_instances"
	In       []string `json:"in,omitempty"`       // accepted string values, e.g. ["loaded"]
	Nonempty bool     `json:"nonempty,omitempty"` // true → Field must be a nonempty JSON array
}

// ActionResidency is the residency-declaration block inside an ActionResult (see
// ActionResult.Residency, which a manifest writes as `result.residency`): where PAIR
// reads the engine's pack inventory, where it reads what the engine is serving, and
// which field carries the path in each.
//
// A loaded answer is only a name until something joins it to a place. MTPLX names
// the model it serves "mtplx-flash-next-optimized-speed", keeps that pack in a
// directory called Youssofal--Qwen3.8-Flash-Next-MTPLX-Optimized-Speed, and calls
// the same thing Youssofal/Qwen3.8-Flash-Next-MTPLX-Optimized-Speed when it lists
// the cache; the /health answer carries the directory under "model_path". With
// those three names treated as one, a request for any model sharing a prefix reads
// as the model being served, so the join is declared per engine and checked at
// manifest load rather than guessed from a name at request time.
type ActionResidency struct {
	// Source names the action whose response carries the pack rows. For MTPLX
	// that is list_models, which reads the cache directory and needs no running
	// engine.
	Source string `json:"source"`
	// Read, when set, is where the loaded model's path is answered, for an engine
	// that reports it separately from the name it serves. It is declared apart
	// from the action's own HTTP call because the two are different questions:
	// loaded_models asks what is served, this is where the answer says it lives.
	// Left unset, there is no declared place to ask, and residentJoin answers
	// unknown rather than going looking anyway.
	Read *ActionHTTP `json:"read,omitempty"`
	// PathField is the field in the read answer that names the loaded pack's
	// directory, and RowPathField is the field on each inventory row that names
	// the directory that pack sits in. The two are joined by exact string
	// comparison (see packRowForKey), so both have to be named rather than
	// inferred from whatever else the response happens to carry.
	PathField    string `json:"path_field"`
	RowPathField string `json:"row_path_field"`
	// RowKeyField names the field on each inventory row that keys it, for an
	// engine whose rows are not keyed on the inventory's own field. Empty means
	// the source action's result.field is the key.
	RowKeyField string `json:"row_key_field,omitempty"`
}

// ActionRemovePath deletes a filesystem path declared in the manifest.
// Path and Root are templated; the resolved target must stay under Root.
type ActionRemovePath struct {
	Path string `json:"path"`
	Root string `json:"root"`
}

// ActionHFCache names the Hugging Face hub cache directory to list. Dir is
// templated, normally "{hf_hub_cache}", the cache the engine itself uses. The result is {"data":[{"id","size"}]},
// which the ordinary result extractor reads with array "data" and field "id".
type ActionHFCache struct {
	Dir string `json:"dir"`
	// Delete turns the action into the removal of one model, named by the
	// caller's {"model": "<org/name>"} param, from that cache. Only a
	// delete_model action may set it, and it needs Tool.
	Delete bool `json:"delete,omitempty"`
	// Tool is the file name of the Hugging Face CLI that performs a delete
	// (`hf cache rm`), looked up beside the engine binary as for hf_pull.
	Tool string `json:"tool,omitempty"`
}

// ActionHFPull downloads a model repository. Tool is the file name of the
// Hugging Face CLI, looked up in the directory that holds the engine binary
// (a vLLM virtualenv ships `hf` beside `vllm`). Dir is the hub cache directory,
// normally "{hf_hub_cache}", the cache the engine itself uses.
type ActionHFPull struct {
	Tool string `json:"tool"`
	Dir  string `json:"dir"`
}

// ActionLaunchModel names the launch flags that select the engine's model, such as
// "--model", and takes {"model": "<id>"}: it writes that value into the saved launch
// settings and restarts a running engine on it.
//
// Flags are the flags PAIR writes, and the first is the one the engine loads its weights
// from: it alone answers "which model is selected", because an engine launched without it
// has nothing to load.
//
// ClearFlags names a flag the engine still takes that PAIR has stopped writing. It is not
// simply left alone: a value sitting there is a name for whichever pack was selected when
// it was last written, so it is removed at every change of model — the load that replaces
// it and the eject that gives it back alike. A flag may not be in both lists, which would
// ask PAIR to write a model into a flag and empty the same flag in one transaction.
//
// Resolve names a lookup run on the value before it is written, for an engine whose launch
// does not take the name its caller uses. "pack-path" replaces the pack the caller named
// with the directory that pack's own listing keeps it in, which needs a loaded_models
// result.residency declaration to read those rows from. A value the lookup cannot place —
// one the listing does not hold, or a listing PAIR could not read — is written as it was
// given, because a launch argument a user wrote is theirs to keep and a failed lookup is
// no licence to write a path.
type ActionLaunchModel struct {
	Flags      []string `json:"flags"`
	ClearFlags []string `json:"clear_flags,omitempty"`
	Resolve    string   `json:"resolve,omitempty"`
}

// clearedFlags is every flag a site that takes the model away has to leave empty: the
// ones the action writes, since the model is being taken out of them, and the ones it no
// longer writes, since a leftover there is a model name still being handed to the engine.
// Only a site that writes nothing takes this list — one that writes the model first would
// undo its own write, because the write collapses each flag it manages to a single
// occurrence. The sites that ask which model is selected read Flags alone: a flag this
// engine no longer writes is the leftover of a selection, not one.
func (a *ActionLaunchModel) clearedFlags() []string {
	if len(a.ClearFlags) == 0 {
		return a.Flags
	}
	flags := make([]string, 0, len(a.Flags)+len(a.ClearFlags))
	flags = append(flags, a.Flags...)
	return append(flags, a.ClearFlags...)
}

// ActionHTTP is a templated call against the engine's loopback base URL.
// ParamsIn selects whether the caller's params are sent as the JSON request
// body (the default) or as URL-encoded query parameters. BodySchema is
// informational only.
type ActionHTTP struct {
	Method     string          `json:"method"`
	Path       string          `json:"path"`
	ParamsIn   string          `json:"params_in,omitempty"`
	BodySchema json.RawMessage `json:"body_schema,omitempty"`
}

// ModeOrDefault returns the effective install mode ("user" when unset).
func (i *Install) ModeOrDefault() string {
	if i == nil || i.Mode == "" {
		return "user"
	}
	return i.Mode
}

// Registry holds validated manifests keyed by engine name.
type Registry struct {
	engines map[string]*Manifest
	// bundledRaw is the raw JSON of each bundled manifest (pre-merge),
	// keyed by engine name. LoadOverrideDir deep-merges a per-user
	// override onto this base so a partial override file pins only the
	// fields it sets (e.g. runtime.port) while inheriting everything else.
	bundledRaw map[string][]byte
}

// Get returns the manifest for an engine name.
func (r *Registry) Get(name string) (*Manifest, bool) {
	m, ok := r.engines[name]
	return m, ok
}

// Names returns all known engine names, sorted for stable output.
func (r *Registry) Names() []string {
	names := make([]string, 0, len(r.engines))
	names = slices.AppendSeq(names, maps.Keys(r.engines))
	slices.Sort(names)
	return names
}

// NewRegistry returns an empty registry ready for LoadDir / LoadFS.
func NewRegistry() *Registry {
	return &Registry{
		engines:    make(map[string]*Manifest),
		bundledRaw: make(map[string][]byte),
	}
}

// LoadRegistry reads *.json manifests from each filesystem dir in
// order; a later dir overrides an earlier one by engine name (so a
// user manifest shadows a bundled one). Missing dirs are skipped. An
// invalid manifest is a hard error naming the file.
func LoadRegistry(dirs ...string) (*Registry, error) {
	r := NewRegistry()
	for _, dir := range dirs {
		if err := r.LoadDir(dir); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// LoadDir merges all *.json manifests from a filesystem directory.
// A missing directory is not an error (skipped). Manifests already
// loaded are overridden by same-engine entries found here.
func (r *Registry) LoadDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read manifest dir %s: %w", dir, err)
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".json") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("read manifest %s: %w", p, err)
		}
		if _, err := r.addManifest(p, data); err != nil {
			return err
		}
	}
	return nil
}

// LoadFS merges all *.json manifests under root within an fs.FS — used
// for the manifests embedded in the binary via go:embed.
func (r *Registry) LoadFS(fsys fs.FS, root string) error {
	entries, err := fs.ReadDir(fsys, root)
	if err != nil {
		return fmt.Errorf("read embedded manifests %s: %w", root, err)
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(path.Ext(e.Name()), ".json") {
			continue
		}
		name := path.Join(root, e.Name())
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return fmt.Errorf("read embedded manifest %s: %w", name, err)
		}
		eng, err := r.addManifest(name, data)
		if err != nil {
			return err
		}
		// Remember the raw bundled JSON so LoadOverrideDir can deep-merge
		// a per-user override onto it later.
		r.bundledRaw[eng] = append([]byte(nil), data...)
	}
	return nil
}

func (r *Registry) addManifest(src string, data []byte) (string, error) {
	merged, err := applyPlatformDefaults(data)
	if err != nil {
		return "", fmt.Errorf("%s: %w", src, err)
	}
	var m Manifest
	if err := json.Unmarshal(merged, &m); err != nil {
		return "", fmt.Errorf("%s: invalid JSON: %w", src, err)
	}
	if err := m.Validate(); err != nil {
		return "", fmt.Errorf("%s: %w", src, err)
	}
	r.engines[m.Engine] = &m
	return m.Engine, nil
}

// LoadOverrideDir overlays per-user manifests from a config directory onto
// the bundled manifests already loaded via LoadFS. Unlike LoadDir's
// wholesale replace, each file is deep-merged onto the bundled manifest of
// the same engine (override keys win), so a partial override — e.g. just a
// changed runtime.port — pins only that field and keeps inheriting every
// other bundled value (install URLs, actions, fixes) across upgrades. A file
// for an engine with no bundled base is loaded standalone. A missing dir is
// not an error; a single bad file is skipped (logged) so it can't brick
// startup.
func (r *Registry) LoadOverrideDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read override dir %s: %w", dir, err)
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		return cmp.Compare(a.Name(), b.Name())
	})
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".json") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(p)
		if err != nil {
			slog.Warn("skipping unreadable override manifest", "path", p, "err", err)
			continue
		}
		merged, err := r.mergeOntoBundled(data)
		if err != nil {
			slog.Warn("skipping invalid override manifest", "path", p, "err", err)
			continue
		}
		if _, err := r.addManifest(p, merged); err != nil {
			slog.Warn("skipping invalid override manifest", "path", p, "err", err)
			continue
		}
	}
	return nil
}

// applyLocationOverrides takes from each user override only where the engine's
// things are: its port and its model store. The uninstaller runs with
// privileges the override's author may not have, so the commands it runs and
// the paths it deletes stay bundled. A port decides where it looks for the
// engine still running, and a model store decides what removal keeps — the
// same store the running engine manager, which reads the whole override,
// already keeps. An override that would leave the platform invalid is ignored,
// as it is at startup.
func (r *Registry) applyLocationOverrides(dir string) {
	if dir == "" {
		return
	}
	host := runtime.GOOS + "/" + runtime.GOARCH
	for name, m := range r.engines {
		data, err := os.ReadFile(filepath.Join(dir, name+".json"))
		if err != nil {
			continue
		}
		type portOnly struct {
			Port int `json:"port"`
		}
		var override struct {
			Engine    string   `json:"engine"`
			ModelsDir string   `json:"models_dir"`
			Runtime   portOnly `json:"runtime"`
			Platforms map[string]struct {
				ModelsDir string   `json:"models_dir"`
				Runtime   portOnly `json:"runtime"`
			} `json:"platforms"`
		}
		if err := json.Unmarshal(data, &override); err != nil || override.Engine != name {
			continue
		}
		platform, ok := m.Platforms[host]
		if !ok {
			continue
		}
		hostOverride := override.Platforms[host]
		port := override.Runtime.Port
		if hostOverride.Runtime.Port != 0 {
			port = hostOverride.Runtime.Port
		}
		if port > 0 && port <= 65535 {
			platform.Runtime.Port = port
		}
		store := override.ModelsDir
		if hostOverride.ModelsDir != "" {
			store = hostOverride.ModelsDir
		}
		if store != "" {
			platform.ModelsDir = store
		}
		if err := platform.validate(host); err != nil {
			slog.Warn("ignoring an override's port and model store", "engine", name, "err", err)
			continue
		}
		m.Platforms[host] = platform
	}
}

// bundledDefaultPort returns the host-platform runtime.port from the bundled
// (un-overridden) manifest for an engine, used to decide whether a chosen
// port is back at the default (so its override file can be dropped).
func (r *Registry) bundledDefaultPort(engine string) (int, bool) {
	p, ok := r.bundledPlatform(engine)
	if !ok {
		return 0, false
	}
	return p.Runtime.Port, true
}

func (r *Registry) bundledPlatform(engine string) (*Platform, bool) {
	raw, ok := r.bundledRaw[engine]
	if !ok {
		return nil, false
	}
	merged, err := applyPlatformDefaults(raw)
	if err != nil {
		return nil, false
	}
	var m Manifest
	if err := json.Unmarshal(merged, &m); err != nil {
		return nil, false
	}
	return m.HostPlatform()
}

// mergeOntoBundled deep-merges an override manifest's raw JSON onto the
// bundled manifest of the same engine (override wins). When the override
// declares no engine, or no bundled base exists for it, the override is
// returned unchanged to be loaded as a standalone manifest.
func (r *Registry) mergeOntoBundled(override []byte) ([]byte, error) {
	var om map[string]any
	if err := json.Unmarshal(override, &om); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	eng, _ := om["engine"].(string)
	base, ok := r.bundledRaw[eng]
	if eng == "" || !ok {
		return override, nil
	}
	var bm map[string]any
	if err := json.Unmarshal(base, &bm); err != nil {
		return nil, fmt.Errorf("bundled manifest for %q: %w", eng, err)
	}
	return json.Marshal(deepMerge(bm, om))
}

// applyPlatformDefaults implements manifest-level shared defaults: a
// top-level "install_dir" / "detect" / "install" / "uninstall" / "runtime" /
// "models_dir" block is merged into every entry under "platforms", with the
// per-platform block winning key-by-key. Nested objects (runtime, runtime.env, …) merge
// recursively; arrays and scalars are replaced wholesale. The merge runs
// at the JSON level before unmarshalling, so an omitted key truly
// inherits the default while an explicit zero value (e.g. "port": 0)
// still overrides — a distinction a Go zero value can't express. A
// manifest with no top-level defaults is returned unchanged, so fully
// per-platform manifests keep loading exactly as before.
func applyPlatformDefaults(data []byte) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	base := map[string]any{}
	for _, k := range []string{"install_dir", "detect", "install", "uninstall", "runtime", "models_dir"} {
		raw, ok := top[k]
		if !ok {
			continue
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("top-level %s: %w", k, err)
		}
		base[k] = v
		delete(top, k) // these now live inside each platform after the merge
	}
	if len(base) == 0 {
		return data, nil // no shared defaults — nothing to merge
	}
	raw, ok := top["platforms"]
	if !ok {
		return data, nil // Validate() will report the missing platforms
	}
	var platforms map[string]json.RawMessage
	if err := json.Unmarshal(raw, &platforms); err != nil {
		return nil, fmt.Errorf("platforms: %w", err)
	}
	merged := make(map[string]any, len(platforms))
	for key, praw := range platforms {
		var pv map[string]any
		if err := json.Unmarshal(praw, &pv); err != nil {
			return nil, fmt.Errorf("platform %q: %w", key, err)
		}
		merged[key] = deepMerge(base, pv)
	}
	mb, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	top["platforms"] = mb
	return json.Marshal(top)
}

// deepMerge overlays override onto base and returns the result without
// mutating either: nested JSON objects merge recursively (override keys
// win); arrays and scalars are replaced by override.
func deepMerge(base, override map[string]any) map[string]any {
	out := make(map[string]any, len(base))
	maps.Copy(out, base)
	for k, ov := range override {
		if bv, ok := out[k]; ok {
			if bm, ok1 := bv.(map[string]any); ok1 {
				if om, ok2 := ov.(map[string]any); ok2 {
					out[k] = deepMerge(bm, om)
					continue
				}
			}
		}
		out[k] = ov
	}
	return out
}

// Validate enforces the schema rules. Errors are specific and
// human-readable so a manifest author can fix them without reading
// the code.
func (m *Manifest) Validate() error {
	if strings.TrimSpace(m.Engine) == "" {
		return errors.New("engine is required")
	}
	if !engineNameRe.MatchString(m.Engine) || m.Engine == "." || m.Engine == ".." {
		return fmt.Errorf("engine %q must match [A-Za-z0-9._-]+ (it is used as a filesystem path component)", m.Engine)
	}
	if strings.TrimSpace(m.DisplayName) == "" {
		return errors.New("display_name is required")
	}
	if m.ManifestVersion <= 0 {
		return errors.New("manifest_version must be >= 1")
	}
	if m.ManifestVersion > ManifestSchemaVersion {
		return fmt.Errorf("manifest_version %d is newer than supported %d", m.ManifestVersion, ManifestSchemaVersion)
	}
	if len(m.Platforms) == 0 {
		return errors.New("at least one platforms entry is required")
	}
	for key, p := range m.Platforms {
		if !validPlatformKey(key) {
			return fmt.Errorf("platform key %q must be \"<goos>/<goarch>\"", key)
		}
		if err := p.validate(key); err != nil {
			return err
		}
	}
	for key, p := range m.Platforms {
		if p.Runtime.WaitForModel && (p.Runtime.modeOrDefault() != "process" || len(modelLaunchFlags(m)) == 0) {
			return fmt.Errorf("platform %q: wait_for_model requires process mode and a launch_model action", key)
		}
	}
	for name, a := range m.Actions {
		if err := a.validate(name); err != nil {
			return err
		}
		// restart_after promises the caller that the action's effect is visible
		// by the time it replies, and the runner keeps that promise by not
		// replying until the engine passes its readiness probe. Without a
		// runtime.ready the probe is a no-op: doStart returns the moment the
		// process is spawned, the reply races the engine's own startup, and the
		// caller can still be handed the pre-restart state. Fail at load rather
		// than ship a guarantee the manifest cannot keep.
		// launch_model rewrites the saved launch settings and restarts the engine,
		// so every platform needs editable launch settings and a readiness probe
		// for the same reason as restart_after.
		if a.LaunchModel != nil {
			for key, p := range m.Platforms {
				if p.Runtime.EditableLaunch == nil {
					return fmt.Errorf("action %q: launch_model requires platform %q to declare runtime.editable_launch", name, key)
				}
				if p.Runtime.Ready == nil {
					return fmt.Errorf("action %q: launch_model requires platform %q to declare runtime.ready", name, key)
				}
			}
			// A lookup is only as good as the rows it reads, and a manifest that says
			// "resolve" without declaring where the engine's pack rows come from has
			// asked for a lookup with nothing to look in. loaded_models result.residency
			// is the declared place those rows are read from — the same listing the
			// residency join reads, so a launch and an eject cannot end up disagreeing
			// about which directories this engine's cache holds.
			if a.LaunchModel.Resolve == launchModelResolvePackPath {
				loaded, ok := m.Actions["loaded_models"]
				if !ok || loaded.Result == nil || loaded.Result.Residency == nil {
					return fmt.Errorf("action %q: launch_model.resolve %q requires a loaded_models result.residency to read the pack rows from", name, launchModelResolvePackPath)
				}
			}
		}
		if a.RestartAfter {
			for key, p := range m.Platforms {
				if p.Runtime.Ready == nil {
					return fmt.Errorf("action %q: restart_after requires platform %q to declare runtime.ready (the restart is only observable once the engine is ready again)", name, key)
				}
			}
		}
		if a.Result != nil && a.Result.Residency != nil {
			// Both halves of the join have to exist. A residency block naming an
			// action this manifest does not declare, or one whose answer carries no
			// declared field to read rows out of, reads as an engine with nothing
			// cached — the exact wrong answer the block is here to prevent.
			source, ok := m.Actions[a.Result.Residency.Source]
			if !ok {
				return fmt.Errorf("action %q: result.residency.source %q is not an action this manifest declares", name, a.Result.Residency.Source)
			}
			if source.Result == nil {
				return fmt.Errorf("action %q: result.residency.source %q declares no result, so there are no pack rows to read from it", name, a.Result.Residency.Source)
			}
			// A residency source is read every time PAIR asks what an engine is
			// serving, including while that engine is running, so it has to be
			// something that only looks. stop_engine, restart_after and launch_model
			// each take the engine down or re-tune it, and any of them on the source
			// would make answering a question about a pack stop, restart or re-launch
			// the engine that holds it. remove_path and stop_before are the same
			// mistake in the other direction: one deletes the pack the lookup was
			// only meant to find, and the other takes the engine down as its first
			// step, on the operation lock the lookup is already holding and cannot
			// take again. hf_cache.delete is refused by the older rule that reserves
			// it for delete_model. Nothing bundled does any of these today; the rule
			// is here so a manifest cannot add the path later.
			if declared := residencySourceChange(source); declared != "" {
				return fmt.Errorf("action %q: result.residency.source %q declares %s, and a residency lookup must only read", name, a.Result.Residency.Source, declared)
			}
		}
	}
	if m.AdvertisedModels == advertisedModelsAvailable {
		action, ok := m.Actions["list_models"]
		if !ok || action.HFCache == nil {
			return fmt.Errorf("advertised_models available requires a cached model inventory")
		}
		for _, platform := range m.Platforms {
			if !platform.Runtime.WaitForModel {
				return fmt.Errorf("advertised_models available requires wait_for_model")
			}
		}
	}
	switch m.AdvertisedModels {
	case "", advertisedModelsList:
	case advertisedModelsLoaded, advertisedModelsAvailable:
		if _, ok := m.Actions["loaded_models"]; !ok {
			return fmt.Errorf("advertised_models %q requires a loaded_models action", m.AdvertisedModels)
		}
	default:
		return fmt.Errorf("advertised_models %q invalid (want %q, %q or %q)", m.AdvertisedModels, advertisedModelsList, advertisedModelsLoaded, advertisedModelsAvailable)
	}
	if act, ok := m.Actions["loaded_models"]; ok && act.Result != nil && act.Result.InventoryField != "" && m.AdvertisedModels != advertisedModelsLoaded && m.AdvertisedModels != advertisedModelsAvailable {
		return fmt.Errorf("action %q: result.inventory_field requires advertised_models %q", "loaded_models", advertisedModelsLoaded)
	}
	// stop_before is "this action removes what the running engine may have mapped",
	// and the only way to know that is the residency join. A manifest that declares
	// no join has no answer to ask for, so the stop would take down whatever engine
	// happens to be up. result.residency is itself only valid on loaded_models.
	for name, a := range m.Actions {
		if !a.StopBefore {
			continue
		}
		loaded := m.Actions["loaded_models"]
		if loaded.Result == nil || loaded.Result.Residency == nil {
			return fmt.Errorf("action %q: stop_before requires loaded_models to declare result.residency, so the pack the engine has mapped is known before it is stopped", name)
		}
	}
	return m.validatePlaceholders()
}

// residencySourceChange names the first declaration on an action used as a
// result.residency.source that would change the engine or its packs, or "" when the
// action only looks. It is the residency fence in Manifest.Validate: see the comment
// there for what each declaration would do.
func residencySourceChange(source Action) string {
	for _, declaration := range []struct {
		set  bool
		name string
	}{
		{source.StopEngine, "stop_engine"},
		{source.RestartAfter, "restart_after"},
		{source.StopBefore, "stop_before"},
		{source.LaunchModel != nil, "launch_model"},
		{source.RemovePath != nil, "remove_path"},
	} {
		if declaration.set {
			return declaration.name
		}
	}
	return ""
}

// advertisedModels values for Manifest.AdvertisedModels.
const (
	advertisedModelsList      = "list"
	advertisedModelsLoaded    = "loaded"
	advertisedModelsAvailable = "available"
)

func (p *Platform) validate(key string) error {
	if source := p.Runtime.ModelSource; source != "" && source != "huggingface" && source != "modelscope" {
		return fmt.Errorf("platform %q: invalid model_source", key)
	}
	for _, conflict := range p.Conflicts {
		if strings.TrimSpace(conflict) == "" {
			return fmt.Errorf("platform %q: conflicts lists a blank path", key)
		}
		// Listing a detect path twice means the author did not know detect already
		// reads it, and a path that makes the engine read as installed can never
		// be reached as a conflict: an install is not offered for an installed
		// engine, so the entry would only ever look like it was doing something.
		if slices.Contains(p.Detect, conflict) {
			return fmt.Errorf("platform %q: conflicts lists %q, which detect already answers for", key, conflict)
		}
	}
	if p.InstallDir != "" {
		if strings.TrimSpace(p.InstallDir) == "" {
			return fmt.Errorf("platform %q: install_dir cannot be blank", key)
		}
		literalPath := p.InstallDir
		if !strings.HasPrefix(key, "windows/") {
			literalPath = unixEnvRe.ReplaceAllString(literalPath, "")
		}
		if strings.ContainsAny(literalPath, "{}") {
			return fmt.Errorf("platform %q: install_dir %q must be a literal path, not a template", key, p.InstallDir)
		}
		if p.ModelsDir != "" {
			installDir := expandPath(p.InstallDir)
			modelsDir := expandPath(p.ModelsDir)
			// Only the host platform's relative paths have a meaningful local base.
			if key == runtime.GOOS+"/"+runtime.GOARCH {
				var err error
				installDir, err = filepath.Abs(installDir)
				if err != nil {
					return fmt.Errorf("platform %q: resolve install_dir: %w", key, err)
				}
				modelsDir, err = filepath.Abs(modelsDir)
				if err != nil {
					return fmt.Errorf("platform %q: resolve models_dir: %w", key, err)
				}
			}
			installDir = strings.ToLower(filepath.Clean(installDir))
			modelsDir = strings.ToLower(filepath.Clean(modelsDir))
			if pathWithinRoot(installDir, modelsDir) {
				return fmt.Errorf("platform %q: models_dir %q cannot be inside install_dir %q — app reset removes managed engine payloads", key, p.ModelsDir, p.InstallDir)
			}
			if pathWithinRoot(modelsDir, installDir) {
				return fmt.Errorf("platform %q: install_dir %q cannot be inside models_dir %q — uninstall preserves the model store", key, p.InstallDir, p.ModelsDir)
			}
		}
	}
	if auto := p.Runtime.AutoLaunch; auto != nil {
		if auto.Kind != autoLaunchHFContext || auto.ContextTokens < 1024 {
			return fmt.Errorf("platform %q: auto_launch needs kind %q and context_tokens of at least 1024", key, autoLaunchHFContext)
		}
		if auto.MaxNumSeqs < 0 {
			return fmt.Errorf("platform %q: auto_launch max_num_seqs must not be negative", key)
		}
		if p.Runtime.EditableLaunch == nil || p.Runtime.modeOrDefault() != "process" {
			return fmt.Errorf("platform %q: auto_launch requires a process-mode runtime with editable_launch", key)
		}
	}
	if rule := p.Runtime.UnsupportedWeights; rule != nil {
		if len(rule.Formats) == 0 || strings.TrimSpace(rule.Reason) == "" {
			return fmt.Errorf("platform %q: unsupported_weights needs formats and a reason", key)
		}
		for _, format := range rule.Formats {
			if format != weightFormatFP8 {
				return fmt.Errorf("platform %q: unsupported_weights format %q is not one of [%s]", key, format, weightFormatFP8)
			}
		}
	}
	if policy := p.Runtime.EditableLaunch; policy != nil {
		if policy.StartIndex < 0 || (p.Runtime.modeOrDefault() == "command" && policy.StartIndex >= len(p.Runtime.Start)) {
			return fmt.Errorf("platform %q: invalid editable launch definition", key)
		}
		if _, err := formatLaunchText(policy.FixedArgs); err != nil {
			return fmt.Errorf("platform %q: invalid fixed launch arguments", key)
		}
		if err := policy.validateControls(); err != nil {
			return fmt.Errorf("platform %q: %w", key, err)
		}
	}
	if args := p.Runtime.LaunchArgs; args != nil {
		if p.Runtime.EditableLaunch == nil {
			return fmt.Errorf("platform %q: launch_args requires editable_launch", key)
		}
		if _, err := formatLaunchText(append([]string{"arguments"}, args...)); err != nil {
			return fmt.Errorf("platform %q: invalid literal launch arguments", key)
		}
	}
	if env := p.Runtime.LaunchEnv; env != nil {
		if p.Runtime.EditableLaunch == nil {
			return fmt.Errorf("platform %q: launch_env requires editable_launch", key)
		}
		if _, err := literalEnvironment(env); err != nil {
			return fmt.Errorf("platform %q: invalid literal launch environment", key)
		}
	}
	switch p.Runtime.modeOrDefault() {
	case "process":
		if strings.TrimSpace(p.Runtime.Bin) == "" {
			return fmt.Errorf("platform %q: runtime.bin is required in process mode", key)
		}
	case "command":
		if len(p.Runtime.Start) == 0 {
			return fmt.Errorf("platform %q: runtime.start is required in command mode", key)
		}
	default:
		return fmt.Errorf("platform %q: runtime.mode %q invalid (want \"process\" or \"command\")", key, p.Runtime.Mode)
	}
	if ps := p.Runtime.PortSource; ps != nil {
		// An engine's own port is only worth hunting for when there is a probe
		// to aim at it: the port read from the settings file widens the set of
		// targets the readiness probe is asked about.
		if p.Runtime.Ready == nil {
			return fmt.Errorf("platform %q: runtime.port_source requires runtime.ready, whose probes the extra port would widen", key)
		}
		// Each rule here catches a declaration that can never find a port, which
		// would read as an engine that simply does not publish one.
		if strings.TrimSpace(ps.File) == "" {
			return fmt.Errorf("platform %q: runtime.port_source file is required when port_source is declared", key)
		}
		if err := validatePlaceholderStrings([]string{ps.File}, allowedPlaceholders); err != nil {
			return fmt.Errorf("platform %q: %w", key, err)
		}
		if ps.Field != "" && !resultMatchFieldPathRe.MatchString(ps.Field) {
			return fmt.Errorf("platform %q: runtime.port_source field %q is not a valid object path", key, ps.Field)
		}
	}
	if p.Install != nil {
		// Checked first so a package mode declared beside a download reports as
		// the contradiction it is, not as a missing install.run.
		if p.Install.Pkg != nil {
			if err := validatePkgInstall(key, p.Install); err != nil {
				return err
			}
			if p.Uninstall != nil {
				return fmt.Errorf("platform %q: uninstall is not allowed with install.pkg — %s owns the files it installs, so PAIR neither removes them nor offers to", key, p.Install.Pkg.Manager)
			}
		}
		hasArtifacts := len(p.Install.Artifacts) > 0
		if len(p.Install.Script) > 0 && (p.Install.Fetch != nil || hasArtifacts || len(p.Install.Run) > 0) {
			return fmt.Errorf("platform %q: install.script is mutually exclusive with fetch/artifacts/run (a script install cannot also be checksum-pinned)", key)
		}
		if p.Install.Fetch != nil && hasArtifacts {
			return fmt.Errorf("platform %q: install.fetch and install.artifacts are mutually exclusive", key)
		}
		if (p.Install.Fetch != nil || hasArtifacts) && len(p.Install.Run) == 0 {
			return fmt.Errorf("platform %q: install.run is required when install.fetch or install.artifacts is present", key)
		}
		if len(p.Install.Run) > 0 && p.Install.Fetch == nil && !hasArtifacts {
			return fmt.Errorf("platform %q: install.run requires a fetch or artifacts (the downloads the run command uses)", key)
		}
		if p.Install.Fetch != nil && strings.TrimSpace(p.Install.Fetch.URL) == "" {
			return fmt.Errorf("platform %q: install.fetch.url is required when fetch is present", key)
		}
		names := make(map[string]bool, len(p.Install.Artifacts))
		for index, artifact := range p.Install.Artifacts {
			if !artifactNameRe.MatchString(artifact.Name) {
				return fmt.Errorf("platform %q: install.artifacts[%d].name %q must match [a-z][a-z0-9_]{0,31}", key, index, artifact.Name)
			}
			if names[artifact.Name] {
				return fmt.Errorf("platform %q: duplicate install artifact name %q", key, artifact.Name)
			}
			names[artifact.Name] = true
			if err := validateDownloadURL(artifact.URL); err != nil {
				return fmt.Errorf("platform %q: install artifact %q: %w", key, artifact.Name, err)
			}
			if !sha256Re.MatchString(strings.TrimSpace(artifact.SHA256)) {
				return fmt.Errorf("platform %q: install artifact %q requires a 64-character hexadecimal sha256", key, artifact.Name)
			}
		}
		switch p.Install.Mode {
		case "", "user", "admin":
		default:
			return fmt.Errorf("platform %q: install.mode %q invalid (want \"user\" or \"admin\")", key, p.Install.Mode)
		}
	}
	// A models_dir derived from {install_dir} is the mistake this field exists to
	// prevent: app reset removes every managed install directory, so it would take
	// the weights too even though no engine uninstall ever touched them. Keeping it literal means the
	// only way to point the model store at the data root is to type that path
	// out, which review will catch.
	if strings.Contains(p.ModelsDir, "{") {
		return fmt.Errorf("platform %q: models_dir %q must be a literal path, not a template — the model store must not be derived from the install directory", key, p.ModelsDir)
	}
	if p.Uninstall != nil {
		if len(p.Uninstall.Run) == 0 && len(p.Uninstall.Remove) == 0 {
			return fmt.Errorf("platform %q: uninstall needs run, remove, or both when present", key)
		}
		// Without a model store there is nothing for the runner to preserve, so
		// a removal would be the unconditional delete this field exists to
		// prevent. Requiring it here is what makes the guarantee hold for a
		// hand-written manifest and not only for the bundled ones.
		if len(p.Uninstall.Remove) > 0 && strings.TrimSpace(p.ModelsDir) == "" {
			return fmt.Errorf("platform %q: uninstall.remove requires models_dir, so the removal knows what to keep", key)
		}
		for _, target := range p.Uninstall.Remove {
			// {models_dir} resolves only at uninstall time, so a templated
			// target would pass this check and fail every retry instead. Reject
			// the token outright: every spelling of it names the store or a part
			// of it, and neither may be removed.
			if strings.Contains(target, "{models_dir}") {
				return fmt.Errorf("platform %q: uninstall.remove %q names the model store — uninstall removes the engine, not the user's models", key, target)
			}
			resolved := filepath.Clean(expandPath(target))
			store := filepath.Clean(expandPath(p.ModelsDir))
			// At the store, or inside it. Removing part of a model library is
			// as destructive as removing all of it. Compared without case: one
			// manifest runs on filesystems of both kinds, and wherever case is
			// ignored a second spelling is the store.
			if pathWithinRoot(strings.ToLower(store), strings.ToLower(resolved)) {
				return fmt.Errorf("platform %q: uninstall.remove %q is at or inside the model store %q — uninstall removes the engine, not the user's models", key, target, p.ModelsDir)
			}
		}
	}
	if err := validateProbe(key, "ready", p.Runtime.Ready); err != nil {
		return err
	}
	if err := validateProbe(key, "health", p.Runtime.Health); err != nil {
		return err
	}
	return nil
}

// validateProbe rejects a present-but-empty probe. probe() treats a
// non-nil probe with neither http nor tcp set as "instantly ready", which
// would silently disable the readiness/health check the manifest author
// declared — so fail at load instead.
func validateProbe(key, which string, p *Probe) error {
	if p == nil {
		return nil
	}
	if strings.TrimSpace(p.HTTP) == "" && strings.TrimSpace(p.TCP) == "" {
		return fmt.Errorf("platform %q: runtime.%s must set either http or tcp", key, which)
	}
	if p.JSONMatch != nil {
		if strings.TrimSpace(p.HTTP) == "" {
			return fmt.Errorf("platform %q: runtime.%s json_match requires http", key, which)
		}
		if !resultMatchFieldPathRe.MatchString(p.JSONMatch.Field) {
			return fmt.Errorf("platform %q: runtime.%s json_match.field %q is not a valid object path", key, which, p.JSONMatch.Field)
		}
		if strings.TrimSpace(p.JSONMatch.Value) == "" {
			return fmt.Errorf("platform %q: runtime.%s json_match.value is required", key, which)
		}
	}
	return nil
}

func (a *Action) validate(name string) error {
	hasHTTP := a.HTTP != nil
	hasCmd := len(a.Cmd) > 0
	hasRemovePath := a.RemovePath != nil
	hasHFCache := a.HFCache != nil
	hasLaunchModel := a.LaunchModel != nil
	hasHFPull := a.HFPull != nil
	kinds := 0
	if hasHTTP {
		kinds++
	}
	if hasCmd {
		kinds++
	}
	if hasRemovePath {
		kinds++
	}
	if hasHFCache {
		kinds++
	}
	if hasLaunchModel {
		kinds++
	}
	if hasHFPull {
		kinds++
	}
	if a.StopEngine {
		kinds++
	}
	if kinds != 1 {
		return fmt.Errorf("action %q: exactly one of http, cmd, remove_path, hf_cache, launch_model, hf_pull, or stop_engine is required", name)
	}
	if a.StopEngine && name != "unload_model" {
		return fmt.Errorf("action %q: stop_engine belongs to unload_model", name)
	}
	if a.StopBefore && a.RestartAfter {
		return fmt.Errorf("action %q: stop_before and restart_after cannot both be declared: the action stops the engine itself, on the operation lock the restart would have to take again", name)
	}
	if a.StopBefore && a.StopEngine {
		return fmt.Errorf("action %q: stop_before and stop_engine cannot both be declared: that action is the stop, so there would be no removal for a stop before it to protect", name)
	}
	if hasHFPull {
		tool := a.HFPull.Tool
		if name != pullModelAction || tool == "" || tool != filepath.Base(tool) || strings.TrimSpace(a.HFPull.Dir) == "" {
			return fmt.Errorf("action %q: hf_pull belongs to pull_model and needs a tool file name and a dir", name)
		}
	}
	if hasLaunchModel {
		flags := a.LaunchModel.Flags
		if len(flags) == 0 {
			return fmt.Errorf("action %q: launch_model.flags needs at least one flag such as \"--model\"", name)
		}
		seen := make(map[string]bool, len(flags))
		for _, flag := range flags {
			if !strings.HasPrefix(flag, "-") || strings.ContainsAny(flag, " \t=") {
				return fmt.Errorf("action %q: launch_model.flags entry %q must be a flag such as \"--model\"", name, flag)
			}
			if seen[flag] {
				return fmt.Errorf("action %q: launch_model.flags lists %q twice", name, flag)
			}
			seen[flag] = true
		}
		// A flag PAIR clears is one it hands to the engine with no model in it, so it is
		// spelled the same way and has to stay out of the list it writes: a flag in both
		// would be set and emptied by one transaction, in an order no manifest states.
		cleared := make(map[string]bool, len(a.LaunchModel.ClearFlags))
		for _, flag := range a.LaunchModel.ClearFlags {
			if !strings.HasPrefix(flag, "-") || strings.ContainsAny(flag, " \t=") {
				return fmt.Errorf("action %q: launch_model.clear_flags entry %q must be a flag such as \"--model-id\"", name, flag)
			}
			if seen[flag] {
				return fmt.Errorf("action %q: launch_model.clear_flags lists %q, which launch_model.flags writes; a flag cannot be both", name, flag)
			}
			if cleared[flag] {
				return fmt.Errorf("action %q: launch_model.clear_flags lists %q twice", name, flag)
			}
			cleared[flag] = true
		}
		if a.LaunchModel.Resolve != "" && a.LaunchModel.Resolve != launchModelResolvePackPath {
			return fmt.Errorf("action %q: launch_model.resolve %q invalid (want %q)", name, a.LaunchModel.Resolve, launchModelResolvePackPath)
		}
	}
	if hasHFCache && strings.TrimSpace(a.HFCache.Dir) == "" {
		return fmt.Errorf("action %q: hf_cache.dir is required", name)
	}
	if hasHFCache && a.HFCache.Delete && name != "delete_model" {
		return fmt.Errorf("action %q: hf_cache.delete belongs to delete_model", name)
	}
	if hasHFCache && a.HFCache.Delete != (strings.TrimSpace(a.HFCache.Tool) != "") {
		return fmt.Errorf("action %q: hf_cache.delete and hf_cache.tool go together", name)
	}
	if hasRemovePath {
		if strings.TrimSpace(a.RemovePath.Path) == "" || strings.TrimSpace(a.RemovePath.Root) == "" {
			return fmt.Errorf("action %q: remove_path.path and remove_path.root are required", name)
		}
	}
	if hasHTTP && (strings.TrimSpace(a.HTTP.Method) == "" || strings.TrimSpace(a.HTTP.Path) == "") {
		return fmt.Errorf("action %q: http.method and http.path are required", name)
	}
	if hasHTTP {
		switch a.HTTP.ParamsIn {
		case "", actionHTTPParamsBody, actionHTTPParamsQuery:
		default:
			return fmt.Errorf("action %q: http.params_in %q invalid (want %q or %q)", name, a.HTTP.ParamsIn, actionHTTPParamsBody, actionHTTPParamsQuery)
		}
	}
	if a.ProgressProtocol != "" {
		if name != pullModelAction || !hasHTTP {
			return fmt.Errorf("action %q: progress_protocol requires the HTTP pull_model action", name)
		}
		if a.ProgressProtocol != pullProgressProtocolLlamaCPPModelsSSE {
			return fmt.Errorf("action %q: unsupported progress_protocol %q", name, a.ProgressProtocol)
		}
	}
	if a.Result != nil && (strings.TrimSpace(a.Result.Array) == "" || strings.TrimSpace(a.Result.Field) == "") {
		return fmt.Errorf("action %q: result.array and result.field are required when result is set", name)
	}
	if a.Result != nil && a.Result.InventoryField != "" {
		if name != "loaded_models" {
			return fmt.Errorf("action %q: result.inventory_field is only valid on loaded_models", name)
		}
		if !resultFieldNameRe.MatchString(a.Result.InventoryField) {
			return fmt.Errorf("action %q: result.inventory_field %q is not a valid field name", name, a.Result.InventoryField)
		}
	}
	if a.Result != nil && a.Result.Match != nil {
		m := a.Result.Match
		if strings.TrimSpace(m.Field) == "" {
			return fmt.Errorf("action %q: result.match.field is required when result.match is set", name)
		}
		if !resultMatchFieldPathRe.MatchString(m.Field) {
			return fmt.Errorf("action %q: result.match.field %q is not a valid object path", name, m.Field)
		}
		hasIn := len(m.In) > 0
		if hasIn == m.Nonempty {
			return fmt.Errorf("action %q: result.match requires exactly one of a non-empty in or nonempty=true", name)
		}
	}
	if a.Result != nil && a.Result.Residency != nil {
		if err := a.Result.Residency.validate(name); err != nil {
			return err
		}
	}
	if a.ModelResolution != "" {
		switch a.ModelResolution {
		case modelResolutionLMSGet:
			if !hasCmd {
				return fmt.Errorf("action %q: model_resolution requires a cmd action", name)
			}
			if !cmdReferencesModel(a.Cmd) {
				return fmt.Errorf("action %q: model_resolution requires the cmd to template {model}", name)
			}
		case modelResolutionLMSDiskPath:
			if !hasRemovePath {
				return fmt.Errorf("action %q: model_resolution %q requires remove_path", name, a.ModelResolution)
			}
		default:
			return fmt.Errorf("action %q: model_resolution %q invalid (want %q or %q)", name, a.ModelResolution, modelResolutionLMSGet, modelResolutionLMSDiskPath)
		}
	}
	return nil
}

// validate checks a residency declaration that can be judged from the declaring
// action alone: which action may carry one, and whether the three names the join
// needs are actually there. Whether Source names an action this manifest declares,
// and whether that action has rows to read, is checked by Manifest.Validate, where
// both actions are visible.
func (r *ActionResidency) validate(name string) error {
	if name != "loaded_models" {
		return fmt.Errorf("action %q: result.residency belongs to loaded_models, which is the action that answers what is being served", name)
	}
	if strings.TrimSpace(r.Source) == "" {
		return fmt.Errorf("action %q: result.residency.source is required: it names the action whose answer carries the pack rows", name)
	}
	if r.Source == name {
		return fmt.Errorf("action %q: result.residency.source must name another action: the one that says what is served has no rows to look a pack up in", name)
	}
	if r.Read != nil && (strings.TrimSpace(r.Read.Method) == "" || strings.TrimSpace(r.Read.Path) == "") {
		return fmt.Errorf("action %q: result.residency.read must give both a method and a path", name)
	}
	for _, field := range []struct{ key, value string }{
		{"path_field", r.PathField},
		{"row_path_field", r.RowPathField},
	} {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("action %q: result.residency.%s is required, and must name a field rather than be guessed from the answer", name, field.key)
		}
		if !resultFieldNameRe.MatchString(field.value) {
			return fmt.Errorf("action %q: result.residency.%s %q is not a valid field name", name, field.key, field.value)
		}
	}
	if r.RowKeyField != "" && !resultFieldNameRe.MatchString(r.RowKeyField) {
		return fmt.Errorf("action %q: result.residency.row_key_field %q is not a valid field name", name, r.RowKeyField)
	}
	return nil
}

// validatePlaceholders rejects any `{token}` outside the placeholders
// available to the platform or manifest-global action that contains it.
func (m *Manifest) validatePlaceholders() error {
	for key, platform := range m.Platforms {
		allowed := make(map[string]bool, len(allowedPlaceholders))
		for name := range allowedPlaceholders {
			allowed[name] = true
		}
		if platform.Install != nil {
			for _, artifact := range platform.Install.Artifacts {
				allowed["download_"+artifact.Name] = true
			}
		}
		if err := validatePlaceholderStrings(platform.templatedStrings(), allowed); err != nil {
			return fmt.Errorf("platform %q: %w", key, err)
		}
	}
	if err := validatePlaceholderStrings(m.actionTemplatedStrings(), allowedPlaceholders); err != nil {
		return err
	}
	hfAllowed := map[string]bool{hfHubCachePlaceholder: true}
	for name := range allowedPlaceholders {
		hfAllowed[name] = true
	}
	return validatePlaceholderStrings(m.hfActionDirs(), hfAllowed)
}

// hfActionDirs are the dirs of the hf_cache and hf_pull actions, which may also
// name {hf_hub_cache}.
func (m *Manifest) hfActionDirs() []string {
	var out []string
	for _, act := range m.Actions {
		if act.HFPull != nil {
			out = append(out, act.HFPull.Dir)
		}
		if act.HFCache != nil {
			out = append(out, act.HFCache.Dir)
		}
	}
	return out
}

func validatePlaceholderStrings(templates []string, allowed map[string]bool) error {
	for _, template := range templates {
		for _, match := range placeholderRe.FindAllStringSubmatch(template, -1) {
			if !allowed[match[1]] {
				return fmt.Errorf("unknown placeholder {%s} (allowed: %s)", match[1], strings.Join(placeholderList(allowed), ", "))
			}
		}
	}
	return nil
}

func placeholderList(placeholders map[string]bool) []string {
	out := make([]string, 0, len(placeholders))
	out = slices.AppendSeq(out, maps.Keys(placeholders))
	slices.Sort(out)
	return out
}

// templatedStrings collects every platform-local string the runner resolves
// placeholders in, so artifact placeholders stay scoped to their platform.
func (p Platform) templatedStrings() []string {
	var out []string
	out = append(out, p.Detect...)
	if p.Install != nil {
		out = append(out, p.Install.Run...)
		out = append(out, p.Install.Script...)
	}
	if p.Uninstall != nil {
		out = append(out, p.Uninstall.Run...)
		out = append(out, p.Uninstall.Remove...)
	}
	out = append(out, p.Runtime.Bin)
	out = append(out, p.Runtime.Args...)
	for _, cmd := range p.Runtime.Start {
		out = append(out, cmd...)
	}
	for _, v := range p.Runtime.Env {
		out = append(out, v)
	}
	out = append(out, probeStrings(p.Runtime.Ready)...)
	out = append(out, probeStrings(p.Runtime.Health)...)
	if p.Runtime.Stop != nil {
		out = append(out, p.Runtime.Stop.Cmd...)
	}
	return out
}

func (m *Manifest) actionTemplatedStrings() []string {
	var out []string
	for _, act := range m.Actions {
		if act.RemovePath != nil {
			out = append(out, act.RemovePath.Root)
			// Path may template caller params (e.g. {model}); validated at call time.
		}
	}
	// hf_cache and hf_pull dirs are checked by hfActionDirs. Action http.path / cmd are resolved from runtime params (e.g.
	// {model}), so they're validated at call time, not statically here.
	return out
}

func probeStrings(p *Probe) []string {
	if p == nil {
		return nil
	}
	return []string{p.HTTP, p.TCP}
}

// PlatformFor returns the platform block for the given goos/goarch.
func (m *Manifest) PlatformFor(goos, goarch string) (*Platform, bool) {
	p, ok := m.Platforms[goos+"/"+goarch]
	if !ok {
		return nil, false
	}
	return &p, true
}

// HostPlatform returns the platform block for the running host.
func (m *Manifest) HostPlatform() (*Platform, bool) {
	return m.PlatformFor(runtime.GOOS, runtime.GOARCH)
}

func validPlatformKey(k string) bool {
	parts := strings.Split(k, "/")
	return len(parts) == 2 && parts[0] != "" && parts[1] != ""
}

// resolvePlaceholders substitutes {token}s using vars and errors on
// any token not provided. Used at execution time once concrete values
// (bin path, chosen port, download path) are known.
func resolvePlaceholders(s string, vars map[string]string) (string, error) {
	var missing string
	out := placeholderRe.ReplaceAllStringFunc(s, func(tok string) string {
		name := tok[1 : len(tok)-1]
		if v, ok := vars[name]; ok {
			return v
		}
		if missing == "" {
			missing = name
		}
		return tok
	})
	if missing != "" {
		return "", fmt.Errorf("unresolved placeholder {%s}", missing)
	}
	return out, nil
}

// resolveArgs resolves placeholders across a slice (argv / args).
func resolveArgs(in []string, vars map[string]string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]string, len(in))
	for i, s := range in {
		r, err := resolvePlaceholders(s, vars)
		if err != nil {
			return nil, err
		}
		out[i] = r
	}
	return out, nil
}
