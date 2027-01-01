<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Microservice: Engine Manager (`nvpair-engine-manager`)

## 1. Purpose
A declarative, config-driven control plane for **local inference engines**
(currently Ollama, LM Studio, llama.cpp, vLLM, and Strata). It owns an engine's entire
lifecycle *except serving inference* — locate, install, launch, stop, restart,
health, and config-declared actions — so one uniform API manages any engine
across OSes with no per-engine code. A third party drops in a JSON manifest and
their engine's install/launch/controls "just appear" over the same API: the core
extensibility story for an open-source product.

### vLLM first enable and model selection

Enabling a newly configured vLLM installs the engine and leaves it enabled while
waiting for a model choice. It does not select, download, or load a default model.
The status has `installed:true`, `awaiting_model:true`, `running:false`, and
`healthy:false`; no vLLM serving process or loaded model is advertised. The
optional `awaiting_model` field is false or omitted in other lifecycle states.
The desktop shows **Select a model**, keeps the switch on, and offers **Add model**
and **Load** for downloaded models. A stopped engine hides its model controls.

An explicit Load saves the chosen model and performs the normal readiness-probed
start. Existing saved model arguments remain in effect, so upgrading preserves
an existing user's selection. Stop turns enabled intent off; normal shutdown
preserves it, including waiting for a choice. A failed first Load restores the
previous model-free enabled state. Eject stops the serving process, releases model
memory, clears the saved model selection, and returns to the enabled state waiting
for a choice. Eject during a Load cancels that load and returns to the same state.
Only explicit Stop disables the engine. No inactivity unload policy is added.
An enabled, installed model-selecting engine whose serving process crashes is
reported as awaiting a model again, keeping clients' ON state consistent with
the request-loading capability. The crash error remains available to the user.


### Request-triggered model loading

Requests through the PAIR vLLM endpoint may select a model that is already
completely downloaded on an enabled node. A request while awaiting a model loads
that model; a request for B while A is loaded switches to B after active A
responses finish. Requests for the same model can run concurrently. Other-model
requests form FIFO groups, so an ongoing stream is not interrupted by an automatic
switch and a queued switch is not starved by new requests for the old model.

A custom `--served-model-name` restricts advertisement to the currently served
aliases. Requests for an already served alias keep the current process. Cached
repository IDs are not advertised as API names while this option is configured.
After Eject, an alias alone cannot identify the cached repository to load; select
a model explicitly or remove the custom alias before relying on cached requests.

The proxy owns inference and response lifetimes; engine-manager alone validates
cached inventory and enabled intent and changes the serving process using the
normal launch transaction. Unknown or incomplete downloads are refused, explicit
OFF remains authoritative even with stale discovery, and failed switches restore
the previous model. Client cancellation removes queued work and cancels its pending
model preparation. Eject and Stop can still cancel a load. Preparation has a
10-minute budget including queueing; normal stream/body deadlines still apply
once inference starts. Clients must allow for cold model startup latency.

During an explicit turn-on or **Load** from OFF, `EngineStatus.enabled` can be
true before the engine manager saves ON. It saves ON after startup succeeds.
During that window, model preparation returns HTTP 503 (`engine is starting`)
without waiting for startup. If outdated routing sends a request to an engine
that is OFF, preparation returns HTTP 503 (`engine is disabled`). If Stop or
Eject interrupts a load started by a request, preparation returns HTTP 503
after the engine manager restores any settings the load changed. The proxy can
then try another node that advertises the requested model within its retry
budget. Requests on an already-enabled engine can still share a model load.

Before starting a model for a request, its effective `--revision` (default `main`)
must resolve to a complete cached snapshot. Another complete revision in the disk
inventory does not authorize a download of the selected revision. This check does
not restart an already served model or restrict explicit Load.

`modelsByEngine` for this engine lists complete cached models only while enabled;
`downloadedByEngine` remains the disk inventory even while disabled, and
`loadedByEngine` continues to identify only resident models. Enabled-but-empty
vLLM has no serving process and downloads nothing merely because it was enabled.
Native vLLM's direct engine port retains vLLM's own behavior; request-triggered
loading is provided by the PAIR proxy endpoint.

## 2. Scope
**In scope**
- Broker-coordinated argument/server/proxy settings, literal argument
  persistence, ownership validation and pinned peer settings synchronization.
  The normative operation and failure contract is
  [ENGINE_SETTINGS.md](../nvpair-ui-broker/ENGINE_SETTINGS.md); launch grammar is
  [LAUNCH_TEXT.md](LAUNCH_TEXT.md).
- Detect installation; **user-mode** install (HTTPS download + checksum-verify-when-pinned + run) per OS/arch.
- Lifecycle: start (with readiness probe), stop, restart, status, periodic health.
- The bundled LM Studio stop policy reads `lms daemon status --json`: a headless
  host uses `lms daemon down` to release its daemon and loaded models; a GUI host
  uses `lms server stop`, preserving the GUI and its models. Failed or
  unrecognized host status also uses `server stop`, so the host and models may
  remain in memory. An explicit `not-running` status requires no stop command.
  Detection and shutdown share a ten-second command
  timeout, followed by up to ten seconds to confirm server closure. Restart and
  shutdown use the same policy on every supported platform; custom stop commands
  remain unchanged.
- Persistent server-port changes preserve arguments, environment and unrelated
  manifest overrides. Resetting to the bundled port removes only shared and
  host-platform port overrides, deleting the file only when it has no other
  settings. Host-platform precedence must not override a successfully saved port
  on reload; malformed existing overrides fail the save and remain intact.
