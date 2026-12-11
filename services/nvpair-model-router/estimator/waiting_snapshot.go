// SPDX-License-Identifier: Apache-2.0
package estimator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"nvpair-latency-prediction/latency-prediction/waiting"
)

// The observation adapter returns one current queue and predictions for the
// tasks in it. Durations use Go duration units (nanoseconds).
type taskPrediction struct {
	Key                                        waiting.TaskKey
	Prefill, Decode, TPOT, HistoricalRemaining *time.Duration
	ExpectedTokens                             *float64
}

type waitingSnapshot struct {
	HostUUID, Engine string
	K                int
	Running          []waiting.RunningTask
	Queued           []waiting.TaskKey
	Predictions      []taskPrediction
	records          map[waiting.TaskKey]taskPrediction
}

func fetchWaiting(ctx context.Context, host, engine string) (*waitingSnapshot, error) {
	endpoint := os.Getenv("NVPAIR_WAITING_URL")
	if endpoint == "" {
		return nil, waiting.ErrWaitingUnavailable
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("hostUUID", host)
	q.Set("engine", engine)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: queue HTTP %d", waiting.ErrWaitingUnavailable, resp.StatusCode)
	}
	var snapshot waitingSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snapshot); err != nil {
		return nil, err
	}
	return &snapshot, nil
}

func (s *waitingSnapshot) ReadQueue(_ context.Context, host, engine string) (int, []waiting.RunningTask, []waiting.TaskKey, error) {
	if host != s.HostUUID || engine != s.Engine || s.Running == nil || s.Queued == nil {
		return 0, nil, nil, waiting.ErrWaitingUnavailable
	}
	s.records = make(map[waiting.TaskKey]taskPrediction, len(s.Predictions))
	for _, r := range s.Predictions {
		if _, ok := s.records[r.Key]; ok {
			return 0, nil, nil, waiting.ErrWaitingUnavailable
		}
		s.records[r.Key] = r
	}
	return s.K, s.Running, s.Queued, nil
}
func observedDuration(d *time.Duration) (time.Duration, error) {
	if d == nil {
		return 0, waiting.ErrWaitingUnavailable
	}
	return *d, nil
}
func (s *waitingSnapshot) LookupPrefill(_ context.Context, k waiting.TaskKey, _ string) (time.Duration, error) {
	return observedDuration(s.records[k].Prefill)
}
func (s *waitingSnapshot) LookupFullDecode(_ context.Context, k waiting.TaskKey, _ string) (time.Duration, error) {
	return observedDuration(s.records[k].Decode)
}
func (s *waitingSnapshot) LookupHistoricalRemaining(_ context.Context, k waiting.TaskKey, _ string) (time.Duration, error) {
	return observedDuration(s.records[k].HistoricalRemaining)
}
func (s *waitingSnapshot) LookupDecodeProgressEstimate(_ context.Context, k waiting.TaskKey, _ string) (float64, time.Duration, error) {
	r := s.records[k]
	if r.ExpectedTokens == nil || r.TPOT == nil {
		return 0, 0, waiting.ErrWaitingUnavailable
	}
	return *r.ExpectedTokens, *r.TPOT, nil
}
