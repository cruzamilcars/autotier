package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Mock sin upstream: siempre ready, upstream "mock".
func TestReadyzMockReady(t *testing.T) {
	s := testServer()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != 200 {
		t.Fatalf("mock debio estar ready, code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Status   string `json:"status"`
		Upstream string `json:"upstream"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Status != "ready" || resp.Upstream != "mock" {
		t.Fatalf("body inesperado: %s", rec.Body.String())
	}
}

// Upstream configurado y caido: 503 para que el orquestador saque el pod
// del balanceo (readiness, no liveness).
func TestReadyzUnreachableUpstream(t *testing.T) {
	s := New(Config{Mock: false, UpstreamURL: "http://127.0.0.1:1/v1", LogPath: "test.log.jsonl", AgentsDir: "test-agents-none"})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("upstream caido debio dar 503, code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"status":"not_ready"`) {
		t.Fatalf("sin forma not_ready: %s", rec.Body.String())
	}
}

// Los probes no llevan secretos: readyz exenta de auth y rate limit.
func TestReadyzExemptFromAuthAndLimit(t *testing.T) {
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", ProxyKey: "sekret", RateLimitPerMin: 1})
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != 200 {
			t.Fatalf("probe %d debio pasar sin auth ni bucket, code=%d", i+1, rec.Code)
		}
	}
}
