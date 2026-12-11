// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package estimator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// qualityTimeout leaves room inside the two seconds the proxy allows a
	// scoring request.
	qualityTimeout = 1500 * time.Millisecond
	// warmTimeout covers loading mf_router's encoder.
	warmTimeout = 30 * time.Second
	// warmIdle is how long after its last answer mf_router may be assumed to
	// be warm. The encoder is loaded on first use and stays loaded, but a
	// restarted mf_router starts cold again.
	warmIdle = time.Minute
	warmTick = 15 * time.Second
	// warmRetry is how soon mf_router is asked again while it has not answered
	// once, which is how it is started.
	warmRetry = time.Second
	// warmQuery only makes mf_router load its encoder. It is not a user's
	// request, so the warm-up never carries request content.
	warmQuery = "warm-up"
)

type qualityRequest struct {
	Queries    []string `json:"queries"`
	Candidates []string `json:"candidates"`
	OnUnknown  string   `json:"on_unknown"`
}

type qualityResponse struct {
	Models []string    `json:"models"`
	Scores [][]float64 `json:"scores"`
}

// qualityClient asks mf_router for the predicted quality of one query on each
// of a set of models.
type qualityClient struct {
	baseURL string
	client  *http.Client
	warmer  *http.Client
	// lastAnswered is when mf_router last answered this process, in
	// nanoseconds since the epoch. It stays zero until the first answer.
	lastAnswered atomic.Int64
}

func newQualityClient(baseURL string) *qualityClient {
	return &qualityClient{
		baseURL: baseURL,
		client:  &http.Client{Timeout: qualityTimeout},
		warmer:  &http.Client{Timeout: warmTimeout},
	}
}

func (c *qualityClient) lastAnsweredAt() time.Time {
	return time.Unix(0, c.lastAnswered.Load())
}

// ready reports whether mf_router has answered since this process started.
func (c *qualityClient) ready() bool {
	return c.lastAnswered.Load() != 0
}

// scores returns the quality of one query on each model. A model the predictor
// was not trained on is left out of the result.
func (c *qualityClient) scores(ctx context.Context, query string, models []string) (map[string]float64, error) {
	scores := make(map[string]float64, len(models))
	if len(models) == 0 {
		return scores, nil
	}
	payload, err := json.Marshal(qualityRequest{Queries: []string{query}, Candidates: models, OnUnknown: "skip"})
	if err != nil {
		return nil, err
	}
	var response qualityResponse
	if err := c.post(ctx, c.client, payload, &response); err != nil {
		return nil, err
	}
	if len(response.Scores) != 1 || len(response.Scores[0]) != len(response.Models) {
		return nil, fmt.Errorf("mf_router returned %d score rows for %d models", len(response.Scores), len(response.Models))
	}
	for i, model := range response.Models {
		value := response.Scores[0][i]
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, fmt.Errorf("mf_router returned a quality that is not a number for model %q", model)
		}
		scores[model] = value
	}
	c.lastAnswered.Store(time.Now().UnixNano())
	return scores, nil
}

func (c *qualityClient) post(ctx context.Context, client *http.Client, payload []byte, out any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/quality", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("mf_router answered with HTTP %d", response.StatusCode)
	}
	if err := json.NewDecoder(response.Body).Decode(out); err != nil {
		return fmt.Errorf("read mf_router's answer: %w", err)
	}
	return nil
}

// warm makes mf_router load its encoder. It asks for the quality of a fixed
// word on every model, so no request text leaves the process.
func (c *qualityClient) warm(ctx context.Context) error {
	payload, err := json.Marshal(qualityRequest{Queries: []string{warmQuery}})
	if err != nil {
		return err
	}
	if err := c.post(ctx, c.warmer, payload, &qualityResponse{}); err != nil {
		return err
	}
	c.lastAnswered.Store(time.Now().UnixNano())
	return nil
}

// keepWarm loads mf_router's encoder before a request needs it, and loads it
// again after mf_router has been idle or restarted. Loading takes far longer
// than the proxy waits for a score, so a request that arrives first goes
// unscored.
func (c *qualityClient) keepWarm(ctx context.Context) {
	announced := false
	for {
		if !c.ready() || time.Since(c.lastAnsweredAt()) >= warmIdle {
			warmCtx, cancel := context.WithTimeout(ctx, warmTimeout)
			err := c.warm(warmCtx)
			cancel()
			switch {
			case err != nil:
				if ctx.Err() == nil {
					slog.Debug("mf_router warm-up failed", "error", err)
				}
			case !announced:
				announced = true
				slog.Info("quality predictor is ready", "url", c.baseURL)
			}
		}
		// Until mf_router has answered once it may still be starting, so it
		// is asked again soon rather than after the usual interval.
		wait := warmTick
		if !c.ready() {
			wait = warmRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// httpURL validates a base URL and returns it without a trailing slash.
func httpURL(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if parsed.Scheme != "http" || parsed.Host == "" {
		return "", fmt.Errorf("%q is not an HTTP address with a host", raw)
	}
	return strings.TrimRight(raw, "/"), nil
}
