<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Changelog

Release history for Personal AI Router, newest first. Entries match the
published releases on GitHub.

Builds from this repository are unsigned and configure no update feed, so
automatic updates are unavailable in them.

## 1.2.2 — Improve automatic discovery on Macs with multiple network interfaces (#310)

- PAIR can find nearby computers even when a slow network interface delays a discovery query.

## 1.2.1 — Clear stale discovery records when PAIR quits on macOS (#294)

- When PAIR quits normally on macOS, it can now tell nearby computers to expire its cached discovery records promptly.

## 1.1.26 — Engine update checks can recover after a slow GitHub quota response (#282)

- When GitHub reports that its hourly API quota is exhausted, PAIR gives the public release page up to 10 seconds to return update information.

## 1.1.25 — Keep in-app engine updates available after reinstalling PAIR on Windows (#280)

- Windows users who keep their engine data when uninstalling PAIR can update their PAIR-installed Ollama and llama.cpp engines in the app after reinstalling.

## 1.1.24 — Dismiss an engine update notice across the cluster (#274)

- Dismiss an engine update notice once on all connected desktops, or use × to close it on this device. The update stays available in engine settings. A newer release gets its own notice.

## 1.1.23 — Debian purge removes the LM Studio daemon installed by PAIR (#273)

- Running `apt purge nvpair` cleans up the LM Studio daemon installed by PAIR and preserves downloaded models. A plain `apt remove nvpair` keeps the daemon and its ownership record for reinstall.

## 1.1.22 — Reject malformed peer identifiers when pairing or joining a cluster (#260)

- Cluster peers are now identified only by canonical lowercase UUIDs. A peer whose certificate or pairing details carry any other identifier, including a path-like one, is refused instead of being trusted.
- Every service that reads the trusted-peer store now applies the same rule, so a pin the cluster manager rejects is no longer trusted by any other service.
- Existing trusted peers whose identifier is not a canonical UUID will no longer load and must be paired again.

## 1.1.21 — Keep engine updates discoverable during GitHub quota limits (#272)

- PAIR can discover verified engine updates when a shared network exhausts
- its GitHub API quota. If an update check still fails, the engine row
- shows its status and retry information. If GitHub rate-limits an update
- already offered, PAIR shows the retry time in your local time zone and
- enables Retry when the cooldown ends.

## 1.1.20 — Allow more time for llama.cpp updates on macOS (#266)

- PAIR gives llama.cpp up to 30 seconds to report its build on macOS. If the downloaded build takes too long, the update dialog explains the timeout and the current installation stays available.

## 1.1.19 — Corrected 1.1.8 note on how node lists show a node that shuts down (#253)

- Correction to the 1.1.8 notes: a node that shuts down tells other mDNS caches on the network, such as Bonjour on macOS and Avahi on Linux, to forget it about a second later instead of up to two minutes later. PAIR's own node lists do not use that message, so they do not update immediately. An unpaired node that shuts down usually leaves them about a minute later. A paired node stays in the Overview and the terminal interface's Nodes tab and changes to Offline there, usually one to two minutes after it shuts down. The tray or menu bar window lists only online nodes, so the node leaves it at the same time.
- Cluster Manager, Node Info and Workload Manager report new component versions. Since 1.1.8 their builds have included a warning for when the node identity cannot be saved, which their reported versions did not reflect until now.

## 1.1.18 — Keep LM Studio updates available after reinstalling PAIR (#265)

- PAIR recognizes a retained LM Studio installation when its daemon is still running. The Update button also reflects changes when the engine stops or starts.

## 1.1.17 — Discover compatible upstream vLLM updates (#262)

- PAIR can offer newer vLLM releases on Linux and Apple Silicon and explain when a platform or package constraint blocks a release.

## 1.1.16 — Pairing invitations close after three incorrect PIN attempts (#258)

