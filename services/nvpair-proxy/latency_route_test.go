// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/schedulerwire"
)

func TestRequestRankingUsesOnlyEligibleHostsAndRequestScore(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in routeEstimateRequest
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Model != "m" || string(in.Request) != `{"prompt":"hello"}` {
			t.Errorf("unexpected scoring request: %+v, %v", in, err)
		}
		_, _ = w.Write([]byte(`{"lambda":1,"estimates":{"a":{"quality":5,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":3000000000}},"b":{"quality":4,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}},"other":{"quality":99}}}`))
	}))
	defer server.Close()
	q := routeEstimateRequest{"", "", "ollama", "m", "/api/generate", json.RawMessage(`{"prompt":"hello"}`), []string{"a", "b", "unknown"}}
	got, err := requestRanking(httptest.NewRequest("POST", "/", nil), server.URL, q)
	if err != nil || len(got) != 3 || got[0].HostUUID != "b" || got[1].HostUUID != "a" || got[2].Score != nil {
		t.Fatalf("ranking = %+v, err = %v", got, err)
	}
}

// stubEstimator stands in for the service that scores a request on each node.
// It answers every scoring request with one fixed status and body, and counts
// the requests so a test can prove the proxy did not consult it.
type stubEstimator struct {
	*httptest.Server
	hits atomic.Int32
}

func newEstimator(t *testing.T, status int, body string) *stubEstimator {
	t.Helper()
	estimator := &stubEstimator{}
	estimator.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		estimator.hits.Add(1)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(estimator.Close)
	return estimator
}

// estimatorProxy returns a proxy holding the given manual nodes that asks the
// estimator to rank each request.
func estimatorProxy(t *testing.T, estimator *stubEstimator, ids ...string) *Proxy {
	t.Helper()
	p := prProxy(t, ids...)
	p.estimatesEndpoint = estimator.URL
	return p
}

// rankedOrder runs the per-request route selection for an inference request and
// returns the resulting node order and the reservation it took.
func rankedOrder(p *Proxy, candidates []candidate) ([]string, reservation) {
	ordered, held := p.soleFacade().selectInferenceRoute(httptest.NewRequest(http.MethodPost, "/api/chat", nil), "qwen3", nil, candidates, "")
	return candidateIDsFrom(ordered), held
}

// Without an estimator address there is nothing to rank a request with, so the
// scheduler's least-loaded node still goes first and takes a reservation.
func TestSelectInferenceRoute_ReservesLeastLoadedNodeWithoutEstimator(t *testing.T) {
	p := prProxy(t, "a", "b", "c")
	// NewProxy reads the estimator address from the environment. Clear it so
	// that an exported NVPAIR_ESTIMATES_URL cannot change which path runs here.
	p.estimatesEndpoint = ""
	applySnapshot(p, schedulerwire.Priority{
		Nodes: []string{"a", "b", "c"},
		Ranks: []schedulerwire.NodeRank{
			{ID: "a", Pending: 5},
			{ID: "b", Pending: 0},
			{ID: "c", Pending: 4},
		},
	})

	order, held := rankedOrder(p, reservationCandidates("a", "b", "c"))

	require.Equal(t, []string{"b", "a", "c"}, order)
	require.Equal(t, "b", held.nodeID)
	require.True(t, held.held)
}

// A failed estimate must not leave a request unrouted. The proxy falls back to
// the scheduler's ordering and reserves a node exactly as it does without an
// estimator.
func TestSelectInferenceRoute_ReservesLeastLoadedNodeWhenEstimatorFails(t *testing.T) {
	// A closed server leaves a loopback port that nothing listens on.
	unreachable := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	unreachable.Close()
	errorStatus := newEstimator(t, http.StatusInternalServerError, `{"error":"boom"}`)
	noLambda := newEstimator(t, http.StatusOK, `{}`)
	noScoredHost := newEstimator(t, http.StatusOK, `{"lambda":1,"estimates":{}}`)

	fallsBack := func(name, endpoint string) {
		t.Run(name, func(t *testing.T) {
			p := prProxy(t, "a", "b")
			p.estimatesEndpoint = endpoint
			applySnapshot(p, schedulerwire.Priority{
				Nodes: []string{"a", "b"},
				Ranks: []schedulerwire.NodeRank{
					{ID: "a", Pending: 5},
					{ID: "b", Pending: 0},
				},
			})

			order, held := rankedOrder(p, reservationCandidates("a", "b"))

			require.Equal(t, []string{"b", "a"}, order)
			require.Equal(t, "b", held.nodeID)
			require.True(t, held.held)
		})
	}

	fallsBack("address is not a loopback IP", "http://192.0.2.1:9/estimates")
	fallsBack("estimator is unreachable", unreachable.URL)
	fallsBack("estimator answers with an error status", errorStatus.URL)
	fallsBack("response omits lambda", noLambda.URL)
	fallsBack("no host can be scored", noScoredHost.URL)
}

