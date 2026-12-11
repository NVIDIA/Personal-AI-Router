// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package estimator

import (
	"fmt"
	"os"

	"go.yaml.in/yaml/v3"
)

// speedRegistry maps a registry model name to how many input tokens the model
// processes per second while prefilling one request.
type speedRegistry map[string]float64

type registryFile struct {
	Models []struct {
		Name  string `yaml:"name"`
		Speed *struct {
			PrefillTPS *float64 `yaml:"prefill_tps"`
		} `yaml:"speed"`
	} `yaml:"models"`
}

// LoadSpeedRegistry reads the prefill speeds from mf_router's model registry,
// the file EnvRegistryPath names. A model without a positive prefill speed is
// left out: its prefill time cannot be estimated.
func LoadSpeedRegistry(path string) (speedRegistry, error) {
	if path == "" {
		return nil, fmt.Errorf("%s is not set", EnvRegistryPath)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", EnvRegistryPath, err)
	}
	var file registryFile
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("%s: %w", EnvRegistryPath, err)
	}
	speeds := make(speedRegistry, len(file.Models))
	for _, model := range file.Models {
		if model.Speed == nil || model.Speed.PrefillTPS == nil || *model.Speed.PrefillTPS <= 0 {
			continue
		}
		if _, duplicate := speeds[model.Name]; duplicate {
			return nil, fmt.Errorf("%s lists model %q twice", path, model.Name)
		}
		speeds[model.Name] = *model.Speed.PrefillTPS
	}
	if len(speeds) == 0 {
		return nil, fmt.Errorf("%s lists no model with a prefill speed", path)
	}
	return speeds, nil
}