- The desktop and terminal show how many PIN attempts remain. After three incorrect attempts, send a new invitation from the inviting device to try again.

## 1.1.15 — llama.cpp updates on arm64 CUDA nodes (#254)

- Windows on Arm and Linux arm64 nodes, such as DGX Spark, are offered managed llama.cpp updates again after llama.cpp moved its arm64 builds to a newer CUDA 13 release.
- PAIR updates the llama.cpp server and its CUDA runtime together, using a newer CUDA release only within the same major version.

## 1.1.14 — Engine update checks run on each machine's engine manager (#251)

- Each machine now checks its own engines for updates shortly after startup and about every six hours, and the desktop app and terminal show what it finds, instead of each polling on its own.

## 1.1.13 — Hide the macOS Dock icon while PAIR runs in the background (#193)

- Add an opt-in setting to hide the Dock icon while the main window is hidden or closed and restore it when reopened.

## 1.1.12 — Manage engine updates from the terminal (#239)

- The terminal shows installed and available engine versions for the selected node.
- Press Shift+U to apply a managed engine update, or view the vendor’s update instructions for an external installation.

## 1.1.11 — Update an inference engine on a paired node (#238)

- Engine settings now shows updates available on a selected paired node.
- Apply a managed update on that node and follow its progress, or view the vendor’s instructions for an external installation.

## 1.1.10 — Show and apply updates for llama.cpp, LM Studio, and vLLM (#237)

- Engine settings shows applicable updates for llama.cpp, LM Studio, and vLLM.
- Apply eligible managed updates in PAIR or open the vendor’s instructions for an external installation.

## 1.1.9 — Check for Ollama updates on the local node (#236)

- The desktop shows installed and available Ollama versions and notifies you once per release in each app session.
- Update a PAIR-managed Ollama installation from Engine settings or open the vendor’s update instructions for an external installation.

## 1.1.8 — PAIR no longer claims the computer's hostname on the local network (#235)

- The node scanner advertises a synthetic host record name derived from the node's identity instead of the computer's hostname, so running PAIR no longer makes macOS rename the computer's Local hostname (the `<name>-2` suffix).
- Node records are now fully retracted on shutdown, so peer lists update immediately instead of after cached entries expire.
- Node names shown in the application are unchanged.

## 1.1.7 — Ollama decision-model requests are routed by model (#241)

- Requests to Ollama's decision-model endpoint (`/v1/systemone`) now go only to nodes that have the model, fail over when a node no longer has it, and show in the Jobs list.

## 1.1.6 — Engine settings now refuse proxy ports a running engine is holding, and a failed
apply no longer leaves the engine's proxy unbound after a restart. (#232)

- Choosing a proxy port that the running engine listens on is rejected in the
-   settings preview instead of failing the apply.
- After a failed settings apply, the proxy facade spawns on the last applied
-   port again instead of the port that just failed to bind.

## 1.1.5 — Cross-process tests run beside a running installation (#230)

- The Go cross-process test suite no longer requires quitting the running service stack first: each run allocates its own worker port block, so it can run alongside a live installation.
- The broker accepts an optional `--port-base` to place its six-port worker block elsewhere. The shipped application keeps using the standard block, 14318-14323.
- Manually added nodes follow the broker's resolved node-info port when the block is moved.

## 1.1.4 — Simplify pairing code and reject out-of-order messages (#184)

- Pairing rejects premature completion and key-exchange messages, preventing authentication bypasses, crashes, and stuck pairing sessions.

## 1.1.3 — Recover model catalogs without reopening Add model (#219)

- Add model distinguishes unavailable catalogs from empty results and provides Retry with a countdown to automatic recovery attempts.
- Temporary request and server failures can recover sooner while preserving cached results and upstream rate limits.

## 1.1.2 — Local engine starts reject non-loopback bind addresses (#81)

