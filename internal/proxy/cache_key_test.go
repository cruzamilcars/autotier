package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// El cache guardaba la RESPUESTA COMPLETA del modelo con una clave que
// solo cubria system + ultimo mensaje de usuario (#24 la diseno para el
// ruteo; despues se cachea la respuesta entera). Dos sesiones distintas
// con el mismo cierre ("ok", "sigue", "hazlo") compartian el texto
// generado para la otra: fuga de contexto entre conversaciones
// (CWE-200) ademas de servir una respuesta que no corresponde al
// historial.
func TestCacheKeyCoversConversationHistory(t *testing.T) {
	s := testServer()
	// Sesion A: contexto confidencial, cierra con "ok".
	bodyA := `{"model":"auto","messages":[` +
		`{"role":"user","content":"recuerda el secreto: clave prod 123"},` +
		`{"role":"assistant","content":"anotado"},` +
		`{"role":"user","content":"ok"}]}`
	reqA := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyA))
	recA := httptest.NewRecorder()
	s.Handler().ServeHTTP(recA, reqA)
	if recA.Code != 200 {
		t.Fatalf("sesion A fallo: code=%d", recA.Code)
	}
	// Sesion B: historial DIFERENTE, mismo ultimo "ok".
	bodyB := `{"model":"auto","messages":[` +
		`{"role":"user","content":"cuanto es 2+2"},` +
		`{"role":"assistant","content":"4"},` +
		`{"role":"user","content":"ok"}]}`
	reqB := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyB))
	recB := httptest.NewRecorder()
	s.Handler().ServeHTTP(recB, reqB)
	if recB.Code != 200 {
		t.Fatalf("sesion B fallo: code=%d", recB.Code)
	}
	if recB.Header().Get("X-Autotier-Cached") == "true" {
		t.Fatal("historial distinto sirvio la respuesta cacheada de otra conversacion")
	}
	// Control: la sesion identica SI sigue cacheando (el ahorro no se rompe).
	reqA2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyA))
	recA2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(recA2, reqA2)
	if recA2.Header().Get("X-Autotier-Cached") != "true" {
		t.Fatal("sesion identica dejo de cachear")
	}
}

// El pin/deny del request tampoco entraba en la clave (ni siquiera se
// leia antes del hit): un pin=frontier podia recibir la respuesta
// cacheada que otro request habia ruteado al tier barato - el control
// explicito del usuario se ignoraba en silencio.
func TestCacheKeyCoversPin(t *testing.T) {
	s := testServer()
	body := `{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":"explica el captcha"}]}`
	// Pasada sin pin: llena el cache con el tier que el router decida.
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != 200 {
		t.Fatalf("pasada sin pin fallo: code=%d", rec1.Code)
	}
	// Mismo prompt con pin=frontier-tier: debe respetar el pin, no el cache.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"auto","max_tokens":64,"pin":"frontier-tier","messages":[{"role":"user","content":"explica el captcha"}]}`))
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("pasada con pin fallo: code=%d", rec2.Code)
	}
	if rec2.Header().Get("X-Autotier-Cached") == "true" {
		t.Fatal("pin ignorado: se sirvio respuesta cacheada de otro ruteo")
	}
	if tier := rec2.Header().Get("X-Autotier-Tier"); tier != "frontier-tier" {
		t.Fatalf("pin no respetado: tier=%q", tier)
	}
}

// El deny invalido se validaba DESPUES del hit: con el cache lleno un
// X-Autotier-Deny malformado pasaba sin 400 (la validacion de input
// dependia de la suerte del cache).
func TestInvalidDenyRejectedEvenOnCacheHit(t *testing.T) {
	s := testServer()
	body := `{"model":"auto","messages":[{"role":"user","content":"hola cache"}]}`
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != 200 {
		t.Fatalf("primera pasada fallo: code=%d", rec1.Code)
	}
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req2.Header.Set("X-Autotier-Deny", "no-existe-tier")
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("deny invalido sobre cache hit debio dar 400, dio %d", rec2.Code)
	}
}
