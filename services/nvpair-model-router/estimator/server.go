// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package estimator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"nvpair-shared/noderec"
	"nvpair-shared/schedulerwire"
)

// maxScoringRequest bounds one scoring request. It carries the inference
// request body.
const maxScoringRequest = 16 << 20

type estimateResponse struct {
	Lambda    float64             `json:"lambda"`
	Estimates map[string]estimate `json:"estimates"`
}

type statusResponse struct {
	QualityURL    string       `json:"qualityUrl"`
	QualityReady  bool         `json:"qualityReady"`
	Lambda        float64      `json:"lambda"`
	DecodeSeconds float64      `json:"decodeSeconds"`
	Hosts         []hostStatus `json:"hosts"`
}

// Server holds the estimator's running state: the scoring endpoint the proxy
// calls and the node and workload records the broker sends.
type Server struct {
	config  Config
	service *Service
	state   *state
	quality *qualityClient
}

func NewServer(config Config, speeds speedRegistry) (*Server, error) {
	st := newState()
	quality := newQualityClient(config.QualityURL)
	service, err := newService(config, speeds, quality, st)
	if err != nil {
		return nil, err
	}
	return &Server{config: config, service: service, state: st, quality: quality}, nil
}

// KeepWarm loads the quality predictor's encoder before the first request
// needs it. It returns when ctx ends.
func (s *Server) KeepWarm(ctx context.Context) {
	s.quality.keepWarm(ctx)
}

// Handler serves the scoring endpoint on every path, because the proxy posts
// to the address in NVPAIR_ESTIMATES_URL as it is written. GET /status reports
// whether the quality predictor has answered and which hosts the broker has
// sent.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			s.handleEstimate(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/status":
			writeJSON(w, http.StatusOK, statusResponse{
				QualityURL:    s.config.QualityURL,
				QualityReady:  s.quality.ready(),
				Lambda:        s.config.Lambda,
				DecodeSeconds: s.config.Decode.Seconds(),
				Hosts:         s.state.status(time.Now()),
			})
		default:
			http.NotFound(w, r)
		}
	})
}

func (s *Server) handleEstimate(w http.ResponseWriter, r *http.Request) {
	var request estimateRequest
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxScoringRequest)).Decode(&request)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "the scoring request is larger than 16 MB")
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, "the scoring request is not valid JSON")
		return
	}

	estimates, err := s.service.estimate(r.Context(), request)
	switch {
	case errors.Is(err, errInvalidRequest):
		writeError(w, http.StatusBadRequest, err.Error())
	case err != nil:
		if r.Context().Err() == nil {
			slog.Warn("request cannot be scored", "engine", request.Engine, "hosts", len(request.Hosts), "reason", err)
		}
		writeError(w, http.StatusServiceUnavailable, "the request cannot be scored right now")
	default:
		writeJSON(w, http.StatusOK, estimateResponse{Lambda: s.config.Lambda, Estimates: estimates})
	}
}

// ApplyNotification updates the estimator's records with one notification from
// the broker. A notification that carries no state the estimator reads is
// ignored.
func (s *Server) ApplyNotification(method string, params json.RawMessage) error {
	now := time.Now()
	switch method {
	case "discovery:nodes-changed":
		var nodes []availableNode
		if err := json.Unmarshal(params, &nodes); err != nil {
			return fmt.Errorf("read %s: %w", method, err)
		}
		s.state.applyNodes(nodes, now)
	case schedulerwire.MethodTelemetry:
		var telemetry noderec.NodeTelemetry
		if err := json.Unmarshal(params, &telemetry); err != nil {
			return fmt.Errorf("read %s: %w", method, err)
		}
		s.state.applyTelemetry(telemetry, now)
	case "workloads:upsert":
		var payload struct {
			WorkloadInfo workloadInfo `json:"workloadInfo"`
		}
		if err := json.Unmarshal(params, &payload); err != nil {
			return fmt.Errorf("read %s: %w", method, err)
		}
		s.state.upsertWorkload(payload.WorkloadInfo, now)
	case "workloads:remove":
		var payload struct {
			WorkloadID     string `json:"workloadId"`
			OriginatedFrom string `json:"originatedFrom"`
		}
		if err := json.Unmarshal(params, &payload); err != nil {
			return fmt.Errorf("read %s: %w", method, err)
		}
		s.state.removeWorkload(payload.WorkloadID, payload.OriginatedFrom)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Debug("write HTTP response failed", "error", err)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, struct {
		Error string `json:"error"`
	}{message})
}
