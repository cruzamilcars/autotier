package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Slots agotados -> 503 honesto con Retry-After en el shape de cada path
// (mismo criterio que el 413 de bodies). El slot se ocupa directamente
// desde el paquete: sin timers, sin sleeps, determinista.
func TestBusy503ShapesPerPath(t *testing.T) {
	cases := []struct {
		path string
		body string
		want string
	}{
		{"/v1/chat/completions", `{"model":"auto","messages":[]}`, `"type":"server_error"`},
		{"/v1/messages", `{}`, `"type":"overloaded_error"`},
		{"/v1/responses", `{}`, `"type":"server_error"`},
	}
	for _, c := range cases {
		s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", MaxInFlight: 1})
		s.inflight <- struct{}{} // ocupa el unico slot
		req := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(c.body))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: con slot ocupado esperaba 503, code=%d", c.path, rec.Code)
		}
		if ra := rec.Header().Get("Retry-After"); ra != "1" {
			t.Fatalf("%s: Retry-After esperado 1, got %q", c.path, ra)
		}
		if !strings.Contains(rec.Body.String(), "server busy") {
			t.Fatalf("%s: mensaje de busy ausente: %s", c.path, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), c.want) {
			t.Fatalf("%s: shape %s ausente: %s", c.path, c.want, rec.Body.String())
		}
	}
}

// El slot se libera al terminar el request: con MaxInFlight=1, requests
// secuenciales (no concurrentes) siguen pasando.
func TestSlotReleasedAfterRequest(t *testing.T) {
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", MaxInFlight: 1})
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hola"}]}`))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("request %d: esperaba 200 (slot liberado), code=%d", i+1, rec.Code)
		}
	}
}

// Probes y /metrics fuera del techo: un gateway saturado debe seguir
// respondiendo liveness a los orquestadores.
func TestProbesUnaffectedWhenBusy(t *testing.T) {
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", MaxInFlight: 1})
	s.inflight <- struct{}{} // saturado
	for _, path := range []string{"/healthz", "/readyz", "/metrics", "/v1/models"} {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code == http.StatusServiceUnavailable {
			t.Fatalf("%s no debe verse afectado por el techo, code=%d", path, rec.Code)
		}
	}
}

// Defaults documentados: 0 -> 128 slots; negativo = off (nil).
func TestMaxInFlightDefaultsAndOff(t *testing.T) {
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none"})
	if s.inflight == nil || cap(s.inflight) != defaultMaxInFlight {
		t.Fatalf("default esperado: canal con cap %d, got %v", defaultMaxInFlight, s.inflight)
	}
	off := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", MaxInFlight: -1})
	if off.inflight != nil {
		t.Fatalf("MaxInFlight negativo debe desactivar el techo, got %v", off.inflight)
	}
	// Y con el techo off, un request normal pasa.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hola"}]}`))
	rec := httptest.NewRecorder()
	off.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("off: esperaba 200, code=%d", rec.Code)
	}
}

// El rechazo queda visible en /metrics (los operadores ven saturacion).
func TestBusyRejectedMetric(t *testing.T) {
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", MaxInFlight: 1})
	s.inflight <- struct{}{}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("esperaba 503, code=%d", rec.Code)
	}
	mrec := httptest.NewRecorder()
	s.Handler().ServeHTTP(mrec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(mrec.Body.String(), "autotier_busy_rejected_total 1") {
		t.Fatalf("contador busy ausente en /metrics:\n%s", mrec.Body.String())
	}
}
