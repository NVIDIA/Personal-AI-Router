<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Personal AI Router Architecture

Personal AI Router is an Electron desktop application backed by the modular Go
services in the sibling `services/` directory of this repository. The renderer
never connects directly to backend processes. Electron main owns process
lifecycle and exposes a typed preload bridge to the UI.

## Process model

```mermaid
flowchart LR
    subgraph Electron
        UI["React renderer"]
        Preload["Preload bridge"]
        Main["Electron main"]
        Supervisor["ModularSupervisor"]
    end

    Broker["nvpair-ui-broker"]
    Workers["Broker-owned workers"]

    UI -->|"window.pairApi"| Preload
    Preload <-->|"service-bridge IPC"| Main
    Main --> Supervisor
    Supervisor <-->|"stdio JSON-RPC"| Broker
    Broker --> Workers
```

`nvpair-ui-broker` is the only backend binary Electron spawns directly. The
broker supervises every runtime worker and relays their JSON-RPC methods and
notifications. In development binaries live in `cli-bin/`; packaged builds load
them from `process.resourcesPath/cli-bin`.

The canonical runtime inventory is
`src/shared/constants/modular-binaries.ts`:

| Binary                    | Owner            | Purpose                                     |
| ------------------------- | ---------------- | ------------------------------------------- |
| `nvpair-ui-broker`        | Electron         | Worker supervision and control-plane relay  |
| `nvpair-proxy`            | Broker           | Engine proxy and cluster routing; one process hosting a facade per enabled engine |
| `nvpair-node-scanner`     | Broker           | LAN discovery and announcement              |
| `nvpair-node-info`        | Broker           | Node metadata and telemetry endpoint        |
| `nvpair-workload-manager` | Broker, optional | Workload replication                        |
| `nvpair-cluster-manager`  | Broker, optional | Cluster identity, pairing, and membership   |
| `nvpair-node-settings`    | Broker           | Persisted node identity and settings        |
| `nvpair-manual-nodes`     | Broker, optional | User-managed discovery entries              |
| `nvpair-engine-manager`   | Broker, optional | Engine lifecycle and model operations       |
| `nvpair-errors`           | Broker, optional | Error registry and peer synchronization     |
| `nvpair-job-scheduler`    | Broker, optional | Node-wide routing priority                  |

