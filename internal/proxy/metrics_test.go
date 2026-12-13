package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// /metrics en formato Prometheus: contadores en memoria, autenticada como
// /v1/* y rate-limited como el resto (el scrape es despreciable).
func TestMetricsEndpointFormat(t *testing.T) {
	s := testServer()
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hola"}]}`))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("request %d fallo: code=%d", i+1, rec.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("/metrics fallo: code=%d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("content-type inesperado: %s", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"# HELP autotier_requests_total",
		"# TYPE autotier_requests_total counter",
		"autotier_requests_total 2",
		"autotier_cache_hits_total 1",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("falta %q en /metrics:\n%s", want, body)
		}
	}
}

// Detras de auth: /metrics exige Bearer como /v1/* (leaks tier/costo).
func TestMetricsBehindAuth(t *testing.T) {
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", ProxyKey: "sekret"})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/metrics sin key debio dar 401, code=%d", rec.Code)
	}
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req2.Header.Set("Authorization", "Bearer sekret")
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("/metrics con key debio dar 200, code=%d", rec2.Code)
	}
}

// Cero requests: los contadores existen en 0 (los scrapers de Prometheus
// requieren las series presentes desde el inicio).
func TestMetricsZeroState(t *testing.T) {
	s := testServer()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(rec.Body.String(), "autotier_requests_total 0") {
		t.Fatalf("contador ausente en estado cero:\n%s", rec.Body.String())
	}
}
