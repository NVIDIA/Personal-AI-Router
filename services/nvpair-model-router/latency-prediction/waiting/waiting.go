// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package waiting estimates admission and drain times for a fixed-slot FCFS queue.
package waiting

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	prediction "nvpair-latency-prediction"
)

// Providers wrap ErrWaitingUnavailable when a required observation is missing.
var ErrWaitingUnavailable = errors.New("waiting estimate unavailable")

type TaskKey struct {
	OriginatedFrom, Engine, RunID, ID string
}

type RunningTask struct {
	Key             TaskKey
	Phase           string
	GeneratedTokens *int
}

type QueueProvider interface {
	ReadQueue(ctx context.Context, hostUUID, engine string) (k int, running []RunningTask, queued []TaskKey, err error)
}
type PrefillProvider interface {
	LookupPrefill(ctx context.Context, key TaskKey, hostUUID string) (time.Duration, error)
}
type DecodeProvider interface {
	LookupFullDecode(ctx context.Context, key TaskKey, hostUUID string) (time.Duration, error)
	LookupDecodeProgressEstimate(ctx context.Context, key TaskKey, hostUUID string) (float64, time.Duration, error)
}

// HistoryProvider is an optional capability of the decode provider.
type HistoryProvider interface {
	LookupHistoricalRemaining(ctx context.Context, key TaskKey, hostUUID string) (time.Duration, error)
}

type Waiting struct {
	queue   QueueProvider
	prefill PrefillProvider
	decode  DecodeProvider
}

func NewWaiting(queue QueueProvider, prefill PrefillProvider, decode DecodeProvider) *Waiting {
	return &Waiting{queue, prefill, decode}
}

func (w *Waiting) EstimateWaiting(ctx context.Context, hostUUID, engine string, workloads []prediction.Workload) (time.Duration, time.Duration, error) {
	if ctx == nil || hostUUID == "" || engine == "" || w == nil || w.queue == nil || w.prefill == nil || w.decode == nil {
		return 0, 0, errors.New("waiting requires context, host, engine and three providers")
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	active := make(map[TaskKey]bool)
	for _, job := range workloads {
		if job.ScheduledOn != hostUUID || job.Engine != engine || (job.State != "running" && job.State != "queued") {
			continue
		}
		key := TaskKey{job.OriginatedFrom, job.Engine, job.RunID, job.ID}
		if active[key] || key.OriginatedFrom == "" || key.RunID == "" || key.ID == "" {
			return 0, 0, fmt.Errorf("%w: ambiguous workload %+v", ErrWaitingUnavailable, key)
		}
		active[key] = true
	}
	k, running, queued, err := w.queue.ReadQueue(ctx, hostUUID, engine)
	if err != nil {
		return 0, 0, fmt.Errorf("read queue: %w", err)
	}
	if k <= 0 || len(running) > k {
		return 0, 0, fmt.Errorf("%w: inconsistent slot count", ErrWaitingUnavailable)
	}
	for _, task := range running {
		if !active[task.Key] {
			return 0, 0, fmt.Errorf("%w: unexpected running task %+v", ErrWaitingUnavailable, task.Key)
		}
		delete(active, task.Key)
	}
	for _, key := range queued {
		if !active[key] {
			return 0, 0, fmt.Errorf("%w: unexpected queued task %+v", ErrWaitingUnavailable, key)
		}
		delete(active, key)
	}
	if len(active) > 0 {
		return 0, 0, fmt.Errorf("%w: queue omitted %d workloads", ErrWaitingUnavailable, len(active))
	}
	busy := make([]time.Duration, len(running))
	for i, task := range running {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		switch task.Phase {
		case "prefill":
			busy[i], err = w.full(ctx, task.Key, hostUUID)
		case "decode":
			busy[i], err = w.remaining(ctx, task, hostUUID)
		default:
			err = fmt.Errorf("%w: unknown phase %q", ErrWaitingUnavailable, task.Phase)
		}
		if err != nil {
			return 0, 0, fmt.Errorf("running task %+v: %w", task.Key, err)
		}
	}
	service := make([]time.Duration, len(queued))
	for i, key := range queued {
		service[i], err = w.full(ctx, key, hostUUID)
		if err != nil {
			return 0, 0, fmt.Errorf("queued task %+v: %w", key, err)
		}
	}
	admission, drain, err := simulate(k, busy, service)
	if ctx.Err() != nil {
		return 0, 0, ctx.Err()
	}
	return admission, drain, err
}

func (w *Waiting) full(ctx context.Context, key TaskKey, host string) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	p, err := w.prefill.LookupPrefill(ctx, key, host)
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	d, err := w.decode.LookupFullDecode(ctx, key, host)
	if err != nil {
		return 0, err
	}
	if p < 0 || d < 0 || p > math.MaxInt64-d {
		return 0, fmt.Errorf("%w: invalid service duration", ErrWaitingUnavailable)
	}
	return p + d, nil
}

