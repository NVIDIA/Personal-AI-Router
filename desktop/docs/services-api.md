# services JSON-RPC surface (GENERATED)

> **Do not edit by hand.** Regenerate with `npm run service-contracts:write`
> (or `tsx scripts/verify-service-contracts.ts --write`). Extracts the
> current sibling `services/` tree and cross-checks it against the
> Electron bridge. Integration notes live in `docs/services-backend.md`;
> capability status lives in `docs/services-parity.md`.

- **Source tree**: `services/` in this monorepo
- **Versions**: see `services/versions.json` (services suite and per-component)
- **Legend**: ✅ referenced by the bridge · ❌ MISSING (no consumer/caller) · ➖ ignored (see `docs/service-contract-exceptions.json`)

## Drift summary

### Notifications emitted but NOT consumed by the bridge
- none ✅

### Requests the backend handles but the bridge never calls (unused capability)
- ⚠️ nvpair-engine-manager → custom:remote-refresh
- ⚠️ nvpair-engine-manager → engine:check-updates
- ⚠️ nvpair-engine-manager → engine:configure-launch
- ⚠️ nvpair-engine-manager → engine:configured-ports
- ⚠️ nvpair-engine-manager → engine:describe
- ⚠️ nvpair-engine-manager → engine:errors
- ⚠️ nvpair-engine-manager → engine:get-launch
- ⚠️ nvpair-engine-manager → engine:logs
- ⚠️ nvpair-engine-manager → engine:preview-launch
- ⚠️ nvpair-engine-manager → engine:remote-apply-settings
- ⚠️ nvpair-engine-manager → engine:remote-check-updates
- ⚠️ nvpair-engine-manager → engine:remote-get-settings
- ⚠️ nvpair-engine-manager → engine:remote-preview-settings
- ⚠️ nvpair-engine-manager → engine:restart
- ⚠️ nvpair-engine-manager → engine:set-port
- ⚠️ nvpair-engine-manager → internal:set-reserved-port
- ⚠️ nvpair-job-scheduler → scheduler:get-interval
- ⚠️ nvpair-job-scheduler → scheduler:get-status
- ⚠️ nvpair-job-scheduler → scheduler:set-interval
- ⚠️ nvpair-job-scheduler → scheduler:tick
- ⚠️ nvpair-manual-nodes → custom/probe
- ⚠️ nvpair-node-info → n/a
- ⚠️ nvpair-node-settings → settings/get-cluster-auto-sync
- ⚠️ nvpair-node-settings → settings/get-engine-allow-lan-bind
- ⚠️ nvpair-node-settings → settings/get-force-ports
- ⚠️ nvpair-node-settings → settings/set-cluster-auto-sync
- ⚠️ nvpair-node-settings → settings/set-engine-allow-lan-bind
- ⚠️ nvpair-node-settings → settings/set-force-ports
- ⚠️ nvpair-proxy → facade/enable
- ⚠️ nvpair-proxy → node/selected
- ⚠️ nvpair-proxy → node/set-local-backend
- ⚠️ nvpair-proxy → node/set-local-models
- ⚠️ nvpair-ui-broker → discovery:unsubscribe
- ⚠️ nvpair-ui-broker → engine:check-updates
- ⚠️ nvpair-ui-broker → engine:configure-launch
- ⚠️ nvpair-ui-broker → engine:restart
- ⚠️ nvpair-ui-broker → engine:set-port
- ⚠️ nvpair-ui-broker → engine:set-reserved-port
- ⚠️ nvpair-ui-broker → engine:unsubscribe
- ⚠️ nvpair-ui-broker → internal:set-reserved-port
- ⚠️ nvpair-ui-broker → workloads:unsubscribe

### Backend binaries not listed in `modular-binaries.ts`
- none ✅

## nvpair-cluster-manager

