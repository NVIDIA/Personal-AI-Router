// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package estimator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"strings"
	"time"
)

// The broker starts the estimator and the proxies with its own environment, so
// the first variable below configures both ends of the scoring connection.
const (
	// EnvListenAddress is the address the estimator serves on. The proxy reads
	// the same variable as the address it sends scoring requests to.
	EnvListenAddress = "NVPAIR_ESTIMATES_URL"
	// EnvQualityURL is where mf_router answers POST /v1/quality.
	EnvQualityURL = "NVPAIR_ESTIMATOR_MF_ROUTER_URL"
	// EnvRegistryPath is mf_router's models YAML, the source of prefill speed.
	EnvRegistryPath = "NVPAIR_ESTIMATOR_MODEL_REGISTRY"
	// EnvConfigPath is an optional JSON file holding the settings in configFile.
	EnvConfigPath = "NVPAIR_ESTIMATOR_CONFIG"

	defaultListenAddress = "127.0.0.1:8261"
	defaultQualityURL    = "http://127.0.0.1:8200"
	defaultLambda        = 0.1
	defaultLoadPath      = "default"
)

// hostConfig overrides what discovery reports for one host. Keys are host
// UUIDs, the values the proxy lists as hosts.
type hostConfig struct {
	// Model is the registry name of the model the host serves. It is required
	// when the host advertises more than one model.
	Model string `json:"model"`
	// Slots is how many requests the host's engine runs at the same time.
	// Zero leaves the estimator's default in place.
	Slots int `json:"slots"`
	// LoadBytesPerSecond is how fast the host reads model weights while
	// loading them.
	LoadBytesPerSecond float64 `json:"load_bytes_per_second"`
}

// modelConfig describes the weights of one model for the loading estimate.
// Keys are registry model names.
type modelConfig struct {
	WeightBytes int64 `json:"weight_bytes"`
	// LoadPath names the storage a load reads from. A host's loading speed
	// applies to every path. It defaults to "default".
	LoadPath string `json:"load_path"`
}

type configFile struct {
	Lambda        *float64               `json:"lambda"`
	DecodeSeconds *float64               `json:"decode_seconds"`
	DefaultSlots  *int                   `json:"default_slots"`
	Hosts         map[string]hostConfig  `json:"hosts"`
	Models        map[string]modelConfig `json:"models"`
}

// Config holds the estimator's settings.
type Config struct {
	// ListenAddress is the loopback host:port the estimator serves on.
	ListenAddress string
	// QualityURL is mf_router's base URL.
	QualityURL string
	// Lambda converts seconds into quality points: score = quality - lambda * seconds.
	Lambda float64
	// Decode is how long one response is assumed to take to generate.
	Decode time.Duration
	// DefaultSlots is the slot count of a host without its own setting.
	DefaultSlots int
	Hosts        map[string]hostConfig
	Models       map[string]modelConfig
}

// LoadConfig reads the estimator's settings from the environment and from the
// optional JSON file EnvConfigPath names.
func LoadConfig(getenv func(string) string) (Config, error) {
	config := Config{
		ListenAddress: defaultListenAddress,
		QualityURL:    defaultQualityURL,
		Lambda:        defaultLambda,
		Decode:        2 * time.Second,
		DefaultSlots:  1,
		Hosts:         map[string]hostConfig{},
		Models:        map[string]modelConfig{},
	}
	if raw := getenv(EnvListenAddress); raw != "" {
		address, err := listenAddress(raw)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", EnvListenAddress, err)
		}
		config.ListenAddress = address
	}
	if raw := getenv(EnvQualityURL); raw != "" {
		base, err := httpURL(raw)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", EnvQualityURL, err)
		}
		config.QualityURL = base
	}
	if path := getenv(EnvConfigPath); path != "" {
		if err := config.readFile(path); err != nil {
			return Config{}, err
		}
	}
	if err := config.validate(); err != nil {
		return Config{}, err
	}
	return config, nil
}

func (c *Config) readFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("%s: %w", EnvConfigPath, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	// A misspelled key would silently leave a setting at its default.
	decoder.DisallowUnknownFields()
	var file configFile
	if err := decoder.Decode(&file); err != nil {
		return fmt.Errorf("%s: %w", EnvConfigPath, err)
	}
	if file.Lambda != nil {
		c.Lambda = *file.Lambda
	}
	if file.DecodeSeconds != nil {
		seconds := *file.DecodeSeconds
		if !(seconds > 0) || math.IsInf(seconds, 0) {
			return fmt.Errorf("%s: decode_seconds must be a finite number greater than zero", EnvConfigPath)
		}
		c.Decode = time.Duration(seconds * float64(time.Second))
	}
	if file.DefaultSlots != nil {
		c.DefaultSlots = *file.DefaultSlots
	}
	for host, settings := range file.Hosts {
		c.Hosts[host] = settings
	}
	for name, settings := range file.Models {
		c.Models[name] = settings
	}
	return nil
}

// listenAddress checks that an address is an HTTP URL on this machine and
// returns its host and port. Scoring requests carry what users send to the
// model, so the estimator must not listen where other machines can reach it.
func listenAddress(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if parsed.Scheme != "http" {
		return "", fmt.Errorf("%q is not an HTTP address", raw)
	}
	host := parsed.Hostname()
	if strings.EqualFold(host, "localhost") {
		host = "127.0.0.1"
	}
	if ip := net.ParseIP(host); host == "" || ip == nil || !ip.IsLoopback() {
		return "", fmt.Errorf("%q is not a loopback address such as http://127.0.0.1:8261", raw)
	}
	_, port, err := net.SplitHostPort(parsed.Host)
	if err != nil || port == "" {
		return "", fmt.Errorf("%q has no port", raw)
	}
	return net.JoinHostPort(host, port), nil
}

func (c Config) validate() error {
	switch {
	case math.IsNaN(c.Lambda) || math.IsInf(c.Lambda, 0) || c.Lambda < 0:
		return fmt.Errorf("lambda must be a finite number that is not negative")
	case c.Decode <= 0:
		return fmt.Errorf("decode_seconds must be greater than zero")
	case c.DefaultSlots < 1:
		return fmt.Errorf("default_slots must be at least 1")
	}
	for host, config := range c.Hosts {
		switch {
		case host == "":
			return fmt.Errorf("hosts contains an empty host")
		case config.Slots < 0:
			return fmt.Errorf("hosts[%q].slots must not be negative", host)
		case config.LoadBytesPerSecond < 0 || math.IsNaN(config.LoadBytesPerSecond) || math.IsInf(config.LoadBytesPerSecond, 0):
			return fmt.Errorf("hosts[%q].load_bytes_per_second must be a number that is not negative", host)
		}
	}
	for name, model := range c.Models {
		if name == "" || model.WeightBytes <= 0 {
			return fmt.Errorf("models[%q].weight_bytes must be greater than zero", name)
		}
	}
	return nil
}