// The estimator's ranking is the dispatch order. A host the estimator could not
// score keeps its place in the list, behind every host it did score.
func TestSelectInferenceRoute_OrdersCandidatesByEstimatorScore(t *testing.T) {
	// With lambda 1, c scores 4 - 1 = 3 and a scores 5 - 3 = 2. b has no estimate.
	estimator := newEstimator(t, http.StatusOK, `{"lambda":1,"estimates":{`+
		`"a":{"quality":5,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":3000000000}},`+
		`"c":{"quality":4,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}}}}`)
	p := estimatorProxy(t, estimator, "a", "b", "c")

	order, _ := rankedOrder(p, reservationCandidates("a", "b", "c"))

	require.Equal(t, []string{"c", "a", "b"}, order)
}

// The cooldown outranks the estimator. A node that just stalled is sent last
// even when the estimator scores it highest, the same as under the scheduler's
// ordering.
func TestSelectInferenceRoute_DemotesCoolingNodeTheEstimatorRankedFirst(t *testing.T) {
	estimator := newEstimator(t, http.StatusOK, `{"lambda":1,"estimates":{`+
		`"a":{"quality":5,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}},`+
		`"b":{"quality":1,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}}}}`)
	p := estimatorProxy(t, estimator, "a", "b")
	p.noteNoFirstByte("a", time.Now())

	order, _ := rankedOrder(p, reservationCandidates("a", "b"))

	require.Equal(t, []string{"b", "a"}, order)
}

// The node the estimator ranks first carries a reservation while the request is
// in flight, the same as the least-loaded node does under the scheduler's
// ordering.
func TestSelectInferenceRoute_ReservesHighestScoredNode(t *testing.T) {
	estimator := newEstimator(t, http.StatusOK, `{"lambda":1,"estimates":{`+
		`"a":{"quality":5,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}},`+
		`"b":{"quality":1,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}}}}`)
	p := estimatorProxy(t, estimator, "a", "b")
	flatPriority(p, 1, "a", "b")

	order, held := rankedOrder(p, reservationCandidates("a", "b"))

	require.Equal(t, []string{"a", "b"}, order)
	require.Equal(t, reservation{nodeID: "a", generation: 1, held: true}, held, "reservation taken for the highest-scored node")
}

// The reservation is what a later request sees when it falls back to the
// scheduler's ordering. Both nodes are equally loaded, so that request would go
// to "a" unless the request the estimator sent there is still counted.
func TestSelectInferenceRoute_FallbackRequestPrefersUnreservedNode(t *testing.T) {
	ranking := newEstimator(t, http.StatusOK, `{"lambda":1,"estimates":{`+
		`"a":{"quality":5,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}},`+
		`"b":{"quality":1,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}}}}`)
	p := estimatorProxy(t, ranking, "a", "b")
	flatPriority(p, 1, "a", "b")

	_, held := rankedOrder(p, reservationCandidates("a", "b"))
	require.Equal(t, "a", held.nodeID, "node reserved for the request the estimator ranked")

	// The estimator fails for the next request, which falls back to the
	// scheduler's ordering.
	failing := newEstimator(t, http.StatusInternalServerError, `{"error":"boom"}`)
	p.estimatesEndpoint = failing.URL
	order, fallback := rankedOrder(p, reservationCandidates("a", "b"))

	require.Equal(t, []string{"b", "a"}, order, "order for the request that fell back to the scheduler's ordering")
	require.Equal(t, "b", fallback.nodeID, "node reserved for the request that fell back to the scheduler's ordering")
}

