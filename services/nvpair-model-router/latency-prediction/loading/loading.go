// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package loading estimates the time to load locally available model weights.
package loading

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"
)

var ErrUnavailable = errors.New("loading estimate unavailable")

// Inventory pairs the engine:models payload with its observation timestamp.
type Inventory struct {
	ObservedAt     time.Time
	LoadedByEngine map[string][]string `json:"loadedByEngine"`
}

// Source supplies immutable inventory and deployment data for local candidates.
// Deployment must identify the actual loading path for this device and model.
type Source interface {
	Inventory(ctx context.Context, hostUUID string) (Inventory, error)
	Deployment(ctx context.Context, hostUUID, engine, model string) (weightBytes int64, path string, err error)
}

type bandwidth struct {
	calibrated float64
	reference  float64
}

type route struct{ host, path string }

type Estimator struct {
	source Source
	maxAge time.Duration
	mu     sync.RWMutex
	rates  map[route]bandwidth
}

func NewEstimator(source Source, maxAge time.Duration) (*Estimator, error) {
	if source == nil || maxAge <= 0 {
		return nil, errors.New("inventory source and positive maximum age required")
	}
	return &Estimator{source: source, maxAge: maxAge, rates: make(map[route]bandwidth)}, nil
}

func (e *Estimator) setRate(host, path string, rate float64, calibrated bool) error {
	if host == "" || path == "" || !(rate > 0) || math.IsInf(rate, 0) {
		return errors.New("device, loading path and finite positive bandwidth required")
	}
	key := route{host, path}
	e.mu.Lock()
	defer e.mu.Unlock()
	b := e.rates[key]
	if calibrated {
		b.calibrated = rate
	} else {
		b.reference = rate
	}
	e.rates[key] = b
	return nil
}

func (e *Estimator) SetReference(host, path string, bytesPerSecond float64) error {
	return e.setRate(host, path, bytesPerSecond, false)
}

// RecordLoad records a confirmed full load. Prefer the engine duration
// (Ollama load_duration is nanoseconds), otherwise use trigger-to-residency time.
func (e *Estimator) RecordLoad(host, path string, weightBytes int64, elapsed time.Duration) error {
	if weightBytes <= 0 || elapsed <= 0 {
		return errors.New("positive full weight size and load duration required")
	}
	return e.setRate(host, path, float64(weightBytes)/elapsed.Seconds(), true)
}

func (e *Estimator) EstimateLoading(ctx context.Context, hostUUID, engine, model string) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if hostUUID == "" || engine == "" || model == "" {
		return 0, fmt.Errorf("%w: missing candidate identity", ErrUnavailable)
	}
	inventory, err := e.source.Inventory(ctx, hostUUID)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, fmt.Errorf("%w: read inventory: %w", ErrUnavailable, err)
	}
	models, ok := inventory.LoadedByEngine[engine]
	age := time.Since(inventory.ObservedAt)
	if !ok || inventory.ObservedAt.IsZero() || age < 0 || age > e.maxAge {
		return 0, fmt.Errorf("%w: missing or stale engine inventory", ErrUnavailable)
	}
	if slices.Contains(models, model) {
		return 0, nil
	}
	size, path, err := e.source.Deployment(ctx, hostUUID, engine, model)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, fmt.Errorf("%w: read deployment: %w", ErrUnavailable, err)
	}
	if size <= 0 || path == "" {
		return 0, fmt.Errorf("%w: missing weight size or loading path", ErrUnavailable)
	}
	e.mu.RLock()
	b := e.rates[route{hostUUID, path}]
	e.mu.RUnlock()
	rate, source := b.calibrated, "calibrated"
	if rate == 0 {
		rate, source = b.reference, "reference"
	}
	if rate == 0 {
		return 0, fmt.Errorf("%w: no bandwidth for device %q path %q", ErrUnavailable, hostUUID, path)
	}
	ns := math.Ceil(float64(size) / rate * float64(time.Second))
	if ns >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("%w: duration exceeds supported range", ErrUnavailable)
	}
	slog.DebugContext(ctx, "estimated full model load", "host", hostUUID, "path", path, "model", model, "bandwidth_source", source)
	return time.Duration(ns), nil
}
