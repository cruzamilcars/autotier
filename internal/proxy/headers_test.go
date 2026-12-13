package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Headers X-Autotier-* en cada respuesta: el harness ve la decision sin
// abrir logs ni parsear cuerpos.
func TestChatResponseHeaders(t *testing.T) {
	s := testServer()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hola"}]}`))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d", rec.Code)
	}
	for _, h := range []string{"X-Autotier-Tier", "X-Autotier-Model", "X-Autotier-Decider", "X-Autotier-Cost-Usd", "X-Autotier-Savings-Pct"} {
		if rec.Header().Get(h) == "" {
			t.Fatalf("header %s ausente", h)
		}
	}
	// Primera pasada: no viene de cache.
	if rec.Header().Get("X-Autotier-Cached") != "" {
		t.Fatalf("X-Autotier-Cached en primera pasada: %q", rec.Header().Get("X-Autotier-Cached"))
	}
	// Segunda pasada identica: cache hit marcado.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hola"}]}`))
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Header().Get("X-Autotier-Cached") != "true" {
		t.Fatalf("cache hit no marcado en headers")
	}
}

func TestSSEAndWrappersCarryHeaders(t *testing.T) {
	s := testServer()
	// SSE OpenAI.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","stream":true,"messages":[{"role":"user","content":"hola"}]}`))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("X-Autotier-Tier") == "" {
		t.Fatalf("SSE sin headers: code=%d tier=%q", rec.Code, rec.Header().Get("X-Autotier-Tier"))
	}
	// Anthropic.
	reqA := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"hola"}]}`))
	recA := httptest.NewRecorder()
	s.Handler().ServeHTTP(recA, reqA)
	if recA.Code != 200 || recA.Header().Get("X-Autotier-Tier") == "" {
		t.Fatalf("Anthropic sin headers: code=%d tier=%q", recA.Code, recA.Header().Get("X-Autotier-Tier"))
	}
	// Responses.
	reqR := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"auto","input":"hola"}`))
	recR := httptest.NewRecorder()
	s.Handler().ServeHTTP(recR, reqR)
	if recR.Code != 200 || recR.Header().Get("X-Autotier-Tier") == "" {
		t.Fatalf("Responses sin headers: code=%d tier=%q", recR.Code, recR.Header().Get("X-Autotier-Tier"))
	}
}