// The reservation belongs to the node the request is sent to first. When the
// cooldown pushes the highest-scored node to the back, the node that takes its
// place is the one reserved.
func TestSelectInferenceRoute_ReservesNodeTriedFirstAfterCoolingDemotion(t *testing.T) {
	estimator := newEstimator(t, http.StatusOK, `{"lambda":1,"estimates":{`+
		`"a":{"quality":5,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}},`+
		`"b":{"quality":1,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}}}}`)
	p := estimatorProxy(t, estimator, "a", "b")
	flatPriority(p, 1, "a", "b")
	p.noteNoFirstByte("a", time.Now())

	order, held := rankedOrder(p, reservationCandidates("a", "b"))

	require.Equal(t, []string{"b", "a"}, order)
	require.Equal(t, "b", held.nodeID, "node reserved while the highest-scored node is cooling")
	require.Equal(t, 0, reservationCount(p, "a"), "reservations on the cooling node")
}

// A reservation is counted against a scheduler list. Without one there is
// nothing to count it against, the same as under the scheduler's ordering.
func TestSelectInferenceRoute_TakesNoReservationWithoutSchedulerList(t *testing.T) {
	estimator := newEstimator(t, http.StatusOK, `{"lambda":1,"estimates":{`+
		`"a":{"quality":5,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}},`+
		`"b":{"quality":1,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}}}}`)
	p := estimatorProxy(t, estimator, "a", "b")

	order, held := rankedOrder(p, reservationCandidates("a", "b"))

	require.Equal(t, []string{"a", "b"}, order)
	require.Equal(t, reservation{}, held, "reservation taken without a scheduler list")
}

// The estimator can only score a request it can see. It receives the engine,
// model, path and body of the request and the nodes that may serve it.
func TestSelectInferenceRoute_SendsRequestAndEligibleHostsToEstimator(t *testing.T) {
	received := make(chan routeEstimateRequest, 1)
	estimator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in routeEstimateRequest
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Errorf("decode the scoring request: %v", err)
		}
		received <- in
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"lambda":1,"estimates":{"b":{"quality":4,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}}}}`)
	}))
	defer estimator.Close()

	p := prProxy(t, "a", "b")
	p.estimatesEndpoint = estimator.URL
	body := []byte(`{"model":"qwen3"}`)

	ordered, _ := p.soleFacade().selectInferenceRoute(httptest.NewRequest(http.MethodPost, "/api/chat", nil), "qwen3", body, reservationCandidates("a", "b"), "")

	select {
	case got := <-received:
		require.Equal(t, routeEstimateRequest{
			RunID: p.runID, Engine: "ollama",
			Model:   "qwen3",
			Path:    "/api/chat",
			Request: json.RawMessage(`{"model":"qwen3"}`),
			Hosts:   []string{"a", "b"},
		}, got)
	case <-time.After(5 * time.Second):
		t.Fatal("the estimator was not sent the request")
	}
	require.Equal(t, []string{"b", "a"}, candidateIDsFrom(ordered))
}

// A manually selected node is the user's explicit choice. It stays first and
// the estimator is not consulted.
func TestSelectInferenceRoute_KeepsManualSelectionWithoutConsultingEstimator(t *testing.T) {
	// The estimator would rank "a" first, which is the order a manual
	// selection of "b" has to override.
	estimator := newEstimator(t, http.StatusOK, `{"lambda":1,"estimates":{`+
		`"a":{"quality":5,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}}}}`)
	p := estimatorProxy(t, estimator, "a", "b")
	p.soleFacade().SetSelected("b")

	order, _ := rankedOrder(p, reservationCandidates("b", "a"))

	require.Equal(t, []string{"b", "a"}, order)
	require.Equal(t, int32(0), estimator.hits.Load(), "estimator requests for a manually selected node")
}

// One eligible node is the only possible route, so ranking cannot change
// anything and the estimator is not asked.
func TestSelectInferenceRoute_ScoresSingleCandidate(t *testing.T) {
	estimator := newEstimator(t, http.StatusOK, `{}`)
	p := estimatorProxy(t, estimator, "a")

	order, _ := rankedOrder(p, reservationCandidates("a"))

	require.Equal(t, []string{"a"}, order)
	require.Equal(t, int32(1), estimator.hits.Load(), "estimator requests for a single candidate")
}

// A request with one eligible node is sent to that node without asking the
// estimator, and the node is reserved for it all the same, as under the
// scheduler's ordering.
func TestSelectInferenceRoute_ReservesSingleCandidate(t *testing.T) {
	estimator := newEstimator(t, http.StatusOK, `{}`)
	p := estimatorProxy(t, estimator, "a")
	flatPriority(p, 1, "a")

	order, held := rankedOrder(p, reservationCandidates("a"))

	require.Equal(t, []string{"a"}, order)
	require.Equal(t, reservation{nodeID: "a", generation: 1, held: true}, held, "reservation taken for the only candidate")
}

// The estimator's choice reaches the dispatch. A request goes to the node it
// scored highest even when the scheduler's list puts another node first.
func TestHandleHTTP_DispatchesToHighestScoredNode(t *testing.T) {
	tc := anyCase(t)
	var otherHits, favouredHits atomic.Int32
	engine := func(hits *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"done":true}`)
		}))
	}
	other := engine(&otherHits)
	favoured := engine(&favouredHits)
	defer favoured.Close()
	defer other.Close()
	estimator := newEstimator(t, http.StatusOK, `{"lambda":1,"estimates":{`+
		`"favoured":{"quality":5,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}},`+
		`"other":{"quality":1,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}}}}`)

	disc := NewDiscovery()
	disc.AddManual(nodeForModel(t, "other", other.URL, tc.advertisedModel))
	disc.AddManual(nodeForModel(t, "favoured", favoured.URL, tc.advertisedModel))
	p := testProxy(tc.profile, disc, tc.profile.FacadePort)
	p.estimatesEndpoint = estimator.URL
	// Left to the scheduler's list alone, the request would go to "other".
	p.SetPriority([]string{"other", "favoured"})

	rec := httptest.NewRecorder()
	p.soleFacade().handleHTTP(rec, tc.inferenceRequest())

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, int32(1), favouredHits.Load(), "requests sent to the highest-scored node")
	require.Equal(t, int32(0), otherHits.Load(), "requests sent to the lower-scored node")
}

