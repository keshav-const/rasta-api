// Package obs is the API's observability layer (audit 3.6): structured JSON request
// logs with request IDs + latency, and an in-process latency recorder exposed at
// /metrics (count, p50/p95/p99, status-class breakdown). No external APM dependency —
// logs go to stdout as JSON (Render/most log pipelines parse that), and /metrics is a
// cheap always-on snapshot that needs no Prometheus server.
package obs

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/go-chi/chi/v5/middleware"
)

// Log is the process-wide structured logger. JSON lines on stdout.
var Log = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

// Metrics is a lock-guarded, fixed-memory latency + status recorder. It keeps a rolling
// window of recent request durations (for percentiles) plus cumulative counters, so a
// /metrics scrape is O(window log window) and allocation-free between requests.
type Metrics struct {
	mu      sync.Mutex
	window  []float64 // recent durations in ms, ring buffer
	size    int       // number of valid entries in the ring
	next    int       // write cursor
	total   uint64    // cumulative request count (all time)
	byClass map[int]uint64
	maxMS   float64
	sumMS   float64
}

const windowCap = 4096

// NewMetrics builds a recorder with a bounded percentile window.
func NewMetrics() *Metrics {
	return &Metrics{window: make([]float64, windowCap), byClass: map[int]uint64{}}
}

func (m *Metrics) record(status int, ms float64) {
	m.mu.Lock()
	m.window[m.next] = ms
	m.next = (m.next + 1) % windowCap
	if m.size < windowCap {
		m.size++
	}
	m.total++
	m.sumMS += ms
	if ms > m.maxMS {
		m.maxMS = ms
	}
	m.byClass[status/100]++
	m.mu.Unlock()
}

func pct(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(p * float64(len(sorted)-1))
	return sorted[i]
}

// Snapshot returns a JSON-friendly summary of current latency + counts.
func (m *Metrics) Snapshot() map[string]any {
	m.mu.Lock()
	sample := make([]float64, m.size)
	copy(sample, m.window[:m.size])
	total := m.total
	maxMS := m.maxMS
	byClass := map[string]uint64{}
	for cls, n := range m.byClass {
		switch cls {
		case 2:
			byClass["2xx"] = n
		case 3:
			byClass["3xx"] = n
		case 4:
			byClass["4xx"] = n
		case 5:
			byClass["5xx"] = n
		}
	}
	m.mu.Unlock()

	sort.Float64s(sample)
	round := func(f float64) float64 { return float64(int(f*100)) / 100 }
	return map[string]any{
		"requests_total": total,
		"window":         len(sample),
		"latency_ms": map[string]float64{
			"p50": round(pct(sample, 0.50)),
			"p95": round(pct(sample, 0.95)),
			"p99": round(pct(sample, 0.99)),
			"max": round(maxMS),
		},
		"status": byClass,
	}
}

// MetricsHandler serves the snapshot as JSON at /metrics.
func (m *Metrics) MetricsHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(m.Snapshot())
}

// Logger is a chi middleware that emits one structured JSON log line per request and
// feeds the latency recorder. It wraps the ResponseWriter to capture status + bytes,
// reuses chi's request ID, and echoes it back as the X-Request-Id response header so a
// caller (or a log line) can be correlated.
func Logger(m *Metrics) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqID := middleware.GetReqID(r.Context())
			if reqID != "" {
				w.Header().Set("X-Request-Id", reqID)
			}
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			start := time.Now()
			defer func() {
				dur := time.Since(start)
				ms := float64(dur.Microseconds()) / 1000.0
				status := ww.Status()
				if status == 0 {
					status = 200 // handler wrote nothing explicit -> net/http defaults to 200
				}
				m.record(status, ms)
				Log.Info("request",
					"request_id", reqID,
					"method", r.Method,
					"path", r.URL.Path,
					"query", r.URL.RawQuery,
					"status", status,
					"bytes", ww.BytesWritten(),
					"duration_ms", float64(int(ms*100))/100,
					"ip", r.RemoteAddr,
					"plan", w.Header().Get("X-Plan"), // auth echoes the resolved plan here
					"ua", r.UserAgent(),
				)
			}()
			next.ServeHTTP(ww, r)
		})
	}
}