- `engine:start` and `engine:install` now reject non-loopback `bind` overrides with `-32602`, closing an accidental LAN exposure of the unauthenticated engine API. Remote starts already hard-bind loopback; local starts now match. A deliberate opt-in exists: the `engine_allow_lan_bind` node setting (default false, readable via `settings/get-engine-allow-lan-bind`) lets operators permit non-loopback binds. It is read live on every start, so no restart is needed.

## 1.1.1 — Keep cluster inference available while vLLM starts (#218)

- Re-enabling vLLM now lets requests fail over to another eligible model owner while the local engine loads.
- Stale routing to a disabled engine also permits failover without starting that engine.

## 1.0.38 — Cancel model downloads and see their progress (#111)

- Model downloads show live progress and a Cancel button for Ollama, LM Studio, llama.cpp, and vLLM, including downloads running on remote nodes.
- Canceling an Ollama or LM Studio download removes the partial files PAIR can attribute to it, while preserving completed models, other quantizations, and downloads belonging to other clients on the same machine. llama.cpp and vLLM keep a canceled download's files so the next download can resume them.
- Downloads for one engine queue behind each other instead of failing, a second request for a model that is already downloading joins that download, and a queued download can be canceled or retried before it starts.
- The terminal interface can cancel a download from a node's detail screen, on this machine or a peer.

## 1.0.37 — vLLM starts on DGX Spark, and a timed-out start explains itself (#215)

- Enabling vLLM on Linux now installs vLLM 0.34.0 and loads model weights into memory first, which fixes starts that took over eight minutes on DGX Spark and failed with "not ready after 8m0s".
- vLLM now has 30 minutes to become ready before PAIR reports a failure, and the app, terminal interface and cluster peers wait that long too.
- A start that times out now shows the last lines of the engine's output instead of a long, cut-off log tail.

## 1.0.36 — Choose vLLM models and load downloaded models on request (#203)

- New vLLM setups wait for model selection without downloading a default model. Requests can load models that are already fully downloaded.
- Eject frees model memory while keeping vLLM enabled. Model changes wait for active responses to finish, and cancelling one request does not interrupt a shared model load.
- Model lists reflect what each computer can serve and refresh after remote downloads or deletions.

## 1.0.35 — Add model shows more ModelScope models and says the list is partial (#212)

- With ModelScope as the llama.cpp download source, Add model now lists more models when the search box is empty, including popular chat models it used to leave out. Before, it could show as few as three.
- Add model now says it is showing popular models and that a search finds more, for llama.cpp and vLLM.
- Add model no longer offers ModelScope embedding, speech and image models that ModelScope labels as text generation.
- During a ModelScope outage, Add model keeps the last list it loaded, even after many searches. A few models whose details ModelScope fails to return can be missing until the list refreshes.
- On a slow connection, Add model shows the ModelScope models it loaded in time instead of none, and tries again for the rest two minutes later.

## 1.0.34 — Add model for a peer's llama.cpp lists that peer's download source (#214)

- Opening Add model for llama.cpp on another device now lists models from that device's Model download source, Hugging Face or ModelScope. Before, it listed this device's source, so a device set to ModelScope showed Hugging Face models when opened from a peer.
- If that device runs a PAIR version older than 1.0.18, Add model for its llama.cpp asks you to update PAIR on that device instead of listing models.

## 1.0.33 — Explain Metal startup memory failures (#208)

- When an engine reports a recognized Metal memory shortage during captured startup, PAIR includes advice to unload models from other engines or free memory before retrying. Existing engine or command context remains before the advice, followed by bounded, redacted diagnostics.
- Cancelled or timed-out startup operations retain their interruption cause instead of being relabelled as memory failures because of earlier Metal output.

## 1.0.32 — No console windows when LM Studio starts on Windows (#211)

- Starting the LM Studio engine on Windows no longer opens empty console windows.

## 1.0.31 — Long requests are no longer cut off while an engine is still working (#209)