`nvpair-tui` is bundled as a standalone terminal client; it is not supervised by
Electron or the broker. It spawns and owns its own `nvpair-ui-broker`, so it runs
over SSH with no display. It is what the `nvpair` command on PATH resolves to on
every platform — see [Terminal use](#terminal-use).

## Communication boundaries

### Renderer to service

The renderer uses `window.pairApi`. Its logical invoke and push contracts are
declared in `src/shared/types/ws-channels.ts`. Preload forwards them through the
`service-bridge:invoke` and `service-bridge:push` IPC envelope.

Electron main handles logical requests in
`src/electron/service-bridge/empty-handlers.ts`. Backend notifications update
`ModularBridgeState`, which emits typed push events to preload.

See [Frontend API Reference](frontend-api.md) for the channel surface.

### Renderer to Electron

`window.windowApi` is reserved for Electron-native operations:

- window and tray management;
- clipboard access;
- service lifecycle and log access;
- updater commands and status;
- first-run settings.

These channels are declared in `src/shared/types/ipc-channels.ts` and handled
with `safeHandle()`.

### Terminal use

Personal AI Router has no Electron-backed console client. The terminal interface
is the bundled Go `nvpair-tui`, which owns its own broker and worker tree and is
independent of the desktop app.

On packaged builds the app generates an `nvpair` launcher on PATH that execs
`resources/cli-bin/nvpair-tui` (`src/electron/nvpair-command.ts`): a `.cmd`
under `<userData>\bin` on Windows, with that directory appended to the per-user
PATH, and a shell script in `~/.local/bin` or `/usr/local/bin` otherwise. The
Debian package installs the same wrapper at `/usr/bin/nvpair`. The desktop entry
launches the GUI directly from `/opt` and does not go through the wrapper.

Because the TUI starts its own broker, do not run it alongside the desktop app —
the two process trees compete for the same engines and proxy ports.

### Electron to backend

`JsonRpcSubprocess` provides newline-delimited JSON-RPC over stdio. The
supervisor passes worker paths and the configured log level to the broker,
subscribes to broker relays after `app:ready`, and converts backend responses
into stable UI contracts.

Electron reports the service connected after broker `app:ready`. The
broker-owned engine proxies remain asynchronous capabilities; a
late or failed proxy does not misreport the broker startup as failed. If
`app:ready` does not arrive within the startup deadline, Overview opens Settings

> Service, surfaces the failure, and leaves restart and log actions available
> instead of loading indefinitely. A late `app:ready` notification restores
> connected state.

A service that is not running at all — stopped from Settings, or exited on its
own — is reported only by the Electron connector, since a dead broker sends
nothing over the bridge. Overview and the tray therefore treat
`connectorStatus === 'disconnected'` as its own state and render a stopped
notice with a Start control, rather than the spinner that would otherwise wait
on a service nobody is starting. When the connector reaches `connected` again,
the renderer re-reads every domain snapshot, because the restarted broker builds
a fresh state projection.

Electron and TUI receive hardware inventory and utilization through broker
snapshots (`AvailableNode.info`) and live `discovery:node-info` updates.

Service workers collect local measurements over private IPC, paired peer
measurements over pinned mTLS, and public HTTP previews for eligible unverified
discoveries and manual entries. Workers handle retries and address failover.

Public previews update display fields only. They cannot establish identity or
affect routing, node reachability, or scheduling. The broker preserves each
sample's age and clears cached hardware when its source record or authentication
changes.

## State flow

Personal AI Router uses commands down and events up:

1. A renderer action invokes a typed service command.
2. Electron dispatches it through the broker.
3. Backend notifications update `ModularBridgeState`.
4. Push events update renderer stores.

Renderer stores fetch domain snapshots at startup and then subscribe to push
events. Engine lifecycle and model commands do not return replacement state.
The centralized pending-actions store is the only optimistic renderer state for
engine operations, and it covers applying engine settings as well: that call
waits for the owning node's stop, rebind, restart, and readiness checks before
returning an operation receipt. Settings snapshots supply the authoritative state
and progress while the call is in flight.

Important push domains include:

- `nodes:upsert` / `nodes:remove`;
- `engines:state-changed`;
- `engines:settings-changed` / `engines:settings-disconnected`;
- `engines:progress-changed` / `engines:progress-cleared`;
- `metrics:update`;
- `workloads:upsert` / `workloads:remove`;
- `errors:update`;
- `discovery:nodes-changed`;
- `connection:cluster-identity`;
- `cluster:invite-received`;
- `cluster:pending-invites-changed`;
- `state:request-refresh`.

## Discovery, pairing, and trust

`nvpair-node-scanner` owns LAN discovery. Personal AI Router consumes the broker's
`AvailableNode` snapshots and does not construct or interpret the backend's
discovery service names.

Personal AI Router keys local and verified nodes by the backend's stable per-host
UUID (`hostUuid`), and unverified records by their independent `discoveryRecordId`.
The verified UUID keys workload attribution (`originatedFrom`/`scheduledOn`),
errors (`nodeId`), proxy routing (`Node.ID`), hardware observations, and cluster
membership (`ClusterNode.nodeUuid`). It is also the value of `selfId` (the
cluster-manager `nodeUuid`, resolved as soon as the broker is ready).
The hostname is retained only as the display `name`. This lets one
merge collapse the broker- and proxy-reported views of a node into a single
entry and makes cross-domain correlation exact. Unverified UUID claims and public
hardware previews cannot merge into a verified node. `AvailableNode` also carries the
`trusted` and `clustered` flags; Personal AI Router renders an already-`clustered` node as
non-invitable.

Cluster admission, identity, trusted certificates, membership, and every
node-to-node channel are owned by `nvpair-cluster-manager` and the other
backend workers. Personal AI Router implements no cluster cryptography, no certificate or key
handling, and no transport security. It only relays `cluster:*` / `nodes:*`
requests to the broker and renders the resulting notifications (invite status,
membership). An outbound invite can be canceled through `cluster:cancel-invite`,
which invalidates the PIN backend-side and notifies the joiner; a `rejected`
invite surfaces its reason (e.g. `already-clustered`). Pairing uses a low-entropy
convenience PIN; UI copy must not present it as a strong authenticator. See the
repository [`SECURITY.md`](../../SECURITY.md).

## Engines and routing

Engine lifecycle and model operations flow through the broker's `engine:*`
relay to `nvpair-engine-manager`. The renderer identifies engines with the
closed `EngineType` union and narrows external strings with `isEngineType()`.
`engineManagerName()` / `engineTypeFromManagerName()` are the one place that
translation to and from the engine manager's own spelling lives.

Each node's engine manager compares versions, determines installation
ownership, and applies managed updates. For a paired node the desktop requests
the check or update through the peer control surface. The bridge publishes
availability by node and engine through the engine snapshot and
`engines:state-changed` updates.
The source engine manager also owns the persisted dismissal for an engine
update notice. It signals connected peers over the authenticated engine-settings
stream so their desktops refresh its engine status as soon as the dismissal is saved.

### Model downloads

A download is started with `engine:action{pull_model}`, or
`engine:remote-pull-model` for a pinned peer, and stopped with
`engine:cancel-pull` or `engine:remote-cancel-pull`. Every one of them names the
model, because a node can have several downloads outstanding: each engine
fetches one model at a time and queues the rest, and different engines download
side by side. A request for a model that is already downloading joins that
download rather than starting a second one, unless that download is being
cancelled: then the request waits for it to stop and clean up, and downloads
anew.

The cancels, the remote pull, and `engine:pull-progress` carry the model in a
top-level `model` field, so every frame lands on the row it belongs to.
`engine:action{pull_model}` carries it in the engine's own `params` instead:
`name` for Ollama, since those params become its `/api/pull` request body, and
`model` for LM Studio, llama.cpp, vLLM, and Colibri. The engine manager reads
either spelling.

Cancellation is a request, not a result. The engine manager stops the transfer
and lets its cleanup settle before answering, and the row clears when the
pull itself settles. A peer is given a much longer budget to answer than the
desktop waits, on purpose — cutting a peer off part-way through a cancel is
worse than waiting for it — so the desktop giving up first means the cancel is
still running, not that it failed. The row stays in Canceling and the cancel
can be issued again. A download that ends while its cancel is under way shows
how it ended instead, because its last frame says so.

### Engine settings

Server port, proxy port, and the engine arguments are one authoritative
record owned by the node running the engine. The broker exposes it as
`engines:get-settings`, `engines:preview-settings`, and
`engines:apply-settings`; a request naming another node is relayed to that
peer's engine manager, so a clustered device is edited exactly like the local
one.

Preview validates without persisting or touching a process. Apply journals the
accepted revision, then stops, rebinds the proxy, and restarts as needed; its
response is only an acknowledgement, and the outcome arrives as an
`engines:settings-changed` snapshot. A revision mismatch is rejected rather than
merged, and an operation interrupted by a crash is recovered from the journal at
startup. The deadline ladder for all of this is declared once in
`nvpair-ui-broker/enginesettings.go`, each rung with headroom over the layer it
waits on.

Launch arguments and environment values pass through literally, without a
per-engine option catalog. Semantic validation is limited to managed networking
and CORS. The owning node rejects managed CORS origin changes relayed from a peer;
ordinary environment assignments can be edited locally or by a pinned peer.

`engine:set-port` remains a separate port-only RPC for the TUI. It runs the same
authoritative settings operation rather than forwarding to the engine manager,
so both entry points validate, restart, and persist identically.

All engine proxies are cluster-aware. For model-bearing inference,
each proxy first keeps only nodes whose per-engine discovery inventory advertises
the requested model. Empty and non-matching inventories are excluded; an empty
owner set returns a local `502`. Routing precedence within the eligible set is:

1. a user-selected manual node;
2. the priority list emitted by `nvpair-job-scheduler`;
3. the proxy's deterministic default ordering.

The scheduler combines total pending (queued and running) workload across all
engines with a smoothed 0–3 pressure derived from the busiest GPU. Missing,
invalid, or older-than-10-second telemetry has neutral pressure. It emits the
order, pending count, and pressure, reranking on meaningful workload, discovery,
or pressure changes with a periodic reconciliation fallback. Each proxy chooses
with `pending + gpuPressure + localReservations`, so concurrent bursts spread
across eligible owners before workload feedback arrives. An upstream `404`
remains retryable among advertised owners because an inventory snapshot can
become stale. Electron's richer renderer metrics are display-only; Electron does
not select or pin proxy routes.

An NVPAIR-launched engine binds to loopback and is never directly LAN-reachable.
Peers reach it only through the node's proxy over a cluster-mTLS ingress, so
discovery advertises the promoted proxy port for `ol`/`lm` rather than the
engine's private port; llama.cpp uses the additional `lc` key, vLLM the `vl`
key, and Colibri the `co` key. Transport
security is backend-owned; Electron only
reflects the advertised proxy port and reads a remote engine's real port from
`engine:remote-get-installed` facts.

The model catalogue is owned by `nvpair-engine-manager` and served over
`engine:catalog`. Electron relays it through
`src/electron/service-bridge/model-catalog.ts`; the terminal interface calls the
same method, so both front ends browse one implementation.

- Ollama models come from a locked, committed list
  (`services/nvpair-engine-manager/catalog/ollama-models.json`) compiled in with
  `go:embed` — there is no runtime Ollama scraping. Devs regenerate the list with
  `npm run scrape:ollama-models` (`scripts/scrape-ollama-models.ts`) and commit
  it when Ollama's catalog changes;
- LM Studio models come from the curated `lmstudio-community` catalog, still
  fetched live from Hugging Face and cached for six hours, with concurrent
  callers coalesced onto one request and a failure backoff. The cache is warmed
  when the Overview renderer reports ready, not when the service connects, so a
  slow or hanging catalog fetch cannot compete with the window's first paint;
- llama.cpp models come from the node's selected model download source. From
  Hugging Face, the browse list is the 50 most-downloaded GGUF repositories of
  each approved publisher (`ggml-org`, `bartowski`, and `unsloth`), fetched and
  cached the same way, and a `query` searches up to 50 public matches across
  publishers, each query cached on its own. From ModelScope, it lists and
  searches popular public GGUF repositories. Both keep only public, generative
  repositories with a primary `Q4_K_M` file and emit exact
  `owner/repository:Q4_K_M` pull IDs;
- the request takes an optional `modelSource`; omitting it uses the answering
  machine's own selection. The model hub is opened for a node, and for a peer's
  llama.cpp the desktop reads that peer's saved source with
  `engine:get-settings` before each browse or search and passes it, as the
  terminal interface does, so the list matches what the peer will download;
- vLLM models come from the most-downloaded safetensors repositories of each
  approved publisher (`Qwen`, `nvidia`, `mistralai`, `microsoft`, and
  `ibm-granite`) in the text-generation and image-text-to-text pipelines,
  fetched, cached, and searched the same way. Each pull ID is the plain
  `owner/repository` id, which the engine manager's `hf_pull` action brings into
  the Hugging Face hub cache under `~/.cache/huggingface`;
- Colibri models come from the list in Colibri's engine manifest (Colibri's
  own setup list, vendors' original checkpoints such as DeepSeek V4 Flash and
  Kimi K3 among them), then every public Hugging Face repository tagged
  `colibri` that has a root `config.json`, fetched and cached the same way and
  searchable within the tag. Each pull ID is the `owner/repository` id, which
  the engine manager's `hf_snapshot` action downloads whole into
  `~/colibri-models`;