func (w *Waiting) remaining(ctx context.Context, task RunningTask, host string) (time.Duration, error) {
	if task.GeneratedTokens != nil {
		if *task.GeneratedTokens < 0 {
			return 0, fmt.Errorf("%w: negative token count", ErrWaitingUnavailable)
		}
		tokens, tpot, err := w.decode.LookupDecodeProgressEstimate(ctx, task.Key, host)
		if err != nil {
			return 0, err
		}
		if tokens < 0 || math.IsNaN(tokens) || math.IsInf(tokens, 0) || tpot <= 0 {
			return 0, fmt.Errorf("%w: invalid decode estimate", ErrWaitingUnavailable)
		}
		if left := tokens - float64(*task.GeneratedTokens); left > 0 {
			ns := math.Round(left * float64(tpot))
			if ns >= float64(math.MaxInt64) {
				return 0, fmt.Errorf("%w: decode duration overflow", ErrWaitingUnavailable)
			}
			return time.Duration(ns), nil
		}
	}
	history, ok := w.decode.(HistoryProvider)
	if !ok {
		return 0, fmt.Errorf("%w: missing historical remaining time", ErrWaitingUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	d, err := history.LookupHistoricalRemaining(ctx, task.Key, host)
	if err == nil && d < 0 {
		return 0, fmt.Errorf("%w: negative historical duration", ErrWaitingUnavailable)
	}
	return d, err
}

// SimulateWaiting accepts a positive slot count, at most k running tasks, and
// nonnegative durations whose slot completion times fit in time.Duration.
func SimulateWaiting(k int, running, queued []time.Duration) (time.Duration, time.Duration) {
	a, d, err := simulate(k, running, queued)
	if err != nil {
		panic(err)
	}
	return a, d
}

func simulate(k int, running, queued []time.Duration) (time.Duration, time.Duration, error) {
	if k <= 0 || len(running) > k {
		return 0, 0, errors.New("invalid slot count")
	}
	// Materialize slots only when occupied. Unassigned slots release at zero.
	slots := append([]time.Duration(nil), running...)
	for _, d := range slots {
		if d < 0 {
			return 0, 0, errors.New("negative running duration")
		}
	}
	for _, d := range queued {
		if d < 0 {
			return 0, 0, errors.New("negative queued duration")
		}
		if len(slots) < k {
			slots = append(slots, d)
			continue
		}
		first := 0
		for i, t := range slots {
			if t < slots[first] {
				first = i
			}
		}
		if slots[first] > math.MaxInt64-d {
			return 0, 0, fmt.Errorf("%w: slot duration overflow", ErrWaitingUnavailable)
		}
		slots[first] += d
	}
	var admission, drain time.Duration
	if len(slots) == k {
		admission = slots[0]
	}
	for _, t := range slots {
		admission = min(admission, t)
		drain = max(drain, t)
	}
	return admission, drain, nil
}