// The reservation lasts exactly as long as the request. The highest-scored node
// counts as loaded while it serves the request and stops counting once the
// request has ended, so it is not left looking busy.
func TestHandleHTTP_ReleasesReservationOfHighestScoredNodeWhenRequestEnds(t *testing.T) {
	tc := anyCase(t)
	serving := make(chan struct{})
	proceed := make(chan struct{})
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"done":true}`)
	}))
	favoured := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		serving <- struct{}{}
		<-proceed
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"done":true}`)
	}))
	defer favoured.Close()
	defer other.Close()
	estimator := newEstimator(t, http.StatusOK, `{"lambda":1,"estimates":{`+
		`"favoured":{"quality":5,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}},`+
		`"other":{"quality":1,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000}}}}`)

	disc := NewDiscovery()
	disc.AddManual(nodeForModel(t, "other", other.URL, tc.advertisedModel))
	disc.AddManual(nodeForModel(t, "favoured", favoured.URL, tc.advertisedModel))
	p := testProxy(tc.profile, disc, tc.profile.FacadePort)
	p.estimatesEndpoint = estimator.URL
	p.SetPriority([]string{"other", "favoured"})

	finished := make(chan struct{})
	go func() {
		p.soleFacade().handleHTTP(httptest.NewRecorder(), tc.inferenceRequest())
		close(finished)
	}()

	select {
	case <-serving:
	case <-time.After(5 * time.Second):
		close(proceed)
		t.Fatal("the request never reached the highest-scored node")
	}
	// assert rather than require: the node is still blocked on proceed, and
	// leaving the test here would keep it blocked for good.
	assert.Equal(t, 1, reservationCount(p, "favoured"), "reservations on the highest-scored node while it serves the request")
	close(proceed)
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not finish")
	}
	require.Equal(t, 0, reservationCount(p, "favoured"), "reservations on the highest-scored node after the request ended")
}

// The model in a rewritten request is the one the node serves. Everything else
// in the request is what the client sent.
// recordingEngine is a stand-in engine. It answers every request with status
// and keeps the body of each request it is sent.
type recordingEngine struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []string
}