- The router no longer gives up on an engine after two minutes without a response. Queued Ollama requests and long non-streaming generations now run to completion instead of being restarted on another machine.
- An engine that starts responding but then stalls is still failed over, now after three minutes instead of two.

## 1.0.30 — fix(node-info): report Apple Silicon GPU memory in use (#213)

- Apple Silicon Macs now report GPU memory in use instead of allocated GPU memory. GPU memory usage is unavailable when the driver does not provide an in-use reading.

## 1.0.29 — vLLM launches that use -tp or -pp are left as written (#204)

- A vLLM launch that sets tensor or pipeline parallelism with the short `-tp` or `-pp` flags is no longer given a 64K `--max-model-len`, YaRN rope scaling or a GPU memory share. The long `--tensor-parallel-size` and `--pipeline-parallel-size` flags already behaved this way.

## 1.0.28 — Release LM Studio daemon memory when stopping the engine (#198)

- Turning off LM Studio shuts down headless llmster and releases its models. GUI-hosted engines stop their HTTP server while leaving the GUI open. Restart and application shutdown use the same policy.

## 1.0.27 — Launch at login stays on after enabling it on Windows (#210)

- On Windows, turning on Launch at login in Settings > Service now keeps the switch on. Before, the switch went back to off even though PAIR was set to start at sign-in, and it could not be turned off from Settings.
- Turning Start minimized to tray on or off on Windows now updates the startup entry straight away.
- A startup entry disabled in Windows Task Manager or the startup apps settings now reads off in Settings, and PAIR leaves it off.

## 1.0.26 — Proxy "no node" errors are labelled as JSON (#199)

- When no node can serve a request, the proxy's error response now carries `Content-Type: application/json`, like its other errors. Clients that read the error message only from JSON responses, such as the Ollama JavaScript library, now show the message instead of the raw `{"error": ...}` text.

## 1.0.25 — Proxy request hardening: 32 MiB body cap, loopback-only engine addresses, fail-closed peer TLS (#79)

- The proxy now rejects inference request bodies over 32 MiB with 413 before routing, closing an unauthenticated OOM vector on the loopback ingress.
- Engine addresses supplied via set-local-backend must be loopback; anything else is refused at store time.
- A missing peer certificate pin now fails closed (every dial errors) instead of falling back to an unpinned transport.

## 1.0.24 — More reliable vLLM setup and model loading across supported devices (#188)

- Install PAIR-managed vLLM outside the space-containing app-data directory to avoid GPU-kernel compilation failures.
- Size vLLM memory allocations using reliable device readings, including verified shared-memory systems.

## 1.0.23 — Authenticate peer inventory before using it for service decisions (#179)

- Verify discovered peers before using their identities, service endpoints, models, or hardware measurements.
- Preserve public hardware previews and explicitly configured manual engine routes.
- Withdraw obsolete peer state after trust changes and recover worker state without making cached measurements appear fresh.
- Remove custom certificate/CA flags from standalone scanner and manual-node commands; authenticated hardware reads use paired cluster identities.
- Broker node removal now distinguishes exact manual entry IDs from broker node keys; callers using a node key must send nodeId.
- Deliver GUI and TUI hardware displays through broker snapshots and live updates instead of plaintext HTTP.

## 1.0.22 — Refresh vLLM model lists after peer downloads and deletions (#200)

- The owning computer's vLLM model list now updates automatically when a peer downloads or deletes a model, including while the engine is stopped.

## 1.0.21 — Keep slow engine status checks from delaying engine controls (#180)

- Starting, stopping, and changing an engine's port no longer wait for a separate status check to finish.
- Model-list requests from other devices now return an error if they cannot finish in time, allowing those devices to keep their last known model lists.

## 1.0.20 — Recover stale macOS helper registrations after upgrades (#201)

- Allow a delayed, bounded retry when macOS retains the privileged helper's old signing identity after an upgrade.
- Preserve the retry limit across application restarts and pending background-item approval.

