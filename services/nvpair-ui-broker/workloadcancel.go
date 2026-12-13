// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
)

// codeWorkloadNotLocal is the JSON-RPC error code for a workloads:cancel aimed
// at a job another node received. Only the node whose proxy received a job
// holds its connection, so only that node can cancel it.
const codeWorkloadNotLocal = -32012

// workloadsCancelParams names one job by its full identity, the same
// (originatedFrom, engine, runId, id) key the workload store uses. The engine
// is the engine-manager name ("lmstudio", not the desktop's "lm-studio").
type workloadsCancelParams struct {
	OriginatedFrom string `json:"originatedFrom"`
	Engine         string `json:"engine"`
	RunID          string `json:"runId"`
	ID             string `json:"id"`
}

// handleWorkloadsCancel relays workloads:cancel to the proxy facade that is
// handling the job. The proxy answers once it has cancelled the job's context;
// the job's terminal "cancelled" event then arrives on the normal workload
// path, so a successful response here is not itself the state change.
//
// Clients call this rather than <engine>-proxy:workload/cancel so they need
// no knowledge of which facade holds a job, and so the origin check lives here,
// where cancelling a job received by another node can later be added.
func (b *Broker) handleWorkloadsCancel(msg *Message) {
	respondErr := func(code int, format string, args ...any) {
		if err := b.codec.RespondError(msg.ID, code, fmt.Sprintf(format, args...)); err != nil {
			log.Printf("failed to respond to workloads:cancel: %v", err)
		}
	}

	var params workloadsCancelParams
	if err := json.Unmarshal(msg.Params, &params); err != nil ||
		params.OriginatedFrom == "" || params.Engine == "" || params.RunID == "" || params.ID == "" {
		respondErr(-32602, `invalid params: expected {"originatedFrom", "engine", "runId", "id"}`)
		return
	}
	if params.OriginatedFrom != b.nodeID {
		respondErr(codeWorkloadNotLocal, "only jobs requested from this node can be cancelled")
		return
	}
	profile, ok := engineProxyProfileFor(params.Engine)
	if !ok {
		respondErr(-32602, "unknown engine %q", params.Engine)
		return
	}
	p := b.engineProxyHandle(profile)
	if p == nil {
		respondErr(-32000, "%s not available", profile.ComponentName())
		return
	}

	forward, err := json.Marshal(map[string]string{"runId": params.RunID, "id": params.ID})
	if err != nil {
		respondErr(-32603, "failed to encode cancel request: %v", err)
		return
	}
	result, rpcErr, err := p.Call(context.Background(), profile.addressed("workload/cancel"), forward)
	switch {
	case err != nil:
		respondErr(-32000, "proxy call failed: %v", err)
	case rpcErr != nil:
		// The proxy's code is passed through unchanged: it is how a caller
		// tells "already finished" apart from a failure to reach the proxy.
		respondErr(rpcErr.Code, "%s", rpcErr.Message)
	default:
		slog.Info("workload cancel relayed", "engine", params.Engine, "id", params.ID)
		if err := b.codec.Respond(msg.ID, result); err != nil {
			log.Printf("failed to respond to workloads:cancel: %v", err)
		}
	}
}
