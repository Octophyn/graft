package actuator

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func BenchmarkHTTPMetricsMiddleware(b *testing.B) {
	var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	bare := h
	h = NewMetrics().HTTP()(h)
	req := httptest.NewRequest("GET", "/x", nil)
	req.Pattern = "GET /x"
	w := &discard{h: http.Header{}}
	b.Run("bare", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			bare.ServeHTTP(w, req)
		}
	})
	b.Run("with-metrics", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			h.ServeHTTP(w, req)
		}
	})
}

func BenchmarkCounterInc(b *testing.B) {
	c := NewMetrics().Counter("c_total", "").With()
	b.ReportAllocs()
	for b.Loop() {
		c.Inc()
	}
}