- the request takes an optional `platform` and `arch`, marks Apple-only (MLX)
  rows, keeps them only for Apple Silicon, and echoes the target it filtered
  for, so a client driving a peer is not offered models that peer cannot
  install. The desktop does not yet pass them, so a peer's list is still
  filtered for this machine;
- the Ollama reply is a single multi-megabyte frame, so every hop on its path
  shares `jsonrpc.WorkerFrameBytes`. See `docs/services-backend.md`;
- model pulls still run through `nvpair-engine-manager`.

## Inference Demo

The Inference Demo sends a fixed sixty-second burst of synthetic inference
traffic through the local proxies so job activity is visible on Overview. It is
the one place Electron launches a non-broker executable.

Both front ends offer it. The terminal interface runs the same schedule from its
Jobs tab (`services/nvpair-tui/ui/demoschedule.go`), against the same
dispatcher, so a headless machine can demonstrate routing too. The two schedules
are deliberately identical; neither drives the other, because demo state is
node-local.

- The schedule is built and owned by Electron main
  (`src/electron/inference-demo.ts` and
  `src/electron/inference-demo-schedule.ts`).
- Each scheduled request spawns the bundled `inference-dispatcher` client, a
  standalone Go HTTP client that knows nothing about the broker, JSON-RPC, or
  discovery. Its source is `scripts/inference-dispatcher` at the monorepo root.
  It ships inside `cli-bin` — it is still not a services component and has no
  entry in `versions.json`, but sharing the directory is what lets `nvpair-tui`
  find it beside its own executable in a packaged app as well as in a services
  install. See [Inference dispatcher](../../docs/inference-dispatcher.mdx).
