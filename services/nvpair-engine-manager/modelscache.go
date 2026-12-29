// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"time"
)

// This file holds the two mechanisms that keep the engine manager from asking
// the same expensive question twice. The field report that motivated them:
// every model-inventory caller — the residency watcher's own tick, this
// node's scanner, and each peer's scanner — triggered a full sweep, and each
// sweep spawned a cold-started CLI process, up to six of them at once on a
// cluster node. A live sweep is now shared instead of duplicated, and a
// read-only CLI list answer is reused within its manifest TTL.

// modelsSweepCall is one in-flight sweep that concurrent callers wait on
// together. The gen stamp records the cache generation at start: a sweep
// that began before an invalidating poke answers only the callers that were
// already waiting on it, never the sweep a poke started to re-check reality.
// waiters counts the callers still waiting; when the last one leaves the
// sweep is canceled — an abandoned inventory query must not keep hitting the
// engine with nobody listening.
type modelsSweepCall struct {
	gen     uint64
	done    chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
	waiters int
	res     ModelsResult
	err     error
}

// cmdCacheEntry is one reused CLI action result.
type cmdCacheEntry struct {
	raw       json.RawMessage
	expiresAt time.Time
}

// modelCache shares a live model sweep between concurrent callers and reuses
// the raw results of read-only CLI list actions within their manifest TTL. A
// poke (pokeLoaded, fired whenever a list-changing action completes)
// invalidates both layers at once: it marks the live sweep too old to join,
// and it drops every cached CLI result, so an explicit pull or delete is
// visible to the very next question. A completed sweep is never reused —
// every fresh question gets a fresh answer — only simultaneous ones share.
type modelCache struct {
	mu      sync.Mutex
	gen     uint64
	running *modelsSweepCall

	cmdMu   sync.Mutex
	cmdData map[string]cmdCacheEntry
}

func newModelCache() *modelCache { return &modelCache{} }

// sweep returns the shared sweep's result: the live one if a caller is
// already asking within this generation, otherwise a new sweep started under
// the single-flight slot. run must bound itself; it gets a context that
// survives every caller walking away.
func (c *modelCache) sweep(ctx context.Context, run func(context.Context) (ModelsResult, error)) (ModelsResult, error) {
	if err := ctx.Err(); err != nil {
		return ModelsResult{}, err
	}
	c.mu.Lock()
	if call := c.running; call != nil && call.gen == c.gen {
		call.waiters++
		c.mu.Unlock()
		return c.await(call, ctx)
	}
	call := &modelsSweepCall{gen: c.gen, done: make(chan struct{}), waiters: 1}
	call.ctx, call.cancel = context.WithCancel(context.Background())
	c.running = call
	c.mu.Unlock()

	go func() {
		defer call.cancel()
		// The sweep outlives any individual caller — an HTTP client
		// disconnecting must not cancel the others' answer — but not all
		// of them: await cancels it when the last waiter leaves.
		call.res, call.err = run(call.ctx)
		c.mu.Lock()
		if c.running == call {
			c.running = nil
		}
		c.mu.Unlock()
		close(call.done)
	}()
	return c.await(call, ctx)
}

// await waits for call's result or the caller's own deadline. A caller that
// stops waiting takes its presence with it: once no waiter remains the slot
// is cleared (nobody may join a sweep about to be abandoned) and the sweep
// itself is canceled, so an abandoned inventory query stops hitting the
// engine.
func (c *modelCache) await(call *modelsSweepCall, ctx context.Context) (ModelsResult, error) {
	select {
	case <-call.done:
		return call.res, call.err
	case <-ctx.Done():
		c.mu.Lock()
		call.waiters--
		last := call.waiters == 0
		if last && c.running == call {
			c.running = nil
		}
		c.mu.Unlock()
		if last {
			call.cancel()
		}
		return ModelsResult{}, ctx.Err()
	}
}

// cmdResult reuses a successful read-only CLI result within ttl; each
// distinct (engine, action, port, params) question has its own entry.
func (c *modelCache) cmdResult(engine, action string, port int, params json.RawMessage, ttl time.Duration, run func() (json.RawMessage, error)) (json.RawMessage, error) {
	key := engine + "\x00" + action + "\x00" + strconv.Itoa(port) + "\x00" + string(params)
	if ttl > 0 {
		c.cmdMu.Lock()
		ent, ok := c.cmdData[key]
		c.cmdMu.Unlock()
		if ok && time.Now().Before(ent.expiresAt) {
			return ent.raw, nil
		}
	}
	raw, err := run()
	if err != nil || ttl <= 0 {
		return raw, err
	}
	c.cmdMu.Lock()
	if c.cmdData == nil {
		c.cmdData = make(map[string]cmdCacheEntry)
	}
	c.cmdData[key] = cmdCacheEntry{raw: raw, expiresAt: time.Now().Add(ttl)}
	c.cmdMu.Unlock()
	return raw, nil
}

// invalidate drops the joinable sweep and every cached CLI result. The
// in-flight sweep keeps running (its own waiters still want its answer), but
// its generation stamp no longer matches, so no later caller joins it.
func (c *modelCache) invalidate() {
	c.mu.Lock()
	c.gen++
	c.mu.Unlock()
	c.cmdMu.Lock()
	c.cmdData = nil
	c.cmdMu.Unlock()
}