- Config-declared **actions** mapped to each engine's local control API:
  Ollama declares `list_models`, `loaded_models`, `pull_model`, `run_model`,
  `unload_model`, and `delete_model`; LM Studio declares
  `list_models`/`list_downloaded`, `loaded_models`, `pull_model`, `load_model`,
  `chat`, `unload_model`, and `delete_model` (`remove_path` with
  `lms-disk-path` resolution);
  llama.cpp declares list, loaded-list, pull, load, unload, and native cache
  delete with exact model ids. Strata declares list as a CLI command rather
  than a server call, loaded-list as `GET /v1/models`, pull and load through
  `launch_model` writing a `--family`/`--model` pair (a first start with no pair
  chosen takes the one the engine's own `launch --plan` says fits the machine),
  and unload as
  `stop_engine`. `loaded_models` reports
  models currently resident in memory, name-extracted via the same declarative
  `result` spec with optional nested-path and row filters: Ollama uses
  `GET /api/ps`, LM Studio filters nonempty `loaded_instances` from
  `GET /api/v1/models`, and llama.cpp matches nested `status.value == loaded`
  records from `GET /models`. Strata's `list_models` uses the same row filter on
  `component_status == "present"`: that command enumerates saved run configs,
  which outlive the model files they name, so PAIR's Strata inventory names only
  the configs the engine vouches for. A list whose every row is filtered is a
  successful **empty** inventory, not an unknown one. The desktop parses the raw
  `engine:action list_models` result for the local engine's own model list and
  applies the same exclusion, so the manifest filter and that parser change
  together. The manifest names the field, so an engine that stops reporting it
  yields an empty inventory rather than an unfiltered one.
- The bundled llama.cpp launch fixes `--sleep-idle-seconds 300`: after five
  minutes without inference work, a loaded model releases its model and
  KV-cache memory and wakes on the next request. The router child remains alive
  and can retain a residual backend GPU context. Its readiness probe requires
  `/props` to report `role:"router"`; a single-model listener is incompatible
  and must not be started or adopted because its `/models` contract does not
  expose router residency state.
- Per-engine stdout/stderr log capture and structured operational error records, surfaced via the errors pipeline.
- vLLM memory sizing uses native device telemetry or the installed runtime.
  Missing telemetry never implies shared memory: only verified integrated
  CUDA/ROCm or XPU devices, Apple Silicon Metal, or an explicit CPU engine use
  system RAM. Shared-memory readings reserve 3 GiB for runtime startup.
- A normalized node-level model list (`engine:models`): the union of each
  engine's advertised `modelsByEngine`, name-extracted through its declarative
  action result, plus the resident `loadedByEngine` from `loaded_models`.
  Engines using `advertised_models: "loaded"` advertise only served names.
  Enabled vLLM uses `advertised_models: "available"` to advertise complete cached
  models for request-triggered loading, subject to the custom alias restriction
  above. Its `list_models` disk inventory is also reported as
  `downloadedByEngine`, including while disabled; its `loadedByEngine` uses those
  cached repository IDs to identify resident rows. `requestableByEngine` carries
  loader capability independently of ON/OFF intent for the broker's local route
  updates. A successful empty inventory retains an engine key with `[]`; a
  missing, malformed or failed inventory omits the key. A watcher polls these
  lists and pushes `engine:models-changed` after load, unload, idle eviction,
  download or deletion changes them.
- Expose all of the above over the `engine:*` JSON-RPC surface to whatever orchestrates the service, plus an optional plain-HTTP LAN endpoint (`--http-port`, `GET /v1/models`) that serves the model list to a peer's discovery daemon (the list moved off the size-limited mDNS TXT onto HTTP).

**Out of scope**
- **Inference traffic** — stays with `nvpair-proxy`; this service never proxies `/api/chat` etc.
- **Multi-instance per engine and an MCP server** — future-additive, not v1.
- **The node's error list** — owned by `nvpair-errors`, which holds it as in-memory session state; this service only emits `errors:report` / `errors:clear`.
- Automatic deletion of persistent llama.cpp model-cache files.

## 3. Key Use Cases
- **Install an engine, user-mode**: `engine:install {engine:"ollama"}` downloads the per-OS user-scoped package (Windows/Linux standalone archive extracted into a user dir; macOS app bundle — never an elevated `Setup.exe` or `curl | sh`), checksum-verifies, extracts, re-detects.
- **Run lifecycle**: `engine:start` / `engine:stop` / `engine:restart` / `engine:status`, with readiness and health probes against the engine's loopback port.
- **Run a declared action**: `engine:action {engine, action, params}` → the manifest-declared HTTP call to the engine's loopback control API (e.g. `127.0.0.1:{port}/api/pull`). (Methods, notifications, and UI events all use the colon form `engine:*`, matching the POC UI and the `errors:*` notifications.)
- **Onboard a new engine (no code)**: a vendor adds `engines/<vendor>.json`; the generic runner exposes their lifecycle + actions immediately.
- **Edge case — already installed**: detect short-circuits install (idempotent).
- **Edge case — checksum mismatch**: install fails before `run`, is reported, and never executes an unverified payload.
- **Edge case — readiness timeout / crash**: failed readiness returns to Stopped; a later crash flips health and is reported.

### llama.cpp model sources

The node-owned engine settings `modelSource` field selects `huggingface` (default)
or `modelscope` for llama.cpp catalogue queries and downloads. It is saved as
host-platform `runtime.model_source` and included in launch snapshots. Changing
the source uses the existing preview/apply, revision, restart and paired-device
settings protocol; stopped engines stay stopped. Omitting the source in a
settings request preserves the current choice. Adopted process engines expose
read-only settings and reject source changes. Other engines omit the field.
The `engine:catalog` request accepts `modelSource` for a peer's saved choice.
Omitting it uses this node's setting. Only `huggingface` and `modelscope` are
accepted for llama.cpp; each source keeps its own browse/search cache.

Fetched catalogues coalesce concurrent callers and retain a complete cached
list if refresh fails. A transport or HTTP 5xx failure permits another attempt
after five seconds. Other failures, including HTTP 429 without `Retry-After`,
retain a two-minute backoff. A valid `Retry-After` delta or HTTP date is honored
for failed listings; the longest delay applies when several publishers or file
listings fail. These are cooldowns checked on the next request, not background
fetch timers. Catalogue request and response payloads are unchanged.

ModelScope's public GGUF catalogue is normalized through the same quantization
and generative-model filters as Hugging Face. Browse and search each read one
50-entry page by downloads, the largest ModelScope serves, and list each
candidate's files at most eight at a time. A repo with a speech, audio, image,
video, embedding or reranking marker in its tags or as words of its name is
dropped, even when it declares a chat task, as ModelScope does for some
embedding and speech repos. ModelScope declares no task for many chat repos, so
an unmarked repo without one counts as chat. The markers are a blocklist of the
families seen on ModelScope, so an unmarked non-chat repo can still be listed,
and a chat repo named after one, such as a prompt generator for an image model,
is dropped. A repo whose file list fails is left out of the cached list. The
fetch fails instead when more than a quarter of the file lists fail, when a
failure leaves no model, or when a browse list is empty, so the cache keeps
its previous list rather than one cut short. A fetch whose request ends or
times out first returns the models it listed. They are served when no complete
list is cached, but only until the two-minute failure backoff ends rather than
for the six-hour cache lifetime, and they never replace a complete list. The
browse list is cached apart from searches, so searches never evict it.

A loopback-only adapter translates ModelScope metadata and streams file
requests without forwarding Hugging Face
credentials. Requests must match the listener's exact Host and include a random
256-bit path token, which is redacted from engine output. Streams are bounded to
the accepted file size and must match the metadata SHA-256. The adapter advertises
`Accept-Ranges: none` and ignores Range/If-Range, returning complete files so
retries cannot accept unverified cached prefixes. Interrupted downloads restart
from zero. A transfer's final byte is withheld until size and checksum validation
succeeds. The pinned llama.cpp router remains
responsible for GGUF selection, cache layout, split files, progress and
cancellation. Its `MODEL_ENDPOINT` is overridden only for ModelScope; existing
Hugging Face endpoint configuration is preserved. No TypeScript download
implementation is used.

## 4. Open Questions / Risks
- **`engine:*` method stability**: the Broker forwards the namespace verbatim; evolve it additively and preserve `engine:get-installed` as the installed-engine query.
- **`severity` / `action` enums**: current wire values are `info|warning|error` and `dismiss|retry|none`; coordinate any future shared-enum expansion without changing existing values.
- **Risk — auto-restart policy**: off by default (opt-in manifest flag); revisit once a supervisor / Warden-equivalent exists.
- **Risk — dynamic port assignment**: manifest `port: 0` reserves the option; range/policy TBD (may move to a future supervisor).
- **Risk — admin-only installers**: `mode: "admin"` is a flagged, refused exception, not the default; product direction is strictly user-mode.
- **Risk — LAN-open inference bind (interim)**: inference engines default `runtime.bind` to `0.0.0.0` (ordinary engines stay loopback; a per-call `bind` re-pins). This is a deliberate, temporary exception to the loopback-only posture; narrow it once authenticated inference transport exists. The engine-manager `ec` control surface is already protected independently by pin-based mTLS.
- **Future — declared/tunable env layer**: `runtime.env` is static today. A "declared tunables" layer (manifest-declared knobs, UI/broker-overridable per start) is worth adding; by env-richness the priority is Ollama → llama.cpp/Jan → vLLM (LM Studio / GPT4All are flags/settings-driven, not env). Related: `runtime.env` is process-mode-only — extending it to command-mode start commands is a deliberate, still-open choice. See `MANIFEST.md` → "Engine config reference".
- **Model deletion where the vendor has no command (LM Studio)**: implemented via the generic **`remove_path`** action kind — a manifest-declared, param-templated path the runner removes with safety rails (must resolve under a declared allowed root, reject `..`/symlink escapes). LM Studio's `delete_model` uses `model_resolution: "lms-disk-path"` to map logical ids to on-disk files via `lms ls --json` before deleting under `{models_dir}`, then `restart_after` to bounce a running server: LM Studio answers `/v1/models` from an index built at startup and exposes no rescan, so clients keep being offered the deleted model until it restarts. Ollama deletes via `DELETE /api/delete` (no restart needed) and ejects via `unload_model` (`POST /api/generate` with `keep_alive: 0`). llama.cpp deletes native cache entries via `DELETE /models` with the exact model id in a URL-encoded query parameter; the router updates its inventory in-process, so it also needs no restart.

## 5. Requirements

**Functional**
- Load + validate per-engine JSON manifests (bundled + user dir); select the host `<goos>/<goarch>` block; resolve placeholders (`{bin}`, `{cli}`, `{port}`, `{download}`, `{install_dir}`). Install commands also receive resolved download and destination paths in child-scoped `NVPAIR_INSTALL_*` environment variables so shell reparsing cannot corrupt them.
- Support both `process` (owned foreground) and `command` (daemon + control-CLI) runtimes; execute detect / install / uninstall / start / stop / restart / status / health and HTTP **or** CLI actions; emit `engine:*` results and notifications.
- Bound process-mode stops: on Unix send SIGTERM to the owned process group, then SIGKILL after `runtime.stop.grace_s` (five seconds by default, capped at three seconds while the service shuts down); the SIGKILL also takes any helper processes left in the group; `signal:"kill"` skips the grace. On Windows, windowless managed engines require immediate `taskkill /T /F`.
- Emit `errors:report` / `errors:clear` on its stdio for the Broker to forward to `nvpair-errors`.

**Non-functional**
- Compiles and runs on Windows / macOS / Linux × amd64 / arm64.
- **User mode, no runtime admin/sudo**. The primary control channel is stdio
  or `--ipc`. The optional model-list listener uses plain HTTP on loopback and
  mutual TLS for pinned LAN peers. The cluster-control listener also requires
  mutual TLS for pinned peers.
- Engines bind loopback by default, but `runtime.bind` can open an inference
  engine to the LAN. `engine:start {bind}` can override this for one call,
  but a non-loopback `bind` is honored only when the `engine_allow_lan_bind`
  node setting is on — otherwise `engine:start` rejects it with `-32602`
  (`bind must be a loopback address`).
- Downloads use HTTPS, except for loopback HTTP, and are checksum-verified
  when the manifest pins a `sha256`.
- Fully testable end-to-end with no real engines, network, or installers in the test path.
- Small, readable, minimal-dependency.

Managed vLLM discovery and installation use the same resolved package set. The
resolver selects a stable release with compatible Python wheels, verifies the
published CUDA variant on Linux or the matching Metal release on macOS, and
locks the binary dependencies and hashes. When Metal requires build metadata
from commit-pinned MLX projects, explicit Update completes the dependency lock
before stopping the engine. Background checks never run source builds. Compatibility
warnings use the existing service error stream. The bundled recipe supplies
the version for a fresh installation. A Linux offer retains the CUDA requirement
of its selected wheel. Update compares it with the current driver's reported
support before stopping the engine. If the driver reports a lower capability,
the service withdraws the offer, publishes the updated engine state, and
resets the discovery schedule.

## 6. Inputs and Outputs

**Inputs** — from the orchestrator (`nvpair-ui-broker`) over stdio / `--ipc`, plus engine manifests from disk. Newline-delimited JSON-RPC 2.0 `engine:*` requests; manifest JSON (`engine`, `display_name`, `manifest_version`, `platforms{<os/arch>{detect, install, runtime}}`, `actions`). Every manifest is validated on load and rejected with a specific, human-readable error if malformed; manifests are read-only to this service.

`EngineStatus` object (returned by `engine:status` and `engine:get-installed`):
```json
{
  engine: string
  display_name: string
  installed: boolean
  running: boolean
  starting?: boolean
  awaiting_model?: boolean
  healthy: boolean
  port: number
  update?: { currentVersion, latestVersion, releaseUrl, installType, downloadUrl? }
  updateNoticeDismissed: boolean
  updateCheckFailure?: { reason, lastSuccessAt?, nextRetryAt? }
}
```

`update` is the newer release the engine manager's own update watcher last found for an installed engine, and is absent when none is known. The watcher checks the vendor shortly after startup and then about every six hours, with jitter, and publishes any change through `engine:state-changed`. Clients render `update` and do not schedule checks. Setting `NVPAIR_NO_UPDATE_CHECK` to a non-empty value turns the watcher off.

The `port` in `EngineStatus` is where PAIR routes to that engine: normally the engine instance's own port, but for a Strata instance the person launched through the desktop app — adopted via its `*.ready.json` record — possibly the app host's own gateway port. Strata always keeps a per-launch API key on an instance the app started, and that port refuses requests carrying a key PAIR never sees; the app's host process, on the other hand, serves the OpenAI surface keyless by default and forwards to the instance with the key it holds. The manager discovers that host at runtime: it matches the manifest's `app_host.argv_marker` against process command lines, ties the instance to that host by walking the ready record's `pid` up the process tree to the host's pid — or, because the app detaches its control runtime from the host's tree on every OS (confirmed on Windows and macOS), by a process on that walk carrying the `--die-with-pid <host pid>` lifetime flag (the tied process dies with the host it names, so the tie cannot outlive the launch it certifies) — lists the host's loopback listeners, and publishes only a listener that answers the manifest's `app_host.probe` — an unauthenticated `GET /v1/models` that must reply with the OpenAI list shape. Refusal (including a gateway the person keyed on Strata's Serving page), a missing host, or an instance the host did not launch all mean no override: the published port stays the instance's own and inference stays refused. The gateway port is a routing publication only — health probes, engine actions, and state-file matching (including future capacity reads) keep using the engine's own port — and it is never a credential: discovery reads command-line arguments, the OS listener table, and one unauthenticated request, never an environment or a key-bearing file. Quitting the app drops the override on the next status observation. The tie lives in those state records rather than in how the manager first found the instance, so a model the person reloads through the app finds its gateway again on a later sweep even though the returning instance answered the very port the manager was already probing. The broker's advertising and proxy-liveness probe follows this published port, so the Strata app's host must answer `GET /health` with 200 — it does, verified against the packaged app's host (the reply is the app's own page; only the status counts).