- Requests are addressed to a proxy port reported by the broker, never to an
  engine's own port, so the backend places them exactly as it would place any
  third-party client's traffic. PAIR makes no routing decision.
- Progress is broadcast on the `demo:state` Electron push channel
  (`IpcPushChannelMap`), not the service push bus. State is node-local and is
  never synchronized across the cluster.
- Prompts and responses are never surfaced or logged; child processes run with
  `stdio: 'ignore'` and with the `INFERENCE_DISPATCHER_*` environment namespace
  stripped so an inherited variable cannot redirect output to disk.

## Local communication

Backend-owned ports are reported at runtime where available. Constants that
cannot yet be reported are centralized in
`src/shared/constants/modular-runtime.ts`.

- Ollama-compatible clients use the proxy port reported by the broker.
- Cluster pairing currently uses port `14321`.
- Desktop and TUI receive hardware snapshots and updates through broker IPC.
- `nvpair-node-info` collects hardware measurements. Workers use owned IPC for
  local measurements, pinned mTLS for approved peers, and public HTTP for
  unverified previews.

Browser access is decided by the engines, not by the proxies. A proxy passes
through the upstream engine's CORS headers and its refusals, and adds no
permissive default, so a web page reaches a model through PAIR only where the
engine would have allowed it directly. A request that fans out across the
cluster needs every engine that responded to allow the origin; an engine that
denied it fails the request rather than returning a partial model list, while an
engine that was unreachable is excluded instead of failing it. Preflights carry
a short non-zero `Access-Control-Max-Age` so a browser is not re-fanning out on
every request.

