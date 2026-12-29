// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// controlmodels.go holds fast ec endpoints for remote model load, unload, and delete.
// They mirror the local engine:action mapping in modelops.go and return the
// action result as JSON.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

const (
	modelEvictionTimeout      = 30 * time.Second
	modelEvictionPollInterval = 100 * time.Millisecond
	controlCancelPullPath     = "/v1/models/cancel-pull"
	controlLoadPath           = "/v1/models/load"
	controlUnloadPath         = "/v1/models/unload"
	controlDeletePath         = "/v1/models/delete"
)

func (s *controlServer) handleLoad(w http.ResponseWriter, r *http.Request) {
	s.handleModelAction(w, r, "load")
}

func (s *controlServer) handleCancelPull(w http.ResponseWriter, r *http.Request) {
	s.handleModelAction(w, r, "cancel-pull")
}

func (s *controlServer) handleUnload(w http.ResponseWriter, r *http.Request) {
	s.handleModelAction(w, r, "unload")
}

func (s *controlServer) handleDelete(w http.ResponseWriter, r *http.Request) {
	s.handleModelAction(w, r, "delete")
}

func (s *controlServer) handleModelAction(w http.ResponseWriter, r *http.Request, op string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req modelActionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxControlBody)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if req.Engine == "" {
		http.Error(w, `"engine" is required`, http.StatusBadRequest)
		return
	}
	if req.Model == "" {
		http.Error(w, `"model" is required`, http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	waitForEviction := false
	if op == "unload" {
		switch r.URL.Query().Get("wait") {
		case "", "false":
		case "true":
			waitForEviction = true
		default:
			http.Error(w, "wait must be true or false", http.StatusBadRequest)
			return
		}
	}
	if waitForEviction {
		if req.Engine != "llamacpp" {
			http.Error(w, "waiting for eviction is supported only for llama.cpp", http.StatusBadRequest)
			return
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, modelEvictionTimeout)
		defer cancel()
		if _, err := s.exec.llamaModelUnloaded(ctx, req.Model); err != nil {
			writeEvictionError(w, ctx, err)
			return
		}
	}

	var (
		res json.RawMessage
		err error
	)
	switch op {
	case "cancel-pull":
		err = s.exec.CancelModelPull(r.Context(), req.Engine, req.Model)
	case "load":
		res, err = s.exec.ModelLoad(r.Context(), req.Engine, req.Model)
	case "unload":
		res, err = s.exec.ModelUnload(ctx, req.Engine, req.Model)
	case "delete":
		res, err = s.exec.ModelDelete(r.Context(), req.Engine, req.Model)
	default:
		http.Error(w, "unknown model op", http.StatusInternalServerError)
		return
	}
	if err != nil {
		if waitForEviction && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			http.Error(w, "timed out requesting model eviction", http.StatusGatewayTimeout)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if waitForEviction {
		if err := s.exec.waitForLlamaEviction(ctx, req.Model); err != nil {
			writeEvictionError(w, ctx, err)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if len(res) == 0 {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		return
	}
	_, _ = w.Write(res)
}

func writeEvictionError(w http.ResponseWriter, ctx context.Context, err error) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		http.Error(w, "timed out waiting for model eviction", http.StatusGatewayTimeout)
		return
	}
	http.Error(w, err.Error(), http.StatusBadGateway)
}

func (e *Executor) waitForLlamaEviction(ctx context.Context, model string) error {
	ticker := time.NewTicker(modelEvictionPollInterval)
	defer ticker.Stop()
	for {
		unloaded, err := e.llamaModelUnloaded(ctx, model)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if unloaded {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
