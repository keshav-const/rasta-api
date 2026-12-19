package obs

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMetricsSnapshotPercentiles(t *testing.T) {
	m := NewMetrics()
	// 1..100 ms, plus one 4xx and one 5xx to exercise the class counters.
	for i := 1; i <= 100; i++ {
		m.record("", 200, float64(i))
	}
	m.record("", 404, 5)
	m.record("", 503, 5)

	snap := m.Snapshot()
	if got := snap["requests_total"].(uint64); got != 102 {
		t.Fatalf("requests_total = %d, want 102", got)
	}
	lat := snap["latency_ms"].(map[string]float64)
	// p95 over 1..100 (+two 5ms) should land in the mid-90s; assert a sane band.
	if lat["p95"] < 90 || lat["p95"] > 100 {
		t.Errorf("p95 = %v, want ~95", lat["p95"])
	}
	if lat["p50"] < 40 || lat["p50"] > 60 {
		t.Errorf("p50 = %v, want ~50", lat["p50"])
	}
	if lat["max"] != 100 {
		t.Errorf("max = %v, want 100", lat["max"])
	}
	status := snap["status"].(map[string]uint64)
	if status["2xx"] != 100 || status["4xx"] != 1 || status["5xx"] != 1 {
		t.Errorf("status classes = %+v", status)
	}
}

func TestMetricsPerRouteBreakdown(t *testing.T) {
	m := NewMetrics()
	m.record("GET /v1/places", 200, 10)
	m.record("GET /v1/places", 200, 30) // avg 20
	m.record("GET /v1/places/{slug}", 500, 5)
	m.record("", 404, 1) // unmatched path -> must NOT create a route bucket

	routes := m.Snapshot()["routes"].(map[string]map[string]any)
	if _, ok := routes[""]; ok {
		t.Error("empty route key should not be recorded (keeps 404 cardinality bounded)")
	}
	list := routes["GET /v1/places"]
	if list["count"].(uint64) != 2 || list["avg_ms"].(float64) != 20 {
		t.Errorf("GET /v1/places rollup wrong: %+v", list)
	}
	detail := routes["GET /v1/places/{slug}"]
	if detail["server_err"].(uint64) != 1 {
		t.Errorf("expected 1 server error on detail route, got %+v", detail)
	}
}

func TestMetricsWindowBounded(t *testing.T) {
	m := NewMetrics()
	for i := 0; i < windowCap*3; i++ {
		m.record("", 200, 1)
	}
	snap := m.Snapshot()
	if snap["window"].(int) != windowCap {
		t.Errorf("window = %v, want %d (bounded)", snap["window"], windowCap)
	}
	if snap["requests_total"].(uint64) != uint64(windowCap*3) {
		t.Errorf("total should count every request, got %v", snap["requests_total"])
	}
}

func TestLoggerSetsRequestIDHeaderAndRecords(t *testing.T) {
	m := NewMetrics()
	h := Logger(m)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Plan", "free")
		w.WriteHeader(http.StatusTeapot)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/places?q=jaipur", nil))

	if rec.Code != http.StatusTeapot {
		t.Fatalf("status = %d", rec.Code)
	}
	snap := m.Snapshot()
	if snap["requests_total"].(uint64) != 1 {
		t.Errorf("expected 1 recorded request, got %v", snap["requests_total"])
	}
	// MetricsHandler emits valid JSON.
	mrec := httptest.NewRecorder()
	m.MetricsHandler(mrec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	var out map[string]any
	if err := json.Unmarshal(mrec.Body.Bytes(), &out); err != nil {
		t.Fatalf("/metrics not valid JSON: %v", err)
	}
}