When the LM Studio host or detected CLI path changes, the manager refreshes the update action for the same product and installed version. It publishes a changed offer even if the engine is still running at the same port. If it cannot read the host, it keeps the last confirmed offer and schedules a fresh check for the next watcher sweep. A confirmed change of product or version clears the previous offer.

For llama.cpp, the manager reads `/props` from a running server or runs `llama-server --version` for a stopped installation. The command has up to 30 seconds on macOS and five seconds on Windows and Linux. On macOS the complete discovery request has 50 seconds for the local checks and release lookup. A controller allows up to one minute for a peer’s llama.cpp check, since the peer may be a Mac. An earlier caller deadline still applies.

For a GitHub rate limit that blocks a requested update, `engine:update` includes the earliest retry time in `error.data.retryAt` (Unix milliseconds). For a peer update, the target publishes the same `retryAt` on its `errors:report`.

A failed check publishes `updateCheckFailure` and keeps the last confirmed offer. The reason is `github-rate-limit` or `check-failed`. Times are Unix milliseconds. `lastSuccessAt` is present after a successful check for this installation in the current service session. `nextRetryAt` is the scheduled retry when automatic checks are enabled. The next successful check clears the failure. GitHub limits with a server deadline are retried around that deadline. Without a usable deadline, the shared cooldown starts at 30 minutes. Repeated secondary limits without a deadline double it up to six hours. Other lookup failures are retried in about 30 minutes. If a lifecycle operation prevents or invalidates the check, the next sweep retries without publishing a new failure.