| Method | Direction | In bridge? |
|---|---|---|
| `cluster:identity-changed` | notification (we consume) | ✅ yes |
| `cluster:invite-canceled` | notification (we consume) | ✅ yes |
| `cluster:invite-expired` | notification (we consume) | ✅ yes |
| `cluster:invite-received` | notification (we consume) | ✅ yes |
| `cluster:trust-changed` | notification (we consume) | ➖ ignored |
| `nodes:changed` | notification (we consume) | ✅ yes |
| `cluster:cancel-invite` | request (we call) | ✅ yes |
| `cluster:create` | request (we call) | ✅ yes |
| `cluster:get-node-id` | request (we call) | ✅ yes |
| `cluster:invite-node` | request (we call) | ✅ yes |
| `cluster:invite-status` | request (we call) | ✅ yes |
| `cluster:leave` | request (we call) | ✅ yes |
| `cluster:respond-to-invite` | request (we call) | ✅ yes |
| `cluster:set-identity` | request (we call) | ✅ yes |
| `nodes:get-initial` | request (we call) | ✅ yes |
| `nodes:remove` | request (we call) | ✅ yes |

**Dynamic / unresolved notify sites (verify by hand — `npm run service-contracts` prints the line numbers):**
- `notifyMethod (var)  (httpserver.go, 2 sites)`

## nvpair-engine-manager

| Method | Direction | In bridge? |
|---|---|---|
| `engine:install-progress` | notification (we consume) | ✅ yes |
| `engine:models-changed` | notification (we consume) | ✅ yes |
| `engine:pull-progress` | notification (we consume) | ✅ yes |
| `engine:ready` | notification (we consume) | ✅ yes |
| `engine:remote-progress` | notification (we consume) | ✅ yes |
| `engine:settings-changed` | notification (we consume) | ✅ yes |
| `engine:settings-disconnected` | notification (we consume) | ✅ yes |
| `engine:state-changed` | notification (we consume) | ✅ yes |
| `errors:clear` | notification (we consume) | ✅ yes |
| `errors:report` | notification (we consume) | ✅ yes |
| `custom:remote-add` | request (we call) | ➖ ignored |
| `custom:remote-get-port` | request (we call) | ➖ ignored |
| `custom:remote-list` | request (we call) | ➖ ignored |
| `custom:remote-refresh` | request (we call) | ⚠️ not called |
| `custom:remote-remove` | request (we call) | ➖ ignored |
| `custom:remote-set-port` | request (we call) | ➖ ignored |
| `engine:action` | request (we call) | ✅ yes |
| `engine:cancel-pull` | request (we call) | ✅ yes |
| `engine:catalog` | request (we call) | ✅ yes |
| `engine:check-updates` | request (we call) | ⚠️ not called |
| `engine:configure-launch` | request (we call) | ⚠️ not called |
| `engine:configured-ports` | request (we call) | ⚠️ not called |
| `engine:describe` | request (we call) | ⚠️ not called |
| `engine:errors` | request (we call) | ⚠️ not called |
| `engine:get-installed` | request (we call) | ✅ yes |
| `engine:get-launch` | request (we call) | ⚠️ not called |
| `engine:install` | request (we call) | ✅ yes |
| `engine:logs` | request (we call) | ⚠️ not called |
| `engine:models` | request (we call) | ✅ yes |
| `engine:prepare-shutdown` | request (we call) | ➖ ignored |
| `engine:preview-launch` | request (we call) | ⚠️ not called |
| `engine:remote-apply-settings` | request (we call) | ⚠️ not called |
| `engine:remote-cancel-pull` | request (we call) | ✅ yes |
| `engine:remote-check-updates` | request (we call) | ⚠️ not called |
| `engine:remote-delete-model` | request (we call) | ✅ yes |
| `engine:remote-get-installed` | request (we call) | ✅ yes |
| `engine:remote-get-settings` | request (we call) | ⚠️ not called |
| `engine:remote-install` | request (we call) | ✅ yes |
| `engine:remote-load-model` | request (we call) | ✅ yes |
| `engine:remote-preview-settings` | request (we call) | ⚠️ not called |
| `engine:remote-pull-model` | request (we call) | ✅ yes |
| `engine:remote-start` | request (we call) | ✅ yes |
| `engine:remote-stop` | request (we call) | ✅ yes |
| `engine:remote-unload-model` | request (we call) | ✅ yes |
| `engine:remote-update` | request (we call) | ✅ yes |
| `engine:restart` | request (we call) | ⚠️ not called |
| `engine:set-port` | request (we call) | ⚠️ not called |
| `engine:start` | request (we call) | ✅ yes |
| `engine:status` | request (we call) | ✅ yes |
| `engine:stop` | request (we call) | ✅ yes |
| `engine:uninstall` | request (we call) | ✅ yes |
| `engine:uninstall-managed` | request (we call) | ✅ yes |
| `engine:update` | request (we call) | ✅ yes |
| `error` | request (we call) | ✅ yes |
| `internal:set-reserved-port` | request (we call) | ⚠️ not called |