## 1.0.19 — Launch at login and start minimized to the tray (#97)

- New Startup section in Settings > Service with two switches: launch at login, and start minimized to the tray.
- A launch by the login item stays in the tray and opens the Overview from the tray menu; a launch by hand still opens the window.
- Launch at login shows what the operating system will do. If you disable or remove PAIR's startup entry outside the app (Windows Task Manager or startup apps settings, macOS System Settings, or your Linux desktop's startup settings), PAIR leaves it off and the switch shows off; turning the switch on again enables it.
- Supported on Windows, macOS and Linux. Off by default: nothing is registered until launch at login is enabled.

## 1.0.18 — Choose ModelScope for llama.cpp model downloads (#186)

- Select Hugging Face or ModelScope in llama.cpp Settings. The saved choice controls model browsing, search, and downloads on that device; Hugging Face remains the default.
- ModelScope verifies complete download sizes and SHA-256 checksums. Interrupted downloads restart from the beginning.
- Model search runs automatically after two characters and a short typing pause. Searches run one at a time, with only the latest query continuing next; Enter and the search button bypass the pause.

## 1.0.17 — Stalled candidates yield to their peers for one deadline (#144)

- A candidate that used up a full first-byte deadline without producing content is ranked behind its peers for one deadline.

## 1.0.16 — Local node figures stay current in discovery (#5)

- The scanner republishes its own entry on every peer refresh, so GPU, CPU and memory figures follow the node instead of freezing at daemon start.

## 1.0.15 — vLLM engine support (#181)

- vLLM can now be installed and managed from PAIR like the other engines.
- vLLM can download, load, eject and delete models from the local Hugging Face cache; loading another model restarts vLLM on it, and the previous model is restored if it fails.
- vLLM picks the right tool-call parser for each model, so agent clients work with Qwen, Granite and other models.
- vLLM uses the Hugging Face cache (or its `--download-dir`), mirror, token and offline settings set in its launch settings, and downloads only the weights it loads.
- vLLM is shown as starting while it downloads and loads a model, and Stop or Eject works during that time.
- A download that vLLM could not load is refused before anything is downloaded, and Add model shows who published each model.
- On a Mac, FP8 models that vLLM-Metal cannot run are refused with a message to choose the BF16 version.
- The terminal interface shows a downloaded or deleted model straight away, and can download into a stopped vLLM.
- vLLM is no longer offered on Windows, where it cannot run.

## 1.0.14 — Simplify Go concurrency and collections with standard library helpers (#195)

- Refresh internal service concurrency and collection code while preserving intended application behavior.
- Apply `go fix` across the repo

## 1.0.13 — Limit JSON reads for node metadata and peer messages (#167)

- Limit JSON memory usage when processing input for node telemetry, model inventories, error synchronization, and remote engine progress. Improve connection reuse when fetching node metadata and model inventories.

## 1.0.12 — Restore macOS privileged helper communication after upgrades (#192)

- Preserve the helper-specific signing identifier needed to communicate with the macOS background helper and complete setup.
- Replace an enabled but unreachable helper once per app version after an upgrade, and keep setup incomplete until helper communication and firewall configuration succeed.

## 1.0.11 — Use the PAIR symbol in the macOS menu bar (#194)

- Replace the opaque app tile with a transparent PAIR house-and-network symbol, with Retina support.

## 1.0.10 — Background services shut down in parallel (#173)

- The background services now shut down in parallel rather than one at a time, so a busy machine no longer pays each service's shutdown in turn.
- When quitting is slow, the service log records where the time went.

## 1.0.9 — Quitting is prompt again (#137)

- Quitting no longer stalls when an engine is running outside PAIR's control. The engine shutdown that runs on the way out was being performed twice, and the repeat cost about a second.

## 1.0.8 — Removing a machine you added by address forgets it in the terminal interface (#172)

