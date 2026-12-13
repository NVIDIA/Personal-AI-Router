// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	stderrors "errors"
)

// errCancelledByUser is the cause a job's context carries when an operator
// cancelled it through workload/cancel. Every place that reads the request
// context's end tells this apart from the client going away: the client is
// still connected, so it is owed an answer, and the job's terminal message
// must say who stopped it.
var errCancelledByUser = stderrors.New("cancelled by user")

// codeWorkloadNotFound is the JSON-RPC error code for a workload/cancel that
// names no job in flight on this facade: the job finished, never existed, or
// belongs to an earlier process (a different runId).
const codeWorkloadNotFound = -32011

// statusCancelledByUser answers a client whose job was cancelled before any
// response reached it. 499 follows nginx's "request closed" convention, and is
// a 4xx so that OpenAI-style SDKs, which resend on 408, 409, 429 and 5xx, do
// not quietly start the cancelled job again.
const statusCancelledByUser = 499

// cancelWorkloadParams names one job on one facade. The id is the facade's
// request counter, which restarts with the process, so runId is required to
// keep a cancel aimed at an earlier process from hitting a reused id.
type cancelWorkloadParams struct {
	RunID string `json:"runId"`
	ID    string `json:"id"`
}

type cancelWorkloadResult struct {
	Cancelled bool `json:"cancelled"`
}

// cancelledByUser reports whether ctx ended because an operator cancelled the
// job, as opposed to the client leaving or the proxy shutting down.
func cancelledByUser(ctx context.Context) bool {
	return stderrors.Is(context.Cause(ctx), errCancelledByUser)
}

// cancelledReason is the terminal message for a job whose context has ended:
// "cancelled by user" for an operator cancel, otherwise fallback.
func cancelledReason(ctx context.Context, fallback string) string {
	if cancelledByUser(ctx) {
		return errCancelledByUser.Error()
	}
	return fallback
}

// registerJob makes a job cancellable by id for as long as its handler runs.
func (f *facade) registerJob(id string, cancel context.CancelCauseFunc) {
	f.jobsMu.Lock()
	defer f.jobsMu.Unlock()
	if f.jobs == nil {
		f.jobs = make(map[string]context.CancelCauseFunc)
	}
	f.jobs[id] = cancel
}

// releaseJob removes a finished job and releases its context.
func (f *facade) releaseJob(id string, cancel context.CancelCauseFunc) {
	f.jobsMu.Lock()
	delete(f.jobs, id)
	f.jobsMu.Unlock()
	cancel(nil)
}

// cancelJob cancels the job with this id, reporting whether one was in flight.
// Cancelling the job's context does everything else: the handler's own
// watchers emit the terminal event, abandon the retry loop, and tear down the
// upstream request exactly as they do when a client disconnects.
func (f *facade) cancelJob(id string) bool {
	f.jobsMu.Lock()
	cancel, ok := f.jobs[id]
	f.jobsMu.Unlock()
	if ok {
		cancel(errCancelledByUser)
	}
	return ok
}