func newRecordingEngine(t *testing.T, status int) *recordingEngine {
	t.Helper()
	e := &recordingEngine{}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		e.bodies = append(e.bodies, string(body))
		e.mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"done":true}`)
	}))
	t.Cleanup(e.Close)
	return e
}

// received lists the body of every request the engine was sent, in order.
func (e *recordingEngine) received() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.bodies...)
}

// otherModel is a model that no client in these tests requests.
const otherModel = "qwen3.8-27b:latest"

// twoModelProxy returns a proxy whose discovery holds "owner", a node serving
// the model a client requests, and "other", a node serving another model. The
// engines behind them are owner and other. The proxy asks the estimator at
// estimatorURL to score each request.
func twoModelProxy(t *testing.T, owner, other *recordingEngine, estimatorURL string) *Proxy {
	t.Helper()
	tc := anyCase(t)
	disc := NewDiscovery()
	disc.AddManual(nodeForModel(t, "owner", owner.URL, tc.advertisedModel))
	disc.AddManual(nodeForModel(t, "other", other.URL, otherModel))
	p := testProxy(tc.profile, disc, tc.profile.FacadePort)
	p.estimatesEndpoint = estimatorURL
	return p
}

// A score belongs to the model it was computed for. The estimator's view of a
// node can lag behind discovery, so a node that does not advertise the model
// named in its estimate is never asked for that model. It leaves the route when
// it serves other models only. When it also serves the requested model, it
// keeps answering the request as written, behind every usable score.
func TestSelectInferenceRoute_DropsScoreForAModelTheNodeDoesNotServe(t *testing.T) {
	// The estimate for "a" is for gemma-4-26b-a4b:latest, which no node advertises.
	tests := []struct {
		name      string
		aModels   []string
		wantOrder []string
	}{
		{name: "node serves other models only", aModels: []string{otherModel}, wantOrder: []string{"owner"}},
		{name: "node also serves the requested model", aModels: []string{"qwen3:latest"}, wantOrder: []string{"owner", "a"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			estimator := newEstimator(t, http.StatusOK, `{"lambda":1,"estimates":{`+
				`"owner":{"quality":1,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000},"model":"qwen3:latest"},`+
				`"a":{"quality":5,"stages":{"AdmissionWait":0,"Loading":0,"Prefill":0,"Decode":1000000000},"model":"gemma-4-26b-a4b:latest"}}}`)
			a := newRecordingEngine(t, http.StatusOK)
			tc := anyCase(t)
			aNode := nodeFor(t, "a", a.URL)
			aNode.Models = tt.aModels
			owner := newRecordingEngine(t, http.StatusOK)
			disc := NewDiscovery()
			disc.AddManual(nodeForModel(t, "owner", owner.URL, tc.advertisedModel))
			disc.AddManual(aNode)
			p := testProxy(tc.profile, disc, tc.profile.FacadePort)
			p.estimatesEndpoint = estimator.URL
			f := p.soleFacade()
			body := []byte(`{"model":"qwen3"}`)

			ordered, _ := f.selectInferenceRoute(httptest.NewRequest(http.MethodPost, "/api/chat", nil), "qwen3", body, f.resolveCandidates("qwen3"), "")

			require.Equal(t, tt.wantOrder, candidateIDsFrom(ordered), "route order")

		})
	}
}

func TestHandleHTTP_OnlyOwnerReceivesOriginalRequest(t *testing.T) {
	owner := newRecordingEngine(t, http.StatusOK)
	other := newRecordingEngine(t, http.StatusOK)
	estimator := newEstimator(t, http.StatusOK, `{"lambda":0,"estimates":{"other":{"quality":100}}}`)
	p := twoModelProxy(t, owner, other, estimator.URL)
	tc := anyCase(t)

	rec := httptest.NewRecorder()
	p.soleFacade().handleHTTP(rec, tc.inferenceRequest())

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{tc.inferenceBody()}, owner.received(), "requests sent to the node serving the requested model")
	require.Empty(t, other.received(), "requests sent to the node serving another model")
}

func TestAutoModelDispatch(t *testing.T) {
	owner := newRecordingEngine(t, http.StatusOK)
	other := newRecordingEngine(t, http.StatusOK)
	est := newEstimator(t, http.StatusOK, `{"lambda":0,"estimates":{"other":{"quality":5,"model":"qwen3.8-27b:latest"}}}`)
	p := twoModelProxy(t, owner, other, est.URL)
	req := anyCase(t).inferenceRequest()
	var fields map[string]json.RawMessage
	require.NoError(t, json.NewDecoder(req.Body).Decode(&fields))
	delete(fields, "model")
	body, err := json.Marshal(fields)
	require.NoError(t, err)
	req = httptest.NewRequest(http.MethodPost, req.URL.Path, bytes.NewReader(body))
	w := httptest.NewRecorder()
	p.soleFacade().handleHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Empty(t, owner.received())
	require.Len(t, other.received(), 1)
	fields["model"] = json.RawMessage(`"qwen3.8-27b:latest"`)
	expected, err := json.Marshal(fields)
	require.NoError(t, err)
	require.JSONEq(t, string(expected), other.received()[0])
}