**Dynamic / unresolved notify sites (verify by hand — `npm run service-contracts` prints the line numbers):**
- `method (var)  (executor.go)`

## nvpair-errors

| Method | Direction | In bridge? |
|---|---|---|
| `errors:update` | notification (we consume) | ✅ yes |
| `ready` | notification (we consume) | ✅ yes |
| `errors:clear` | request (we call) | ✅ yes |
| `errors:get-initial` | request (we call) | ✅ yes |
| `errors:report` | request (we call) | ✅ yes |

## nvpair-job-scheduler

| Method | Direction | In bridge? |
|---|---|---|
| `ready` | notification (we consume) | ✅ yes |
| `schedule:priority` | notification (we consume) | ✅ yes |
| `discovery:nodes-changed` | request (we call) | ✅ yes |
| `scheduler:get-interval` | request (we call) | ⚠️ not called |
| `scheduler:get-status` | request (we call) | ⚠️ not called |
| `scheduler:set-interval` | request (we call) | ⚠️ not called |
| `scheduler:tick` | request (we call) | ⚠️ not called |
| `workloads:remove` | request (we call) | ✅ yes |
| `workloads:upsert` | request (we call) | ✅ yes |

## nvpair-manual-nodes

| Method | Direction | In bridge? |
|---|---|---|
| `custom/removed` | notification (we consume) | ➖ ignored |
| `custom/updated` | notification (we consume) | ➖ ignored |
| `errors:clear` | notification (we consume) | ✅ yes |
| `errors:report` | notification (we consume) | ✅ yes |
| `node/discovered` | notification (we consume) | ✅ yes |
| `node/removed` | notification (we consume) | ✅ yes |
| `node/updated` | notification (we consume) | ✅ yes |
| `ready` | notification (we consume) | ✅ yes |
| `custom/add` | request (we call) | ✅ yes |
| `custom/probe` | request (we call) | ⚠️ not called |
| `custom/remove` | request (we call) | ✅ yes |
| `node/add` | request (we call) | ✅ yes |
| `node/remove` | request (we call) | ✅ yes |
| `nodes/list` | request (we call) | ✅ yes |

## nvpair-node-info

| Method | Direction | In bridge? |
|---|---|---|
| `n/a` | request (we call) | ⚠️ not called |

## nvpair-node-scanner

| Method | Direction | In bridge? |
|---|---|---|
| `ready` | notification (we consume) | ✅ yes |

**Dynamic / unresolved notify sites (verify by hand — `npm run service-contracts` prints the line numbers):**
- `method (var)  (daemon.go, 4 sites)`

## nvpair-node-settings