Inference prompts, messages, chunks, and response bodies must not be logged.

## Build

`npm run build:modular-binaries` compiles the sibling `services/` tree for the
selected platform and architecture. The `cli-bin/manifest.json` it writes records
the source path and fingerprint, the product and component versions, the release
version stamped into `nvpair-tui`, the target, and per-file hashes. A change to
any of them makes `cli-bin/` stale. The build rejects unexpected files in
`cli-bin/`.

Electron Builder produces:

- Windows NSIS installers;
- Linux `.deb` packages;
- macOS `.dmg` installers and `.zip` update payloads.

The same build compiles the Inference Demo's `inference-dispatcher` client from
`scripts/inference-dispatcher` at the monorepo root into `cli-bin/`, beside the
binaries it is not one of, so the desktop app and `nvpair-tui` resolve it the
same way. It is not a worker: it has no entry in `services/versions.json` or
`modular-binaries.ts`, and carries the services version.

The macOS build also compiles the `SMAppService` privileged helper used to
configure Application Firewall rules. Firewall membership comes from
`needsFirewallAccess` in `MODULAR_RUNTIME_BINARIES`, and
`npm run service-contracts:check` verifies the Swift helper matches it. See
[macOS Privileged Helper](macos-privileged-helper.md).

## Data locations

