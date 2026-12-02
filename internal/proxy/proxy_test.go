package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testServer() *Server {
	return New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none"})
}

func TestChatFinishReason(t *testing.T) {
	s := testServer()
	body := `{"model":"auto","messages":[{"role":"user","content":"hola"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"finish_reason":"stop"`) {
		t.Fatalf("sin finish_reason stop: %s", rec.Body.String())
	}
}

func TestStreamEndsWithFinishReason(t *testing.T) {
	s := testServer()
	body := `{"model":"auto","stream":true,"messages":[{"role":"user","content":"hola"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	b := rec.Body.String()
	if !strings.Contains(b, `"finish_reason":"stop"`) {
		t.Fatalf("SSE sin finish_reason stop:\n%s", b)
	}
	if !strings.HasSuffix(strings.TrimSpace(b), "data: [DONE]") {
		t.Fatalf("SSE sin cierre [DONE]:\n%s", b)
	}
	// El chunk final debe llegar ANTES de [DONE] (si no, el SDK repite en loop).
	idxFin := strings.Index(b, `"finish_reason":"stop"`)
	idxDone := strings.Index(b, "data: [DONE]")
	if idxFin < 0 || idxDone < 0 || idxFin > idxDone {
		t.Fatalf("orden invalido finish/[DONE]")
	}
}

func TestModelsEndpoint(t *testing.T) {
	s := testServer()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"id":"auto"`) {
		t.Fatalf("models mal: %d %s", rec.Code, rec.Body.String())
	}
}

// Paridad Anthropic: pin/deny/tests_failed en el cuerpo de /v1/messages
// deben viajar al flujo interno igual que en /v1/chat/completions.
// Antes se caian en silencio: pedir pin por cuerpo decidia por reglas.
func TestAnthropicPinBodyForcesTier(t *testing.T) {
	s := testServer()
	body := `{"model":"auto","max_tokens":64,"pin":"frontier-tier","messages":[{"role":"user","content":"lista los archivos"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"autotier_tier":"frontier-tier"`) {
		t.Fatalf("pin por cuerpo ignorado en /v1/messages: %s", rec.Body.String())
	}
}

func TestAnthropicPinDeniedFailClosed(t *testing.T) {
	s := testServer()
	body := `{"model":"auto","max_tokens":64,"pin":"frontier-tier","deny":"frontier-tier","messages":[{"role":"user","content":"lista los archivos"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("pin en deny debio fallar cerrado, code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAnthropicDenyBodyBlocksTier(t *testing.T) {
	s := testServer()
	// Fail-closed: vetar haiku en un prompt trivial (base haiku, sin
	// alternativa por debajo) debe dar 400, nunca responder en silencio
	// desde el tier vetado. Si deny se ignorara, daria 200 con haiku-tier.
	body := `{"model":"auto","max_tokens":64,"deny":"haiku-tier","messages":[{"role":"user","content":"lista los archivos"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("deny por cuerpo ignorado en /v1/messages: code=%d body=%s", rec.Code, rec.Body.String())
	}
}
