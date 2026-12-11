// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package estimator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	prediction "nvpair-latency-prediction"
	"nvpair-latency-prediction/latency-prediction/loading"
	"nvpair-latency-prediction/latency-prediction/waiting"
)

// inventoryMaxAge is how long a host's loaded-model list stays usable after
// the last discovery snapshot that carried it. A snapshot arrives whenever
// discovery updates a node, so none arriving for this long means the feed of
// node state is not live.
const inventoryMaxAge = 5 * time.Minute

// errInvalidRequest marks a scoring request that lacks an engine or hosts, or
// whose body is neither a chat nor a generate request.
var errInvalidRequest = errors.New("the scoring request needs an engine and hosts, and a chat or generate request body")

// estimateRequest is what the proxy asks: which hosts may serve one request.
type estimateRequest struct {
	RunID   string          `json:"runID"`
	ID      string          `json:"id"`
	Engine  string          `json:"engine"`
	Model   string          `json:"model"`
	Path    string          `json:"path"`
	Request json.RawMessage `json:"request"`
	Hosts   []string        `json:"hosts"`
}

// estimate is one host's prediction for the request. Model is the name the
// host's engine knows the model by: the requested model, or another model the
// host serves.
type estimate struct {
	prediction.RequestEstimates
	Model string `json:"model,omitempty"`
}

// Service scores one request on each host the proxy lists.
type Service struct {
	commitPrefill func(context.Context, estimateRequest, deployment, time.Duration) error
	prefill       func(context.Context, estimateRequest, deployment) (time.Duration, error)
	config        Config
	speeds        speedRegistry
	quality       *qualityClient
	state         *state
	readWaiting   func(context.Context, string, string) (*waitingSnapshot, error)
	loading       *loading.Estimator
}

func newService(config Config, speeds speedRegistry, quality *qualityClient, st *state) (*Service, error) {
	loadingEstimator, err := loading.NewEstimator(&inventorySource{state: st, models: config.Models}, inventoryMaxAge)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(config.Models))
	for _, model := range config.Models {
		path := loadPath(model)
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	for host, settings := range config.Hosts {
		if settings.LoadBytesPerSecond <= 0 {
			continue
		}
		for _, path := range paths {
			if err := loadingEstimator.SetReference(host, path, settings.LoadBytesPerSecond); err != nil {
				return nil, fmt.Errorf("hosts[%q].load_bytes_per_second: %w", host, err)
			}
		}
	}
	return &Service{
		config:        config,
		speeds:        speeds,
		quality:       quality,
		state:         st,
		loading:       loadingEstimator,
		readWaiting:   fetchWaiting,
		prefill:       fetchPrefill,
		commitPrefill: commitPrefill,
	}, nil
}

// deployment is the model one host would serve a request with.
type deployment struct {
	preview bool
	host    string
	// served is the name the host's engine knows the model by.
	served string
	// model is the name the speed table and the quality predictor use.
	model string
	// state is the host as of this request.
	state hostView
}

// estimate predicts the request's quality and latency on each host. A host
// the estimator cannot predict is left out instead of being given a zero, so
// the proxy ranks it behind every host it could predict. The error is set
// when the request cannot be read or the quality predictor did not answer.
func (s *Service) estimate(ctx context.Context, request estimateRequest) (map[string]estimate, error) {
	query, _, ok := requestPrompt(request.Request)
	if !ok || request.Engine == "" || len(request.Hosts) == 0 {
		return nil, errInvalidRequest
	}
	deployments := s.deployments(request.Hosts, request.Engine, request.Model)
	models := make([]string, 0, len(deployments))
	for _, d := range deployments {
		if !slices.Contains(models, d.model) {
			models = append(models, d.model)
		}
	}
	scores, err := s.quality.scores(ctx, query, models)
	if err != nil {
		return nil, fmt.Errorf("predict quality: %w", err)
	}

	best := make(map[string]deployment)
	bestScore := make(map[string]float64)
	estimates := make(map[string]estimate, len(deployments))
	for _, d := range deployments {
		quality, hasQuality := scores[d.model]
		if !hasQuality {
			continue
		}
		prefill, err := s.prefill(ctx, request, d)
		if err != nil {
			slog.Debug("prefill unavailable", "host", d.host, "reason", err)
			continue
		}
		stages, err := s.stages(ctx, d, request.Engine, prefill)
		if err != nil {
			slog.Debug("host cannot be scored", "host", d.host, "reason", err)
			continue
		}
		value := prediction.RequestEstimates{Quality: &quality, Stages: &stages}
		ranking, err := prediction.RankRequest(ctx, []string{d.host}, map[string]prediction.RequestEstimates{d.host: value}, s.config.Lambda)
		if err != nil {
			return nil, err
		}
		score := *ranking[0].Score
		if prev, ok := bestScore[d.host]; ok && (prev > score || (prev == score && best[d.host].served <= d.served)) {
			continue
		}
		bestScore[d.host], best[d.host] = score, d
		estimates[d.host] = estimate{
			RequestEstimates: prediction.RequestEstimates{Quality: &quality, Stages: &stages},
			Model:            d.served,
		}
	}
	for host, d := range best {
		if d.preview {
			if err := s.commitPrefill(ctx, request, d, estimates[host].Stages.Prefill); err != nil {
				delete(estimates, host)
			}
		}
	}
	return estimates, nil
}