When the hourly GitHub REST quota is exhausted, llama.cpp, Ollama and managed vLLM on Apple Silicon can use the selected release’s public GitHub metadata. External vLLM installations use the public latest-release redirect. Managed Linux vLLM and LM Studio use their own upstream sources. Managed offers still require matching platform archives and their published SHA-256 digests. A missing or unreadable list fails the check.

The GitHub API request has up to 10 seconds. If the hourly quota is exhausted, the public release lookup gets up to 10 seconds of its own for all requests combined. Each release lookup has a 20-second limit including time spent waiting for another lookup of the same repository. Cancellation or an earlier caller deadline stops the lookup sooner.

`LogLine` object (entry in `engine:logs`):
```json
{ time: string, stream: "stdout" | "stderr", text: string }
```

Errors are emitted with the `nvpair-shared/errors.ServiceError` wire shape (`id`, `message`, `severity`, `action`, …), mirrored locally in `reporter.go` with identical JSON tags. `id` follows `engine-manager:<class>:<engine>`; the Broker stamps `nodeId` / `timestamp`.

When startup output identifies a Metal out-of-memory failure, the error message
includes an explanation that available GPU memory is insufficient and advice to
unload models from other engines or free memory before retrying. Classification
is shared across engine names, process and privately captured command launches,
and host platforms; it depends on the emitted Metal diagnostic rather than the
engine or OS. Commands use this capture when custom launch arguments or environment
are supplied. The public error retains its existing engine or command context before the advice
and appends the bounded, redacted diagnostic tail under `Engine details:`. The
original error cause remains available. Detection occurs after redaction and
survives subsequent traceback truncation. The tail is bounded to 8 KiB. Unrelated
failures keep their existing explanations and lifecycle behavior. Cancellation
and expired operation deadlines are identified from the operation context as
well as the returned error; both the interruption and any underlying subprocess
error remain available, without being reclassified as memory failures.

Example request:
```json
{"jsonrpc":"2.0","id":1,"method":"engine:install","params":{"engine":"ollama"}}
```

**Outputs** — JSON-RPC responses/notifications to the orchestrator; spawned engine OS processes; loopback HTTP to the engine's control API; `errors:report` / `errors:clear` notifications the Broker forwards to `nvpair-errors`. Lifecycle is not a hot path; error emits are best-effort (no-op if `nvpair-errors` is down). stdout writes are serialized so frames never interleave.

Example error notification:
```json
{"jsonrpc":"2.0","method":"errors:report","params":{"id":"engine-manager:install-failed:ollama","message":"sha256 mismatch","severity":"error"}}
```

## 7. API / Interface Contract
The stdio interface toward the local orchestrator (`nvpair-ui-broker`) is the primary surface. In addition, a clustered node serves a cluster-scoped remote-control surface (the `ec` service) directly over pin-based mTLS — engine-manager terminates that mTLS itself (see §7.2), the one place inter-node crypto lives here rather than in the orchestrator.

### 7.0 Methods and notifications
All traffic is JSON-RPC 2.0, newline-delimited over stdio (default) or `--ipc` (Unix domain socket / Windows named pipe).

Requests (caller → service):

| Method | Params | Result |
|--------|--------|--------|
| `engine:get-installed` | — | `{ engines: [EngineStatus] }` for every engine this host can run; an engine whose manifest has no block for the host's OS and CPU is left out |
| `engine:describe` | `{ engine }` | the engine's manifest |
| `engine:status` | `{ engine, port? }` | `EngineStatus`; an error for an engine this host cannot run |
| `engine:install` | `{ engine }` | `EngineStatus` (after install) |
| `engine:check-updates` | `{ engine }` | `{ updateAvailable: null }` when the engine is absent or no applicable update is available. A newer release yields `{ updateAvailable: { currentVersion, latestVersion, releaseUrl, installType, downloadUrl? } }`. `releaseUrl` links to release information. `installType` is `managed` or `external`. External offers include `downloadUrl` for the vendor's update page. Failed release lookups return an RPC error and publish `EngineStatus.updateCheckFailure` while retaining the last confirmed offer. A successful result refreshes `EngineStatus.update` and clears the failure, so this is the "check now" path; scheduled checks are the watcher's. |
| `engine:update` | `{ engine }` | `EngineStatus` after updating a local managed installation. Checks ownership and preserves the running or stopped state. External installs are refused. |
| `engine:dismiss-update-notice` | `{ engine, latestVersion }` | `null` after recording the current offer's version in `engine-state.json`. Repeated requests for the same current offer succeed. A superseded offer or a persistence failure returns an error. |
| `engine:remote-dismiss-update-notice` | `{ node, engine, latestVersion }` | Forwards the acknowledgment to the selected pinned peer. Its engine status carries `updateNoticeDismissed` and retains the update offer. Older peers omit the field. |
| `engine:uninstall` | `{ engine }` | `EngineStatus` (after removal) |
| `engine:uninstall-managed` | — | `{ engines: [{ engine, removed, error? }] }` — removes the engines this service installed, selected by their install marker, each through the `engine:uninstall` path. Backs both clients' "reset all data"; the platform uninstallers reach the same code through `--uninstall-managed` because they have no broker. Neither `removed` nor `error` means the engine was left alone as not ours. |
| `engine:start` | `{ engine, port?, bind? }` | `EngineStatus` (after readiness); a non-loopback `bind` is rejected with `-32602` (`bind must be a loopback address`) unless the `engine_allow_lan_bind` node setting is on |
| `engine:stop` | `{ engine }` | `EngineStatus` |
| `engine:restart` | `{ engine }` | `EngineStatus` |
| `engine:action` | `{ engine, action, params, opId? }` | the engine's raw response; `opId` names a `pull_model` request on its download's frames (§14) |
| `engine:cancel-pull` | `{ engine, model }` | `null` once the transfer has stopped and its cleanup has settled |
| `engine:set-port` | `{ engine, port }` | `EngineStatus` (after saving and applying the port) |
| `engine:logs` | `{ engine }` | `{ lines: [LogLine] }` |
| `engine:errors` | — | `{ errors: [ServiceError] }` |
| `engine:models` | — | `{ models: [string], modelsByEngine?, loadedByEngine?, downloadedByEngine? }` — advertised, loaded, and downloaded model lists |
| `engine:catalog` | `{ engine, platform?, arch?, query?, modelSource? }` | `{ models: [CatalogModel], source, platform?, arch?, fetchedAt?, searchable?, query? }` — the models an engine can **download**. Ollama, LM Studio, Strata, and vLLM each have their own source; llama.cpp uses its selected source. Ollama's is compiled in (`catalog/ollama-models.json`, no network), LM Studio's is the `lmstudio-community` Hugging Face org fetched live and cached, and llama.cpp's Hugging Face browse list is the GGUF repos of `ggml-org`, `bartowski`, and `unsloth`, fetched live and cached, offered as `repo:Q4_K_M`. vLLM offers open, text-generating safetensors repos from Hugging Face. Strata's is read from the installed `strata` CLI (no network, cached like the others) and its ids are exactly the `family/quant` pair its install and launch commands take, so the list cannot name a model this install would refuse; rows carry no size, since that engine publishes a size only per individual model. Both llama.cpp and vLLM are `searchable`: a `query` searches llama.cpp's selected source for GGUF repos or Hugging Face for vLLM safetensors repos, each query cached on its own, and is echoed back; a query over 100 characters is an error rather than being shortened; other sources ignore it and return their whole list. `platform` and `arch` are the GOOS and GOARCH the models will be installed on; omitting both means this host, and naming a platform without an arch leaves the arch unknown rather than borrowing this host's. `appleOnly` rows (MLX) are kept only for a `darwin`/`arm64` target. An engine with no curated source is an error, not an empty list. The Ollama reply is a single multi-megabyte frame — every hop on its path must allow `jsonrpc.WorkerFrameBytes`. |
| `engine:remote-get-installed` | `{ node }` | `{ engines: [EngineStatus] }` from the remote node |
| `engine:remote-install` | `{ node, engine, start? }` | `{ opId, status }` after the remote install. Error `-32001` means the peer reported a terminal failure. |
| `engine:remote-check-updates` | `{ node, engine }` | The target's `engine:check-updates` result, including its vendor URL for an external installation. A failed release lookup returns an error and updates the target's `updateCheckFailure`. |
| `engine:remote-update` | `{ node, engine }` | `{ opId, status: EngineStatus }` after the target updates its managed installation. Progress is published as `engine:remote-progress` with `op: "update"`. Error `-32001` identifies a peer-reported terminal failure. Transport failures use `-32000`. |
| `engine:remote-pull-model` | `{ node, engine, model?, params?, opId? }` | `{ opId, result }` after the remote pull; `opId` is the caller's, or one minted for it (§14) |
| `engine:remote-load-model` | `{ node, engine, model }` | the remote action result |
| `engine:remote-unload-model` | `{ node, engine, model }` | the remote action result |
| `engine:remote-delete-model` | `{ node, engine, model }` | the remote action result |
| `engine:remote-cancel-pull` | `{ node, engine, model }` | the remote cancellation result |
| `engine:remote-start` | `{ node, engine, port? }` | `EngineStatus` from the remote node (manifest `runtime.bind`; no per-call bind on the remote path) |
| `engine:remote-stop` | `{ node, engine }` | `EngineStatus` from the remote node |
| `engine:prepare-shutdown` | — | `null` once the shutdown sweep, and any retry of a failed stop, has finished; the sweep also stops every download, waiting up to 4 s for them; per-engine stop failures, and downloads still stopping, are logged, not returned |
| `shutdown` | — | `null` |
| `log/set-level` | `{ level }` | `{ level }` |

