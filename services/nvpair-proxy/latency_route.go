// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"

	"time"

	prediction "nvpair-latency-prediction"
)

type routeEstimateRequest struct {
	RunID   string          `json:"runID,omitempty"`
	ID      string          `json:"id,omitempty"`
	Engine  string          `json:"engine"`
	Model   string          `json:"model"`
	Path    string          `json:"path"`
	Request json.RawMessage `json:"request"`
	Hosts   []string        `json:"hosts"`
}

// routeEstimate is one host's estimate as the estimator reports it.
type routeEstimate struct {
	prediction.RequestEstimates
	// Model is the name the host's engine knows the scored model by. It is
	// absent when that is the requested model.
	Model string `json:"model,omitempty"`
}

type routeEstimateResponse struct {
	Lambda    *float64                 `json:"lambda"`
	Estimates map[string]routeEstimate `json:"estimates"`
}

// scoredHost is one host's entry in a request ranking, with the model its
// score is for.
type scoredHost struct {
	prediction.NodeEstimate
	model string
}

var estimateClient = &http.Client{
	Timeout:       2 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// selectInferenceRoute ranks only owners of the requested model.
func (f *facade) selectInferenceRoute(r *http.Request, model string, body []byte, candidates []candidate, id string) ([]candidate, reservation) {
	p := f.host
	if p.estimatesEndpoint == "" || len(candidates) == 0 {
		return p.reserveCandidate(f, candidates)
	}
	for _, c := range candidates {
		if c.id == f.SelectedID() {
			return candidates, reservation{}
		}
	}
	hosts := make([]string, len(candidates))
	byID := make(map[string]candidate, len(candidates))
	for i, c := range candidates {
		hosts[i], byID[c.id] = c.id, c
	}
	query := routeEstimateRequest{Engine: f.profile.Name, Model: model, Path: r.URL.Path, Request: body, Hosts: hosts, ID: id, RunID: p.runID}
	ranking, err := requestRanking(r, p.estimatesEndpoint, query)
	if err != nil || len(ranking) == 0 || ranking[0].Score == nil {
		slog.Debug("request score unavailable; retaining existing route policy", "engine", f.profile.Name, "error", err)
		return p.reserveCandidate(f, candidates)
	}
	// The ranking lists every scored host before the hosts it could not score.
	ordered := make([]candidate, 0, len(ranking))
	// An owner of the requested model whose score is for a model it does not
	// serve still answers the request as written, behind every usable score.
	behind := make([]candidate, 0, len(candidates))
	for _, entry := range ranking {
		c, ok := byID[entry.HostUUID]
		if !ok {
			continue
		}
		if entry.Score == nil || (entry.model != "" && f.profile.normalizeModel(entry.model) != f.profile.normalizeModel(model)) {
			behind = append(behind, c)
			continue
		}
		ordered = append(ordered, c)
	}
	if len(ordered) == 0 {
		return p.reserveCandidate(f, candidates)
	}
	ordered = append(ordered, behind...)
	ordered = demoteCooling(ordered, p.coolingSet(time.Now()))
	return ordered, p.reserveNode(ordered[0].id)
}

// reserveNode counts a dispatch on a node chosen outside reserveCandidate, so
// the scheduler's ordering sees its load. No scheduler list, no reservation.
func (p *Proxy) reserveNode(nodeID string) reservation {
	p.priorityMu.Lock()
	defer p.priorityMu.Unlock()
	if len(p.priority) == 0 {
		return reservation{}
	}
	if p.priorityReservations == nil {
		p.priorityReservations = make(map[string]int)
	}
	p.priorityReservations[nodeID]++
	return reservation{
		nodeID:     nodeID,
		generation: p.appliedPriorityGeneration,
		held:       true,
	}
}

func requestRanking(r *http.Request, endpoint string, query routeEstimateRequest) ([]scoredHost, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() {
		return nil, fmt.Errorf("estimates endpoint requires an HTTP loopback IP address")
	}
	payload, err := json.Marshal(query)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := estimateClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("estimates HTTP status %d", resp.StatusCode)
	}
	var data routeEstimateResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}
	if data.Lambda == nil {
		return nil, fmt.Errorf("estimates missing lambda")
	}
	estimates := make(map[string]prediction.RequestEstimates, len(data.Estimates))
	for host, estimate := range data.Estimates {
		estimates[host] = estimate.RequestEstimates
	}
	ranking, err := prediction.RankRequest(r.Context(), query.Hosts, estimates, *data.Lambda)
	if err != nil {
		return nil, err
	}
	scored := make([]scoredHost, len(ranking))
	for i, entry := range ranking {
		scored[i] = scoredHost{NodeEstimate: entry, model: data.Estimates[entry.HostUUID].Model}
	}
	return scored, nil
}

// autoModelRoute binds the request to the winning model for its entire life,
// including later retry rounds. The estimator supplies one deployment per host.
func (f *facade) autoModelRoute(r *http.Request, body []byte, candidates []candidate, id string) (string, []byte, []candidate, reservation, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return "", nil, nil, reservation{}, fmt.Errorf("automatic model selection requires a JSON object")
	}
	if raw, present := fields["model"]; present && string(raw) != "null" && string(raw) != `""` {
		return "", nil, nil, reservation{}, fmt.Errorf("model must be a string")
	}
	p := f.host
	hostIDs := make([]string, 0, len(candidates))
	eligible := make(map[string]candidate)
	pin := f.SelectedID()
	for _, c := range candidates {
		if len(c.advertisedModels) == 0 || (pin != "" && pin != c.id) {
			continue
		}
		hostIDs = append(hostIDs, c.id)
		eligible[c.id] = c
	}
	if len(hostIDs) == 0 {
		return "", nil, nil, reservation{}, fmt.Errorf("no eligible model deployment")
	}
	query := routeEstimateRequest{Engine: f.profile.Name, Path: r.URL.Path, Request: body, Hosts: hostIDs, ID: id, RunID: p.runID}
	ranking, err := requestRanking(r, p.estimatesEndpoint, query)
	if err != nil {
		return "", nil, nil, reservation{}, fmt.Errorf("model scoring service unavailable")
	}
	var scored []candidate
	models := make(map[string]string)
	for _, entry := range ranking {
		c, ok := eligible[entry.HostUUID]
		if ok && entry.Score != nil && entry.model != "" && advertisesModel(f.profile, c.advertisedModels, entry.model) {
			scored = append(scored, c)
			models[c.id] = entry.model
		}
	}
	if len(scored) == 0 {
		return "", nil, nil, reservation{}, fmt.Errorf("no eligible deployment has a model score")
	}
	scored = demoteCooling(scored, p.coolingSet(time.Now()))
	winner := scored[0]
	model := models[winner.id]
	owners := []candidate{winner}
	for _, c := range scored[1:] {
		if f.profile.normalizeModel(models[c.id]) == f.profile.normalizeModel(model) {
			owners = append(owners, c)
		}
	}
	fields["model"], _ = json.Marshal(model)
	rewritten, err := json.Marshal(fields)
	if err != nil {
		return "", nil, nil, reservation{}, err
	}
	return model, rewritten, owners, p.reserveNode(winner.id), nil
}