Personal AI Router and the Go services share one current per-user root:

- `Nvidia Corporation/Personal AI Router`.

Managed engine payloads normally live under that root. vLLM is the deliberate
exception: its load-time GPU build tools cannot parse spaces in source/include
paths, so PAIR installs its private environment at
`~/.nvpair/engine-bin/vllm`. The append-only wipe inventory and every platform
uninstaller include that exact PAIR-owned path; model weights remain in the
separate Hugging Face cache.

On first launch after the rename, Electron data under
`NVIDIA Corporation/PAIR` is merged into the shared directory without
overwriting backend files already present there.

Uninstalling keeps user data by default or requires an explicit removal action.
The Electron updater cache is separate from the shared root.

### Resetting app data without uninstalling

PAIR exposes a canonical, **append-only** wipe inventory in the repo-root scripts
`scripts/wipe-app-data.sh` (Linux and macOS) and `scripts/wipe-app-data.ps1`
(Windows).
They list every PAIR-owned path (current and historical layouts) and are never
shrunk — when storage moves, both old and new locations stay listed so upgrades
from any prior version remain recoverable. No Node runtime is required.

| Path                                                     | Behavior                                                                                               |
| -------------------------------------------------------- | ------------------------------------------------------------------------------------------------------ |
| Settings → Service → **Reset app data**                  | Confirms → removes PAIR-installed engines → stop → wipe; stops before the wipe if an engine cannot be removed or the service is down; packaged also relaunches into first-run; unpackaged quits and prompts to restart |
| `scripts/wipe-app-data.sh` / `scripts/wipe-app-data.cmd` | Clean-only manual entrypoints; require confirmation; do not relaunch                                   |

Packaged builds ship the same scripts under `resources/scripts/` so the app invokes
the identical inventory. Platform uninstall scripts should stay aligned with these
files (see comments in `scripts/wipe-app-data.*` and
`desktop/scripts/build/installer.nsh`).

The in-app path never deletes while Electron is alive, otherwise Chromium flushes
session and cache files back into the directories just removed. Instead Electron
stops the service tree, spawns the script detached with `--wait-pid=<electron pid>`,
and exits. The script waits for the process to disappear, then wipes. Packaged
builds also pass `--relaunch=<app executable>` so the script starts the app after
deletes finish. Unpackaged (`electron-vite dev`) builds omit relaunch and the UI
tells the developer to run `npm start` again — quitting Electron tears down the Vite
renderer server, so auto-relaunch would come up with nothing to load.

The engines' model stores (`~/.ollama`, `~/.llamacpp`, `~/.lmstudio/models`,
`~/.cache/huggingface`, `~/colibri-models`) and
the application install tree are never removed. The reset does uninstall the
engines PAIR installed, through `engine:uninstall-managed` while the broker is
still running, so an engine a vendor installer placed in the user's home is
removed too rather than only those inside the app data folder.

## Sources of truth

- UI invoke/push contract: `src/shared/types/ws-channels.ts`
- Electron IPC contract: `src/shared/types/ipc-channels.ts`
- Runtime binary inventory: `src/shared/constants/modular-binaries.ts`
- Runtime defaults: `src/shared/constants/modular-runtime.ts`
- Backend API extraction: `docs/services-api.md`
- Services backend integration: `docs/services-backend.md`
- Current capability status: `docs/services-parity.md`