| Method | Direction | In bridge? |
|---|---|---|
| `connection/cluster-auto-sync` | notification (we consume) | ➖ ignored |
| `connection/cluster-identity` | notification (we consume) | ✅ yes |
| `ready` | notification (we consume) | ✅ yes |
| `settings/get-cluster-auto-sync` | request (we call) | ⚠️ not called |
| `settings/get-cluster-friendly-name` | request (we call) | ✅ yes |
| `settings/get-cluster-id` | request (we call) | ✅ yes |
| `settings/get-engine-allow-lan-bind` | request (we call) | ⚠️ not called |
| `settings/get-force-ports` | request (we call) | ⚠️ not called |
| `settings/set-cluster-auto-sync` | request (we call) | ⚠️ not called |
| `settings/set-cluster-friendly-name` | request (we call) | ✅ yes |
| `settings/set-cluster-id` | request (we call) | ✅ yes |
| `settings/set-engine-allow-lan-bind` | request (we call) | ⚠️ not called |
| `settings/set-force-ports` | request (we call) | ⚠️ not called |

## nvpair-proxy

| Method | Direction | In bridge? |
|---|---|---|
| `error` | notification (we consume) | ✅ yes |
| `errors:clear` | notification (we consume) | ✅ yes |
| `errors:report` | notification (we consume) | ✅ yes |
| `node/discovered` | notification (we consume) | ✅ yes |
| `node/removed` | notification (we consume) | ✅ yes |
| `node/selection-changed` | notification (we consume) | ➖ ignored |
| `node/updated` | notification (we consume) | ✅ yes |
| `proxy/request` | notification (we consume) | ✅ yes |
| `proxy/request-started` | notification (we consume) | ➖ ignored |
| `ready` | notification (we consume) | ✅ yes |
| `facade/enable` | request (we call) | ⚠️ not called |
| `node/add-manual` | request (we call) | ✅ yes |
| `node/remove-manual` | request (we call) | ✅ yes |
| `node/select` | request (we call) | ✅ yes |
| `node/selected` | request (we call) | ⚠️ not called |
| `node/set-local-backend` | request (we call) | ⚠️ not called |
| `node/set-local-models` | request (we call) | ⚠️ not called |
| `node/set-priority` | request (we call) | ✅ yes |
| `nodes/list` | request (we call) | ✅ yes |

**Dynamic / unresolved notify sites (verify by hand — `npm run service-contracts` prints the line numbers):**
- `method (var)  (proxy.go)`

## nvpair-tui

| Method | Direction | In bridge? |
|---|---|---|
| `cluster:identity-changed` | request (we call) | ✅ yes |
| `cluster:invite-canceled` | request (we call) | ✅ yes |
| `cluster:invite-declined` | request (we call) | ✅ yes |
| `cluster:invite-expired` | request (we call) | ✅ yes |
| `cluster:invite-failed` | request (we call) | ✅ yes |
| `cluster:invite-received` | request (we call) | ✅ yes |
| `discovery:nodes-changed` | request (we call) | ✅ yes |
| `engine:install-progress` | request (we call) | ✅ yes |
| `engine:models-changed` | request (we call) | ✅ yes |
| `engine:pull-progress` | request (we call) | ✅ yes |
| `engine:remote-progress` | request (we call) | ✅ yes |
| `engine:settings-changed` | request (we call) | ✅ yes |
| `engine:settings-disconnected` | request (we call) | ✅ yes |
| `engine:state-changed` | request (we call) | ✅ yes |
| `error` | request (we call) | ✅ yes |
| `errors:update` | request (we call) | ✅ yes |
| `nodes:changed` | request (we call) | ✅ yes |
| `workloads:remove` | request (we call) | ✅ yes |
| `workloads:upsert` | request (we call) | ✅ yes |

## nvpair-ui-broker

