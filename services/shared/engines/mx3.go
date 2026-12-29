// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package engines

import (
	"encoding/json"
	"strings"
)

const (
	MX3InferencePath     = "/v1/mx3/infer"
	NativeTensorWorkload = "native-tensor"
)

// IsMX3ModelID identifies the accelerator catalog namespace, never a chat model.
func IsMX3ModelID(id string) bool {
	name, ok := strings.CutPrefix(id, "mx3:")
	return ok && name != "" && strings.TrimSpace(name) == name
}

// MX3ReadyModelID rejects unready, malformed, and non-MX3 inventory rows.
func MX3ReadyModelID(raw json.RawMessage) string {
	var row struct {
		ID    string `json:"id"`
		Ready bool   `json:"hardware_ready"`
	}
	if json.Unmarshal(raw, &row) != nil || !row.Ready || !IsMX3ModelID(row.ID) {
		return ""
	}
	return row.ID
}

// MX3ReadyModelIDs distinguishes an invalid catalog from an authoritative empty one.
func MX3ReadyModelIDs(raw json.RawMessage) ([]string, bool) {
	var catalog struct {
		Data *[]json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &catalog) != nil || catalog.Data == nil {
		return nil, false
	}
	models := make([]string, 0, len(*catalog.Data))
	for _, row := range *catalog.Data {
		if id := MX3ReadyModelID(row); id != "" {
			models = append(models, id)
		}
	}
	return models, true
}
