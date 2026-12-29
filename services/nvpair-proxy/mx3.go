// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"net/http"

	"nvpair-shared/engines"
)

// The accelerator facade is a deliberately narrow tensor-inference API, not
// an unrestricted engine endpoint. Apply this admission on both ingress paths.
func (f *facade) allowTypedRoute(w http.ResponseWriter, r *http.Request) bool {
	if f.profile.Name != engines.NameMemryX {
		return true
	}
	method := r.Method
	if method == http.MethodOptions {
		method = r.Header.Get("Access-Control-Request-Method")
	}
	_, routed := f.profile.routeFor(method, r.URL.Path)
	if routed || (method == http.MethodGet && r.URL.Path == "/health") {
		return true
	}
	writeIngressError(w, http.StatusMethodNotAllowed, "unsupported-native-route", "MemryX MX3 exposes only health, catalog and tensor inference")
	return false
}

// Validate the typed envelope before any owner search or workload admission.
// The adapter owns exact tensor shape and compiled DFP validation.
func validMX3InferenceBody(raw []byte) bool {
	var request struct {
		Model     string          `json:"model"`
		Input     json.RawMessage `json:"input"`
		RequestID string          `json:"request_id,omitempty"`
	}
	// Require exactly one JSON object and reject unrelated fields so chat
	// controls or arbitrary runtime arguments cannot enter this facade.
	var keys map[string]json.RawMessage
	if json.Unmarshal(raw, &keys) != nil || keys == nil {
		return false
	}
	for k := range keys {
		if k != "model" && k != "input" && k != "request_id" {
			return false
		}
	}
	if json.Unmarshal(raw, &request) != nil || !engines.IsMX3ModelID(request.Model) {
		return false
	}
	input := bytes.TrimSpace(request.Input)
	if len(input) == 0 || input[0] != '[' {
		return false
	}
	var tensor any
	d := json.NewDecoder(bytes.NewReader(input))
	d.UseNumber()
	if d.Decode(&tensor) != nil {
		return false
	}
	return isNumericTensor(tensor, 0)
}

func isNumericTensor(v any, depth int) bool {
	if depth > 16 {
		return false
	}
	switch x := v.(type) {
	case json.Number:
		_, err := x.Float64()
		return err == nil
	case []any:
		if len(x) == 0 {
			return false
		}
		for _, item := range x {
			if !isNumericTensor(item, depth+1) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
