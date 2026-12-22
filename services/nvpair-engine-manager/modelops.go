// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
)

// modelActionRequest is the shared body for ec model load/unload/delete endpoints.
type modelActionRequest struct {
	Engine string `json:"engine"`
	Model  string `json:"model"`
}

// ModelLoad warms a model into engine memory using each engine's manifest action.
func (e *Executor) ModelLoad(ctx context.Context, engine, model string) (json.RawMessage, error) {
	action, params, err := modelActionWire(engine, "load", model)
	if err != nil {
		return nil, err
	}
	return e.Action(ctx, engine, action, params)
}

// ModelUnload frees a model from engine memory.
func (e *Executor) ModelUnload(ctx context.Context, engine, model string) (json.RawMessage, error) {
	action, params, err := modelActionWire(engine, "unload", model)
	if err != nil {
		return nil, err
	}
	return e.Action(ctx, engine, action, params)
}

// ModelDelete removes a downloaded model from disk when the manifest exposes it.
func (e *Executor) ModelDelete(ctx context.Context, engine, model string) (json.RawMessage, error) {
	action, params, err := modelActionWire(engine, "delete", model)
	if err != nil {
		return nil, err
	}
	return e.Action(ctx, engine, action, params)
}

func modelActionWire(engine, op, model string) (string, json.RawMessage, error) {
	if model == "" {
		return "", nil, fmt.Errorf("model is required")
	}
	switch op {
	case "load":
		switch engine {
		case "ollama":
			return marshalModelAction("run_model", map[string]any{"model": model, "stream": false})
		default:
			return marshalModelAction("load_model", map[string]string{"model": model})
		}
	case "unload":
		switch engine {
		case "ollama":
			return marshalModelAction("unload_model", map[string]any{"model": model, "keep_alive": 0})
		default:
			return marshalModelAction("unload_model", map[string]string{"model": model})
		}
	case "delete":
		switch engine {
		case "ollama":
			return marshalModelAction("delete_model", map[string]string{"name": model})
		default:
			return marshalModelAction("delete_model", map[string]string{"model": model})
		}
	default:
		return "", nil, fmt.Errorf("unknown model op %q", op)
	}
}

func marshalModelAction(action string, params any) (string, json.RawMessage, error) {
	b, err := json.Marshal(params)
	if err != nil {
		return "", nil, err
	}
	return action, b, nil
}

// llamaModelUnloaded requires an explicit terminal state from the router. A
// model missing from the loaded inventory could still be starting or stopping.
func (e *Executor) llamaModelUnloaded(ctx context.Context, model string) (bool, error) {
	data, err := e.Action(ctx, "llamacpp", "list_models", nil)
	if err != nil {
		return false, err
	}
	var inventory struct {
		Data []struct {
			ID     string `json:"id"`
			Status struct {
				Value string `json:"value"`
			} `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &inventory); err != nil {
		return false, fmt.Errorf("decode llama.cpp model status: %w", err)
	}
	for _, item := range inventory.Data {
		if item.ID != model {
			continue
		}
		switch item.Status.Value {
		case "unloaded", "downloaded":
			return true, nil
		case "loaded", "loading", "sleeping":
			return false, nil
		default:
			return false, fmt.Errorf("llama.cpp did not report a usable status for model %q", model)
		}
	}
	return false, fmt.Errorf("llama.cpp did not report model %q", model)
}