| Method | Direction | In bridge? |
|---|---|---|
| `app:ready` | notification (we consume) | ✅ yes |
| `custom:relay-reply` | notification (we consume) | ➖ ignored |
| `custom:set-models` | notification (we consume) | ➖ ignored |
| `discovery:nodes-changed` | notification (we consume) | ✅ yes |
| `engine:restore-enabled` | notification (we consume) | ➖ ignored |
| `engine:settings-changed` | notification (we consume) | ✅ yes |
| `engine:settings-projection` | notification (we consume) | ➖ ignored |
| `engine:settings-reply` | notification (we consume) | ➖ ignored |
| `errors:clear` | notification (we consume) | ✅ yes |
| `errors:report` | notification (we consume) | ✅ yes |
| `errors:update` | notification (we consume) | ✅ yes |
| `workloads:upsert` | notification (we consume) | ✅ yes |
| `connection/cluster-auto-sync` | request (we call) | ➖ ignored |
| `connection/cluster-identity` | request (we call) | ✅ yes |
| `custom/add` | request (we call) | ✅ yes |
| `custom/get-port` | request (we call) | ✅ yes |
| `custom/list` | request (we call) | ✅ yes |
| `custom/refresh` | request (we call) | ✅ yes |
| `custom/remove` | request (we call) | ✅ yes |
| `custom/removed` | request (we call) | ➖ ignored |
| `custom/set-port` | request (we call) | ✅ yes |
| `custom/updated` | request (we call) | ➖ ignored |
| `discovery:get-nodes` | request (we call) | ✅ yes |
| `discovery:subscribe` | request (we call) | ✅ yes |
| `discovery:unsubscribe` | request (we call) | ⚠️ not called |
| `engine:apply-settings` | request (we call) | ✅ yes |
| `engine:check-updates` | request (we call) | ⚠️ not called |
| `engine:configure-launch` | request (we call) | ⚠️ not called |
| `engine:get-installed` | request (we call) | ✅ yes |
| `engine:get-settings` | request (we call) | ✅ yes |
| `engine:install` | request (we call) | ✅ yes |
| `engine:preview-settings` | request (we call) | ✅ yes |
| `engine:restart` | request (we call) | ⚠️ not called |
| `engine:set-port` | request (we call) | ⚠️ not called |
| `engine:set-reserved-port` | request (we call) | ⚠️ not called |
| `engine:start` | request (we call) | ✅ yes |
| `engine:status` | request (we call) | ✅ yes |
| `engine:stop` | request (we call) | ✅ yes |
| `engine:subscribe` | request (we call) | ✅ yes |
| `engine:unsubscribe` | request (we call) | ⚠️ not called |
| `engine:update` | request (we call) | ✅ yes |
| `errors:get-initial` | request (we call) | ✅ yes |
| `internal:set-reserved-port` | request (we call) | ⚠️ not called |
| `node/add` | request (we call) | ✅ yes |
| `node/discovered` | request (we call) | ✅ yes |
| `node/remove` | request (we call) | ✅ yes |
| `node/removed` | request (we call) | ✅ yes |
| `node/updated` | request (we call) | ✅ yes |
| `nodes/list` | request (we call) | ✅ yes |
| `ready` | request (we call) | ✅ yes |
| `workloads:get-initial` | request (we call) | ✅ yes |
| `workloads:remove` | request (we call) | ✅ yes |
| `workloads:subscribe` | request (we call) | ✅ yes |
| `workloads:unsubscribe` | request (we call) | ⚠️ not called |

**Dynamic / unresolved notify sites (verify by hand — `npm run service-contracts` prints the line numbers):**
- `method (var)  (broker.go, 5 sites)`
- `method (var)  (clustermanager.go)`
- `method (var)  (errors.go)`
- `target (var)  (modelrequest.go)`
- `method (var)  (proxy.go, 2 sites)`
- `method (var)  (rpcworker.go, 2 sites)`

## nvpair-workload-manager

| Method | Direction | In bridge? |
|---|---|---|
| `ready` | notification (we consume) | ✅ yes |
| `workloads:remove` | notification (we consume) | ✅ yes |
| `workloads:upsert` | notification (we consume) | ✅ yes |