- In the terminal interface, removing a cluster member that you added with `f` now also forgets its address, so it no longer reappears after a restart.

## 1.0.7 — Copy API endpoints with /v1 included (#185)

- API endpoint URLs now include `/v1` when displayed or copied, so they can be pasted directly into Hermes and other clients that expect an OpenAI-compatible base URL.
- The getting-started examples use the copied URL directly and explain how to remove `/v1` for native Ollama clients.

## 1.0.6 — Model lookups through PAIR reach a node that has the model (#163)

- `/api/show` requests to PAIR's Ollama port now go only to a node that has the requested model. Before, they could reach a node without it and get a 404, so a client such as Hermes Agent could not read the model's details.
- Ollama model names that include the default `library` namespace or `registry.ollama.ai` host, or that differ only in case, now match the same model when PAIR picks a node. Inference requests that use such names reach a node that has the model instead of failing with a 502.

## 1.0.5 — Harden trusted-peer file paths (#159)

- Reject unsafe peer identifiers before loading, writing, or removing trust-store files, protecting cluster data from path traversal.

## 1.0.4 — Manual nodes persist across restarts (#60)

- Manually added nodes are restored after the broker or manual-node worker restarts.

## 1.0.3 — Report Ollama model download failures correctly (#138)

- Ollama model downloads now report failures when the engine sends an error record after starting an HTTP 200 stream.

## 1.0.2 — Route OpenAI Responses requests by model (#155)

- POST /v1/responses now counts as inference. PAIR sends it to a node that advertises the requested model and records it as a workload. That path used to be forwarded with no model filter.

## 1.0.1 — Add documentation for registry.go and refactor types/tests (#140)

- Refactored saved engine launch settings while preserving literal arguments, environment values, and explicit empty overrides.

## 1.0.0 — Personal AI Router 1.0.0

- Cuts release 1.0.0, which collects every change since 0.1.1 listed below. See the [1.0.0 release notes](docs/release-notes.mdx).

## 0.1.15 — Safer engine removal and data resets (#153)

- Removing an engine never follows a symlink or Windows junction into another folder.
- An LM Studio models folder linked from `~/.lmstudio/models` is kept when LM Studio is removed.
- Resetting app data, from Settings or the terminal interface, stops before deleting anything if an engine PAIR installed cannot be removed, and says which one.

## 0.1.14 — Engine install no longer shows a fake percentage (#145)

- Installing an engine no longer sits at a made-up 75%. Download progress still shows a real percentage; the install step itself now shows "Installing" with no number.

## 0.1.13 — Uninstalling keeps your downloaded models (#150)

- Uninstalling an engine keeps the models it downloaded. Uninstalling LM Studio no longer deletes `~/.lmstudio/models`.
- llama.cpp keeps its downloaded models in `~/.llamacpp`, outside PAIR's data folder, so removing PAIR's data no longer deletes them.
- Removing all data — when uninstalling PAIR, from Settings > Reset app data, or from the terminal interface's reset — now also uninstalls the engines PAIR installed, including LM Studio on Windows, and leaves engines you installed yourself alone. Downloaded models are kept.

## 0.1.12 — A rebuilt terminal interface, and one model catalogue for both front ends (#117)

- The terminal interface is organised around machines: Nodes, Jobs, Service, Errors, and Logs, with a per-machine drill-down for engines, models, ports, and hardware.
- Engines can be started with your own arguments and environment variables, edited from the terminal interface on this machine or on a paired one. Changes are validated before they are saved.
- Downloadable models are served by the engine manager, so the terminal interface and the desktop application browse the same catalogue.
- The Inference Demo runs from the terminal interface's Jobs tab, so a headless machine can demonstrate routing.
- The terminal interface says when a newer release of PAIR is published, on every tab until dismissed. It installs nothing.
- Pairing keys follow the words on screen: `p` pairs, `a` accepts, `f` finds a machine by address.

## 0.1.11 — llama.cpp is a PAIR-managed engine (#148)

