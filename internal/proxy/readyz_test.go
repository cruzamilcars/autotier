package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

// CWE-209 en un endpoint SIN auth: el err de transporte de client.Get
// trae la URL interna del upstream (host:puerto, topologia del operador)
// y readyz la devolvia en el campo "error". Ahora el cuerpo solo lleva
// el veredicto.
func TestReadyzNoLeakUpstreamURL(t *testing.T) {
	s := New(Config{Mock: false, UpstreamURL: "http://127.0.0.1:1/v1", LogPath: "test.log.jsonl", AgentsDir: "test-agents-none"})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("esperaba 503, code=%d", rec.Code)
	}
	for _, leak := range []string{"127.0.0.1", "dial tcp", "http://", "connect"} {
		if strings.Contains(body, leak) {
			t.Fatalf("readyz filtro el detalle interno del upstream (%q): %s", leak, body)
		}
	}
	if !strings.Contains(body, `"status":"not_ready"`) || !strings.Contains(body, `"upstream":"unreachable"`) {
		t.Fatalf("veredicto not_ready inesperado: %s", body)
	}
}

// CWE-770: readyz esta fuera de auth, rate limit y techo de concurrencia,
// asi que un flood sin key abria UNA conexion saliente al upstream por
// request. El cooldown + single-flight acota el outbound a uno por ventana.
func TestReadyzCooldownCapsOutboundProbes(t *testing.T) {
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none"})
	for i := 0; i < 10; i++ {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != 200 {
			t.Fatalf("probe %d: esperaba 200, code=%d body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("10 probes debieron costar 1 outbound al upstream, costaron %d", n)
	}

	// Vencida la ventana se vuelve a sondear: el cooldown no deja un
	// veredicto congelado para siempre (recovery del upstream visible).
	s.readyzMu.Lock()
	s.readyzAt = time.Now().Add(-readyzProbeTTL - time.Second)
	s.readyzMu.Unlock()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != 200 {
		t.Fatalf("tras vencer el cooldown esperaba 200, code=%d", rec.Code)
	}
	if n := hits.Load(); n != 2 {
		t.Fatalf("con la ventana vencida debio haber un 2o outbound, hits=%d", n)
	}
}