Ordinary `engine:status` and `engine:get-installed` calls return the current
state while an engine is starting, stopping, or changing ports. They do not
wait for the operation to finish. A positive `port` in `engine:status` selects
the port for that request without changing the saved port. It waits for an
active operation before checking. A delayed check cannot overwrite a newer
stop or port change.

Reading, previewing, or validating launch settings does not invalidate a pending
status check. Applying settings still does.

`engine:models` waits up to five seconds for active operations and model
queries. If that time expires or a status check cannot complete, this RPC can
return a partial list. `GET /v1/models` instead returns 503 in those cases, so
peers keep their previous model list. If only one engine's model-list action
fails, the HTTP response still includes results from engines that succeeded.
Concurrent callers share one live sweep instead of each starting another —
the watcher tick, this node's scanner, and every peer's scanner otherwise
pile up a CLI subprocess each. A completed action that can change a model
list invalidates both a still-running sweep (it predated the change) and any
`cache_ttl_seconds` CLI cache, so that action's effect is visible to the very
next question.

Pinned peers can subscribe to `GET /v1/engine-settings/events?include=update-notices`.
In addition to the settings snapshots and heartbeats, the stream sends
`{"updateNoticesChanged":true}` on connection and after a new dismissal is saved.
The observer emits `engine:remote-update-notices-changed {nodeId}` using the
authenticated stream's owner. Clients fetch that node's current engine status.
Subscribers omitting the query continue to receive only settings snapshots and heartbeats.