- llama.cpp can be installed, started, stopped, and updated from PAIR, alongside Ollama and LM Studio.
- Browse and pull llama.cpp models from the model hub, sourced live from approved Hugging Face publishers, with a bounded search across public publishers.
- Delete a downloaded llama.cpp model from the engine's model list.
- Inference routed to llama.cpp goes through the local proxy, so the engine participates in cluster routing like the others.
- On Windows, PAIR installs the Visual C++ runtime llama.cpp requires.

## 0.1.10 — The desktop app is called NVIDIA PAIR (#147)

- The application now appears as **NVIDIA PAIR** in Finder, the Dock, and the macOS menu bar, instead of the abbreviated `PAIR`.

## 0.1.9 — Clearer in-flight jobs (#141)

- Jobs that have not started yet are labeled In flight, and they and their connection lines use the same yellow as the GPU chart.
- A job's card names the node it was sent to with "Sent to" until the job starts, including a job that fails or is cancelled before it starts, instead of "Ran on".

## 0.1.8 — Retry failed scheduler priority notifications (#122)

- The scheduler retries changed priorities after a failed local notification write and keeps its status aligned with the last successful delivery.

## 0.1.7 — Workload broadcast reliability: ordered broadcasts, dedup after emit (#80)

- Inter-node workload broadcasts are now serialized in origin order, so a lifecycle remove can no longer overtake its own upsert on a peer and resurrect a ghost workload.
- Dedup keys are recorded only after the broker emit succeeds; a failed emit's retry is no longer swallowed as a duplicate.

## 0.1.6 — The app is now called NVIDIA PAIR (#132)

- The desktop app, tray, shortcuts, and installer now show the name NVIDIA PAIR.
- Installed programs lists show NVIDIA Corporation as the publisher.
- Existing installs keep their settings, engines, cluster membership, and firewall rules when they update.

## 0.1.5 — Avoid unnecessary cluster trust notifications (#62)

- Cluster trust notifications now follow successfully saved peer endorsements. Duplicate endorsements and failed writes no longer cause unnecessary refreshes.

## 0.1.4 — Fix HTTP connection reuse in engine health probes (#37)

- Periodic engine monitoring now reuses HTTP/1 connections instead of opening a new connection for every health probe.

## 0.1.3 — Route Anthropic Messages API requests (#27)

- The Ollama and LM Studio endpoints offered by PAIR now accept requests for the Anthropic Messages API via POST to the /v1/messages endpoint and direct them to the owner of the requested model, just as happens with the other inference methods.

## 0.1.2 — fix(mdns): send responses from UDP 5353 (GitHub Issue #1) (#102)

- Discovery traffic now originates from UDP 5353, allowing standards-compliant mDNS peers and network reflectors to accept PAIR node records.

## 0.1.1

### Fixed

- Building from source for an Intel/AMD (`x64`) target failed while compiling
  the bundled log sanitizer. The packaging script passed Electron's `x64`
  architecture name straight to the Go toolchain, which expects `amd64`.
  Arm64 targets were unaffected.

This release contains no application changes. The fix is to the build tooling
only, and the published 0.1.0 installers were not affected by it, so 0.1.1 is
functionally identical to 0.1.0 for anyone installing it.

## 0.1.0

### Fixed

- **Windows on Arm installations were missing every executable.** The
  installer's compressed payload used a compression filter its extractor could
  not decode, so an install reported success with the application tree present
  but all `.exe` and `.dll` files silently skipped. Arm64 installs now
  complete correctly.
- **Windows on Arm now installs under 64-bit Program Files** instead of the
  32-bit location.
- **Silent installs no longer abort** on the installer's payload check.

### Changed

- Raised the Electron floor and updated the Go toolchain and service
  dependencies to pick up security fixes.
- Trimmed the README, and added an `AGENTS.md` so an agent working from a fork
  has an entry point.
