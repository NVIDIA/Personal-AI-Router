// SPDX-License-Identifier: Apache-2.0
package estimator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"
)

func fetchPrefill(ctx context.Context, request estimateRequest, d deployment) (time.Duration, error) {
	return prefillCall(ctx, request, d, nil)
}

func commitPrefill(ctx context.Context, r estimateRequest, d deployment, duration time.Duration) error {
	_, err := prefillCall(ctx, r, d, &duration)
	return err
}
func prefillCall(ctx context.Context, request estimateRequest, d deployment, commit *time.Duration) (time.Duration, error) {
	endpoint, err := url.Parse(os.Getenv("NVPAIR_PREFILL_URL"))
	if err != nil || endpoint.Scheme != "http" || !net.ParseIP(endpoint.Hostname()).IsLoopback() {
		return 0, fmt.Errorf("NVPAIR_PREFILL_URL requires a loopback HTTP address")
	}
	payload, err := json.Marshal(struct {
		Engine, Model, HostUUID, RunID, ID string
		Preview                            bool
		Nanoseconds                        *time.Duration `json:",omitempty"`
		Request                            json.RawMessage
	}{request.Engine, d.served, d.host, request.RunID, request.ID, d.preview, commit, request.Request})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := prefillClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("prefill HTTP %d", resp.StatusCode)
	}
	var result struct{ Nanoseconds *time.Duration }
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, err
	}
	if result.Nanoseconds == nil || *result.Nanoseconds < 0 {
		return 0, fmt.Errorf("invalid prefill duration")
	}
	return *result.Nanoseconds, nil
}

var prefillClient = &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