// deployments enumerates the models advertised by each eligible engine.
func (s *Service) deployments(hosts []string, engine, requested string) []deployment {
	seen := make(map[string]bool, len(hosts))
	deployments := make([]deployment, 0, len(hosts))
	for _, host := range hosts {
		if seen[host] {
			continue
		}
		seen[host] = true
		view, ok := s.state.view(host, engine)
		if !ok {
			continue
		}
		advertised := view.modelsByEngine[engine]
		if requested != "" {
			for _, name := range advertised {
				if name == requested || (engine == "ollama" && registryName(name) == registryName(requested)) {
					deployments = append(deployments, deployment{host: host, served: name, model: registryName(name), state: view})
					break
				}
			}
			continue
		}
		names := slices.Clone(advertised)
		slices.Sort(names)
		names = slices.Compact(names)
		for _, name := range names {
			if name != "" {
				deployments = append(deployments, deployment{host: host, served: name, model: registryName(name), state: view, preview: len(names) > 1})
			}
		}
	}
	return deployments
}

// stages predicts how long the request waits for other work, loads the model
// and is answered on one host.
func (s *Service) stages(ctx context.Context, d deployment, engine string, prefill time.Duration) (prediction.StageEstimates, error) {
	loaded := d.served
	if engine == "ollama" {
		loaded = loadedName(d.state.loadedByEngine[engine], d.served)
	}
	loadingTime, err := s.loading.EstimateLoading(ctx, d.host, engine, loaded)
	if err != nil {
		return prediction.StageEstimates{}, err
	}
	observation, err := s.readWaiting(ctx, d.host, engine)
	if err != nil {
		return prediction.StageEstimates{}, err
	}
	// An adapter may omit capacity when the deployment supplies a fixed slot count.
	if configured := s.config.Hosts[d.host].Slots; configured > 0 {
		observation.K = configured
	} else if observation.K == 0 {
		observation.K = s.config.DefaultSlots
	}
	admission, _, err := waiting.NewWaiting(observation, observation, observation).EstimateWaiting(ctx, d.host, engine, d.state.workloads)
	if err != nil {
		return prediction.StageEstimates{}, err
	}
	return prediction.StageEstimates{
		AdmissionWait: admission,
		Loading:       loadingTime,
		Prefill:       prefill,
		Decode:        s.config.Decode,
	}, nil
}

// registryName maps the name an engine advertises to the name mf_router's
// registry and weights use. Engines add a tag that the registry leaves out,
// as in qwen3.8-27b:latest.
func registryName(advertised string) string {
	return strings.TrimSuffix(advertised, ":latest")
}

// servedName finds the advertised name of a configured model. It is the
// configured name itself when the host advertises none that matches.
func servedName(advertised []string, model string) string {
	for _, name := range advertised {
		if registryName(name) == model {
			return name
		}
	}
	return model
}

// loadedName returns the entry of a host's loaded list that is the model. It
// is the model's own name when the host has not loaded it. The loaded list and
// the advertised list may spell one model differently, as qwen3:latest and
// qwen3.
func loadedName(loaded []string, model string) string {
	if slices.Contains(loaded, model) {
		return model
	}
	for _, name := range loaded {
		if registryName(name) == registryName(model) {
			return name
		}
	}
	return model
}

// inventorySource answers the loading estimator from the node snapshots.
type inventorySource struct {
	state  *state
	models map[string]modelConfig
}

func (source *inventorySource) Inventory(_ context.Context, host string) (loading.Inventory, error) {
	view, ok := source.state.view(host, "")
	if !ok {
		return loading.Inventory{}, errors.New("host is not in the node snapshot")
	}
	return loading.Inventory{ObservedAt: view.observedAt, LoadedByEngine: view.loadedByEngine}, nil
}

func (source *inventorySource) Deployment(_ context.Context, _, _, model string) (int64, string, error) {
	settings, ok := source.models[model]
	if !ok {
		settings, ok = source.models[registryName(model)]
	}
	if !ok {
		return 0, "", fmt.Errorf("no weight size is configured for model %q", model)
	}
	return settings.WeightBytes, loadPath(settings), nil
}

// loadPath names the storage a model's weights are read from. A setting that
// leaves it empty means the default storage.
func loadPath(model modelConfig) string {
	if model.LoadPath == "" {
		return defaultLoadPath
	}
	return model.LoadPath
}