Notifications (service → caller): `ready{version}`, `engine:state-changed{EngineStatus}`, `engine:models-changed{engine, models}` (pushed when an engine's served, loaded-in-memory or downloaded model list changes; `models` is the full `engine:models` shape), `engine:install-progress{engine, stage, percent?, error?}` (`error` on the terminal `failed` frame), `engine:pull-progress{engine, model, op, stage, percent?, message, opIds?}` (live progress for a local model pull driven via `engine:action{action:"pull_model"}` — the local counterpart of `engine:remote-progress`; `opIds` names the requests the frame speaks for by the `opId` each was sent with, and is absent when none named one), `engine:remote-progress{opId, node, engine, model, op, stage, percent?, message, opIds?}` (live progress relayed from a remote install, update, or pull; `opId` is the one an `engine:remote-pull-model` was sent with, or else one minted for the operation, and `opIds`, on the frame a pull's download ends on, names the download's other pulls that ended here before that pull did; `model` is set for a pull and absent for an install or update), and `errors:report` / `errors:clear` (consumed by `nvpair-errors` via the Broker). `install` / `update` / `start` / `stop` / `restart` / `action` / `remote-*` each run in their own goroutine so the read loop never blocks; their responses arrive when the op completes.

`percent` on all three progress notifications follows one rule: it is present only when the step is measurable (download bytes, byte-progress pulls) or terminal (`100` on install `done` / `already-installed`, `-1` on install `failed` and pull `error`). An indeterminate step omits it — the install `verified` and `installing` stages always do, because the install command is opaque — and a consumer renders the stage alone rather than a percentage.

Example `engine:install-progress` (stdout):
```json
{"jsonrpc":"2.0","method":"engine:install-progress","params":{"engine":"ollama","stage":"downloading","percent":42}}
{"jsonrpc":"2.0","method":"engine:install-progress","params":{"engine":"ollama","stage":"installing"}}
```

Example `engine:pull-progress` (stdout):
```json
{"jsonrpc":"2.0","method":"engine:pull-progress","params":{"engine":"ollama","model":"llama3.2","op":"pull","stage":"pulling","percent":62,"message":"pulling","opIds":["t41"]}}
```

### 7.1 Versioning
- `engine:*` method names are namespaced and additive — new methods, never breaking changes to existing ones.
- `manifest_version` gates manifest-schema evolution: unknown optional fields are ignored (backward-compatible growth); a version higher than supported is rejected.

### 7.2 Remote engine management (the `ec` surface)
With `--control-port` and a clustered `--cluster-dir`, engine-manager serves a cluster-scoped remote-control surface over pin-based mTLS (`nvpair-shared/clustertrust`): it presents this node's cluster leaf, requires a client cert, and `403`s any caller that isn't a byte-for-byte pinned cluster peer. The listener is bound whenever `--control-port` is set and admits callers by live membership — its leaf is resolved per handshake, so an unclustered node presents none and every handshake is refused — so no restart is needed on `cluster:identity-changed`; the broker registers `ec` whenever a cluster dir is configured. Routes under `/v1`: `GET /engines`, streaming `POST /engines/install`, `/engines/update`, and `/models/pull` (chunked NDJSON — zero+ `{"type":"progress"}` frames then one terminal `{"type":"result"}`/`{"type":"error"}` frame; a pull's stream carries only the frames of the download its request runs as, and its progress frames and result name that download in `download`, the peer's ID for it), non-streaming `POST /engines/check-updates` returning `{ updateAvailable }`, non-streaming `POST /models/{load,unload,delete,cancel-pull}`, and non-streaming `POST /engines/{start,stop}` returning `EngineStatus`.

The `engine:remote-*` methods are the client half. Engine-manager subscribes to the broker relay with `discovery:subscribe{services:[ec]}` and replaces its `ec` directory from each `discovery:nodes` snapshot. Admission requires `identityVerification: "local"`, or `identityVerification: "pinned"` with `trusted: true`, together with an `ec` service, a nonzero service port, and at least one candidate address. Entries are keyed by verified `hostUuid`; owned local records need no peer pin for directory admission, and unverified records are excluded.

For each call, engine-manager resolves the target `node` from that directory, refreshes the live mesh, and requires clustered membership and a current target pin before dialing the `ec` surface over mTLS. It relays each streamed progress frame up as `engine:remote-progress` (keyed by the `opId` the caller named a pull with, or else a minted one) and settles the request on the terminal frame. Remote install, update, and pull run for the operation's full duration (no broker-imposed timeout); remote stop and model unload are fast request/response. Remote start, model delete, Ollama, vLLM, and Strata model loads (a vLLM or Strata load restarts the engine on the new model), and download cancel can answer only after slow work on the peer — an engine reaching readiness, a model loading, a download stopping — so they use the readiness-sized response budget, and remote start waits for the engine's bounded readiness result.

The remote client reads NDJSON one line at a time with the shared worker-path
8 MiB buffer limit (`remoteStreamFrameBytes = maxFrameBytes`), including the line
delimiter. This accommodates terminal model-pull results containing accumulated
CLI output. The limit applies to each progress, result, or error frame
independently; the total stream may exceed 8 MiB over a long operation. Blank
lines are ignored. An oversized frame, a read error, malformed frame JSON, or
EOF without a result frame fails the remote request; a terminal error frame also
fails it with the peer's error message.

## 8. Dependencies
- **Upstream**: the orchestrator that spawns it and forwards `engine:*` (`nvpair-ui-broker`).
- **Downstream**: `nvpair-errors` (via the Broker's `errors:report` / `errors:clear` forwarding); the managed engine processes.
- **External**: engine vendors' download URLs (HTTPS; checksum-pinned when a `sha256` is set, else HTTPS-only with a warning); first-party `nvpair-shared/applog` (logging + `log/set-level`) and `nvpair-shared/clustertrust` (pin-based mTLS). The `nvpair-shared/errors` wire shape is mirrored locally with identical JSON tags. No third-party runtime services.

## 9. Data Ownership
- **Owned**: the in-memory engine registry (parsed manifests + per-engine runtime state) and per-engine log/error ring buffers — transient only.
- **Source of truth**: no — `nvpair-errors` owns the node's error list (in memory, for the session); model inventories belong to the engines; manifests on disk are authored elsewhere.
- **Storage**: in-memory; manifests read from the per-user data dir's
  `engines/*.json` (`%LocalAppData%\Nvidia Corporation\Personal AI Router` on
  Windows, `~/.config/Nvidia Corporation/Personal AI Router` on Linux, and
  `~/Library/Application Support/Nvidia Corporation/Personal AI Router` on
  macOS) plus bundled `manifests/*.json`. Each engine's model store is declared
  as `models_dir` outside that data dir (`~/.ollama`, `~/.llamacpp`,
  `~/.lmstudio/models`, `~/.cache/huggingface`) so neither an engine uninstall nor the app-level data
  purge removes downloaded models; clearing one is the user's own choice, made
  per model through `delete_model`.

  Removing an engine deletes only the paths its manifest's `uninstall.remove`
  names, and never its `models_dir`. The store is recognised by file identity,
  not by path: a store reached through a symlink keeps both the link and the
  directory it leads to, and a spelling that differs only in case is the store
  wherever the filesystem says so. Removal unlinks a symlink or junction rather
  than following it, and refuses a target that is the store or inside it.

  One persisted file: `installed-by-pair.json` in the engine's managed install
  directory (normally `engine-bin/<engine>` under app data, or the platform's
  explicit `install_dir`), written after an install this service performed. It is the only record distinguishing an
  install PAIR made from one the user made themselves, which an engine whose
  vendor script chooses its own destination cannot be told apart any other way,
  and it gates both `engine:uninstall` for such an engine and
  `engine:uninstall-managed`. No database.

## 10. Design Constraints
- **Performance**: each shared check started by a status request has a
  four-second limit. These checks do not hold the lock used by start, stop, or
  port changes. Engine operations retain their own readiness and shutdown time
  limits.
- **Scalability**: a handful of engines per node; one managed instance per engine in v1.
- **Reliability**: best-effort; readiness + health probes; automatic restart on crash is planned but **not yet implemented** (see §4); install is one-shot and idempotent (detect short-circuits).
- **Security**: **user mode only — no admin/sudo at runtime** (escalation reserved for product install and uninstall time: the Windows uninstaller is elevated and runs `--uninstall-managed`, which for that reason loads only the manifests compiled into the binary, never the user-writable override directory); both optional LAN listeners terminate pin-based mTLS and reject unpinned peers — the read-only model-list listener (`em`) because a node's model inventory is cluster data, and the `ec` control listener because its routes are privileged; `em` additionally serves plaintext on loopback only, for this node's own scanner; engines bind loopback by default, but a manifest's `runtime.bind` may open an inference engine to the LAN; a per-call `bind` overrides it for one call, but a non-loopback value is honored only when the `engine_allow_lan_bind` node setting is on, otherwise `engine:start` rejects it with `-32602` (`bind must be a loopback address`); downloads are HTTPS-only (plain HTTP only from loopback) and checksum-verified before execution when the manifest pins a `sha256` (an unpinned fetch is HTTPS-only with a loud warning, like a `script` install).
- **Compliance**: no PII; payloads carry engine/model identifiers and error messages only.

## 11. Assumptions
- The orchestrator owns the stdio/IPC pipe and is the only peer; on parent exit (stdin EOF) the service shuts down cleanly — no reconnect or buffering.
- Manifests are either well-formed (validated) or rejected; authors keep `engine:*` and manifest shapes stable per the versioning rules.
- Engines bind loopback unless the manifest's `runtime.bind` opts otherwise; a per-call `bind` overrides for one call, but a non-loopback value is honored only when the `engine_allow_lan_bind` node setting is on, otherwise `engine:start` rejects it with `-32602` (`bind must be a loopback address`); the engine's own startup banner is not trusted — the readiness probe confirms the actual bind.
- `nvpair-errors` is best-effort; its absence degrades to local logs only.

## 12. Failure Modes and Mitigations
- **Download / checksum failure on install**: engine stays NotInstalled. → Fail fast before `run`; `engine:install-progress` error + `errors:report` (`engine-manager:install-failed:<engine>`); never execute an unverified payload.
- **Engine fails its readiness probe**: start never reaches Running. → Bounded ready timeout → back to Stopped; structured error; no half-started state.
- **Engine process crashes**: engine unavailable. → A watcher flips state, emits `engine:state-changed` + `errors:report` (`engine-manager:exited:<engine>`); the parent's supervisor reports if the *manager itself* dies. (Automatic restart is planned — see §4 — not yet implemented.)
- **A status check overlaps a stop or port change**: an old result could restore
  the previous state. → Ignore the result when engine state has changed since
  the check began. A later status read sees the newer state.
- **`nvpair-errors` unavailable**: failures absent from the node's error list. → The Broker no-ops the forward; local applog + ring buffers still hold everything.
- **Invalid / unknown-OS manifest**: that engine is unusable. → Reject at load with a specific error; other engines unaffected.
- **Remote stream frame exceeds its limit**: the initiating node fails the
  remote request and closes the response body. An oversized terminal result can
  arrive after the peer has completed the install or model pull; failure to read
  that result does not roll back the peer's completed operation.

## 13. Observability
- **Logging**: structured `slog` to stderr via `nvpair-shared/applog` (captured by the parent's debug panel); per-engine stdout/stderr ring buffers; key events — install fetch/verify/run outcomes, start/ready/stop transitions, health flips, action invocations, every failure.
- **Metrics**: no dedicated counters or metrics endpoint in v1.
  `engine:status` reports current state, and `engine:errors` reports recent
  failures.
- **Alerts**: surfaced through the errors pipeline — `errors:report` for install/start/health failures and manager crashes; the UI's error list is the alerting surface for v1.

## 14. Sample usage
The operator opens the UI; the Broker calls `engine:get-installed`, which returns each manifest's `EngineStatus` (e.g. Ollama `installed:true, running:false`). To set up a missing engine, the Broker sends `engine:install {engine:"ollama"}`: the service downloads the per-OS user-scoped package, checksum-verifies it, runs it user-mode, and re-detects — progress streaming as `engine:install-progress` notifications.

The operator starts it: `engine:start {engine:"ollama"}` resolves the manifest runtime (`OLLAMA_HOST` = `{host}:{port}`, `{host}` from `runtime.bind` defaulting to `127.0.0.1`; per-call `port`/`bind` override either, but a non-loopback `bind` is honored only when the `engine_allow_lan_bind` node setting is on, otherwise the start is rejected with `-32602`), spawns the process, and waits for the readiness probe before reporting `running:true, healthy:true` in the response and an `engine:state-changed` notification. A periodic health probe keeps the state current; an unexpected exit emits `engine:state-changed` + `errors:report`. If something is already serving the port, `start` **adopts** it instead of spawning a duplicate.

On Windows, update discovery and execution may reclaim a retained Ollama or
llama.cpp listener after a reinstall. Both require the standard marked
installation, the matching executable on its port, and model locations outside
the installation for the running and configured engines. If PAIR cannot verify
the listener or its model locations, the managed updater declines it.

The operator stops it: `engine:stop {engine:"ollama"}` signals a process the service owns. For an **adopted** engine (no owned process), it resolves the PID bound to the port and terminates it only when that process is running the binary we manage — reclaiming an orphan a prior run left on our own managed port; a genuinely foreign listener (a different image on a different port) is declined with an error naming its PID and image. A user-initiated `stop` records the OFF intent regardless (even when the RPC returns an error), so the health loop and restore-on-restart don't flip the engine back on — clients must not treat a stop error as proof the OFF choice was discarded. The cluster `ec` stop endpoint shares this semantics and may return HTTP 500 while OFF is persisted.

The operator pulls a model: `engine:action {engine:"ollama", action:"pull_model", params:{name:"llama3.2"}}` issues the manifest-declared `POST 127.0.0.1:{port}/api/pull`. The model, in `params.name` or `params.model`, keys the download's frames and its cancel, so a pull that names none is refused with `-32602`. A client may also name the request with a top-level `opId`, beside `params` rather than in them, since they go to the engine verbatim: 1 to 128 characters from `A-Z`, `a-z`, `0-9`, `.`, `_`, `:` and `-`, an empty one counting as none. Any other is refused with `-32602`, and the read loop claims nothing for it, so no cancel counts it among the requests it stopped. Telling its own requests apart is the client's job, so an `opId` need not be unique.
Because the action is `pull_model`, the request is routed through the streaming pull path (not the buffered `engine:action` reader): each `/api/pull` status line is emitted as an `engine:pull-progress` notification — so a local pull shows live download progress just like a remote pull's `engine:remote-progress` — and the request settles with the pull's terminal result line.
Frames are coalesced (only a change in `stage` or `percent` is emitted) so a chatty engine that streams many byte-progress lines per layer doesn't flood subscribers.
Streaming Ollama and llama.cpp pulls use a 30-minute inactivity watchdog that is refreshed only when a layer/file completed-byte count advances, allowing active downloads to exceed 30 minutes without letting duplicate progress or heartbeat frames keep a stalled pull alive.
Whichever engine runs it, a pull ends with exactly one terminal frame, local or relayed to a remote initiator: `stage:"success", percent:100` once the model is installed (for Ollama, as soon as its `{"status":"success"}` line arrives; a stream that closes without that line or an error record was cut off and is a failed pull), `stage:"cancelled"` when a cancel stopped it, or `stage:"error", percent:-1, message:<why>` in addition to the JSON-RPC error. A UI whose synchronous call already timed out on a long download still converges off "pulling"; a request that joins a download already in flight shares that download's frames rather than adding its own, as does a request a cancel stopped before it started while another download of that model is still registered, or once the model's outcome has been reported while the request was outstanding. Such a request settles as one joined to the download the cancel stopped along with it would, once that download has stopped and with how it ended, or answers `cancelled` when the cancel found no download running. It never takes another download's result: a retry that installed the model meanwhile reports its own success. A peer relays its frames through a progress hub that drops what a slow stream has no room for, the terminal frame included, and streams one download's frames to every pull that shares it, and to no other. So a remote initiator holds back the terminal frame a stream carries, and only the last of the download's pulls outstanding there sends one: the frame it held when that agrees with its result, or else one built from the result (`cancelled` for a `{"status":"cancelled"}` result, `error` for a failed stream). That frame names, in `opIds`, the download's pulls that ended there before it, by the `opId` on their frames, so a client that follows its pull by `opId` hears how the download ended even when another pull sent that frame. The peer names the download on a pull's progress frames and on its result, and the initiator takes two pulls for one download when the peer named the same download for both or, until it has named both, when no cancel was sent between them, so a retry sent after a cancel never holds back the cancelled download's outcome.
A CLI-driven pull (LM Studio's `lms get`) has no structured progress, so its carriage-return redraws are parsed into `stage:"downloading"` frames carrying a percent, after the one `stage:"pulling"` marker; it retains the fixed 30-minute action timeout, and a pull stopped by that timeout fails saying the download did not finish within it. If the CLI did not confirm that stop, the pull instead fails saying so, since the download may still be running.
Every frame carries the `model` it belongs to, because pulls for one engine are queued rather than rejected — a request for an engine that is already downloading emits `stage:"queued"` and starts when its predecessor finishes, and a second request for a download already in flight joins it instead of failing — unless that download is being cancelled, in which case the request waits for it to stop and clean up, then downloads anew.
Each frame also names, in `opIds`, the requests it speaks for, by the `opId` each was sent with and in the order they were claimed: the request that started the download, on every frame; any joined to it, or settling on it after a cancel stopped them along with it; and a request reporting the cancel that stopped it before it started, on that `cancelled`. A retry waiting for a cancelled download to stop runs as no download yet, so that download's frames leave it out, and a client that names its requests can tell the cancelled download's late `cancelled` from its retry's frames, which name the same engine and model. `engine:remote-pull-model` takes an `opId` under the same rules and, once its node resolves, refuses an invalid one with `-32602` before sending the pull to the peer; such a pull holds no place among its download's pulls, so no cancel waits for it. The initiator names the pull by its `opId`, or else by one it mints, on every `engine:remote-progress` frame of the pull, the outcome it builds included, in its reply, and in its request to the peer. The peer's claim, and with it the peer's own `engine:pull-progress` frames of the download, carry that `opId` too; a peer leaves off one it would refuse rather than failing the pull, so an initiator on another version still pulls.

The operator cancels a download: `engine:cancel-pull {engine:"ollama", model:"llama3.2"}` stops the transfer and answers only once its cleanup has settled, so a UI can hold "Canceling" until the backend is genuinely done. Cancellation never deletes a completed model, and it only deletes partial data when someone asked for it — a pull cut short by shutdown, a dropped remote connection, or a timeout leaves its partials for the next attempt to resume. Partials that predate the pull are never candidates, and cleanup gives the stopped transfer a short grace for its last writes, watching through it even when it has found nothing yet, then keeps any partial that still changes, or first appears, as another client's. Ollama's partial blobs are content-addressed and shared, so one another client on the same daemon is still writing is left alone, and a blob's data file and its `-partial-N` resume files are kept or removed together, resume files first: any one of them that predates the pull, whether or not it is still there, or that changes, first appears, or vanishes after the grace, keeps them all. They are looked for under the `OLLAMA_MODELS` the daemon was launched with, or else under Ollama's default in the home folder that launch environment names (`HOME`, or `USERPROFILE` on Windows), and for a daemon PAIR adopted, which was started in an environment it cannot see, under engine-manager's own instead, so a guess that lands on another daemon's cache can remove a partial that daemon created there after the snapshot and before the grace ended, and then left still. LM Studio's cleanup runs only when the CLI ran from the repository's Hugging Face URL, the one run that downloads into `models/<owner>/<repo>`: a model the LM Studio Hub resolved is stored under the owner and repository of the source its definition names, which the CLI never prints, so cancelling it removes nothing. It is scoped to the quantization the request pinned or, for a request that pins none, the one the CLI announced it was downloading (a pin that is not a quantization name, such as `@GGUF` or an MLX model's `@4bit`, counts as none, and an MLX download's plan announces none, so cancelling one removes nothing) — matched as a whole name token, so `Q4_K` never claims `Q4_K_M`'s files — removes nothing once the partials carrying that quantization have named more than one file, counting those that predate the pull and any seen during the cleanup, even after one of them has gone (the shards of one split file count as one, while an unsplit file of that name, or a split into a different number of shards, is another), since the CLI never names the file it chose, and is skipped entirely when a running CLI did not confirm the cancellation; a cancel that finds no CLI running — before the first starts, between candidate sources, or while a timed-out transfer waits to be resumed — has nothing left fetching, so it settles as cancelled and cleans up the same way, which removes nothing until a run from the Hugging Face URL has started. llama.cpp's router is asked to stop the download and keeps its files for llama.cpp to resume or replace; a stop the router does not confirm fails the cancel, since the download may still be running. vLLM's `hf` tool is stopped, and killed if it has not exited 3 seconds after being asked, and its partial files stay in the Hugging Face cache, shared with vLLM's own downloads and every other Hugging Face client, for the next download to resume; a tool still running 10 seconds after the kill is abandoned and fails the cancel, since the download may still be running, and a download the tool finished as it was being stopped stands. A cancel that arrives while the tool is still fetching the repository's weight index, before any weights, kills the tool's process group at once and settles as cancelled, waiting at most 5 seconds on a process that left the group and keeps the tool's output open. Whatever the index fetch leaves in the group is killed once the tool exits, and an index the tool fetched stands even if a process it started holds its output past those 5 seconds. An LM Studio, llama.cpp, or vLLM stop that could not be confirmed keeps failing: a later cancel of that model reports the same failure, rather than answering as a cancel for nothing, until the model is requested again. A cancel stops every request for the model that is outstanding when it arrives, including one accepted but not yet downloading, which then never starts; a request accepted after the cancel is a retry, which waits for the cancelled download to stop and clean up and then downloads normally, and a cancel that finds nothing outstanding stops nothing. The manager accepts pulls and takes cancels on its read loop, in the order the client sent them, so a retry sent right behind a cancel is never mistaken for a request it stops; only the cancel's wait for the download to stop runs off the read loop. A retry likewise waits while a request the cancel stopped before it started reports the model's `cancelled`, so that frame never lands after the retry's first. On the remote path the peer claims each pull before accepting it, and `engine:remote-cancel-pull` waits until every `engine:remote-pull-model` of that download sent before it has been accepted by the peer or has ended. One sent after it is a retry: the cancel does not wait for it, and it waits for the cancel to end instead, because the peer's cancel stops every request for the download it holds when it lands.

On `shutdown` (or stdin EOF) the service stops every running engine first, so none are orphaned.
`engine:prepare-shutdown` requests that same sweep while the service is still fully up, which is how the parent drains engines before it starts tearing the worker tree down.
The sweep runs **once per process** no matter how many of these paths ask for it, and a caller that arrives while it is already running waits for it to finish — responding earlier would report engines stopped while they were still running, and the parent would exit and orphan them.
A later caller does not repeat the sweep; it retries only an engine whose stop failed through a process handle or a stop command, not an adopted engine whose stop was declined.
The sweep stops every download too, a peer's included, so that a download's tool (`lms get`, `hf`) is stopped rather than left running when the service exits, and from then on the service starts none: a pull request a cancel has not already stopped fails, reporting that the engine manager is shutting down. Without an `engine:prepare-shutdown` first, `shutdown`, stdin EOF and a signal end the service's own context before the sweep begins, so a download still running stops on that, and its request fails with a plain context cancellation instead. Shutdown is no cancel anyone asked for, so a download only it stopped keeps its partial files for the next attempt to resume, while a cancel someone asked for counts as one even if shutdown stopped the download first. A cancelled download's cleanup stops at its next sample once shutdown begins, leaving what it has not removed. Each tool's stop waits at most 3 s from then: 1.25 s for the tool to exit once interrupted, 1.25 s after a second interrupt for `lms get`, which can miss its first, and 0.5 s after the kill. Only an `hf` killed while still fetching vLLM's weight index keeps the 5 seconds it allows a process holding its output. Other stops keep their own bounds, such as the request that asks llama.cpp's server to stop a download, but the sweep waits at most 4 s for all the downloads, while the engines stop, and logs any still stopping.

For the `llamacpp-models-sse` adapter, the monitored model must match
`params.model`. Subscribe before starting, and bound the `POST /models`
acknowledgement by a separate 30-second total timeout that survives caller
cancellation. Once accepted, any exit before a matching `download_finished` or
`download_failed` event performs cleanup before returning: caller cancellation,
remote disconnect, inactivity timeout, SSE read failure, and premature SSE EOF
all take this path. Using the same captured router URL and a fresh five-second
context, query `GET /models` and send `POST /models/unload` with the exact model
only if its status is still `downloading`. Missing or completed models need no
stop request, and persistent cache files are retained. Validate the unload
acknowledgement (`success:true`); join cleanup failures to the original error
without losing cancellation or inactivity causes. A lost or malformed start
acknowledgement means acceptance and cancellation cannot be confirmed: do not
unload a download without confirmed ownership. Neither terminal SSE event
triggers cleanup. These operations retain the existing JSON-RPC and progress
payloads and do not terminate the entire engine when cleanup fails.

## 15. Current integration / wiring

The engine manager builds standalone (`go build ./...`) and is tested end to
end over stdio. Current product wiring is:

1. `build.bat` and `build.sh` build the version from `versions.json` and stage
   the binary in the repository-root `build/bin/` bundle.
2. `installer/nvpair-setup.nsi` bundles the Windows binary and owns the local
   subnet firewall rules for its model-list and cluster-control listeners.
3. `nvpair-ui-broker` supervises the process, relays its `engine:*` JSON-RPC
   surface, forwards engine events and errors, and registers its applicable
   discovery services.
4. The bundled graphical UI, `nvpair-tui`, and other clients use the broker
   contract rather than owning engine-manager process wiring. Product packaging
   places the graphical UI alongside the broker and workers in the same
   installation directory.
5. `nvpair-engine-manager/README.md`, `nvpair-ui-broker/README.md`, and the
   cross-process tests are the current architecture, protocol, and
   integration references.

The retired desktop wiring is intentionally omitted; its implementation record
remains available in Git history and is not part of the current architecture.

Model switching preserves `EngineStatus.enabled` and reports `starting` until
the replacement is ready. The broker acknowledges local availability updates
before forwarding lifecycle events. `requestableByEngine` is retained loader
capability independent of ON/OFF state; only enabled inventories are advertised
for routing. It must not be interpreted as loaded models by desktop, TUI or
discovery clients.
