package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func authServer(key string) *Server {
	return New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", ProxyKey: key})
}

func doChat(s *Server, auth string) *httptest.ResponseRecorder {
	body := `{"model":"auto","messages":[{"role":"user","content":"hola"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// Sin ProxyKey el gateway queda abierto (compatibilidad total con dev):
// config default no rompe ningun harness existente.
func TestProxyAuthOpenWhenUnset(t *testing.T) {
	rec := doChat(testServer(), "")
	if rec.Code != 200 {
		t.Fatalf("sin proxy key debio pasar abierto, code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestProxyAuthFailsClosed(t *testing.T) {
	s := authServer("sekret")
	// Sin header, con header malformado y con key equivocada: 401 siempre,
	// y la respuesta en la forma de error que los SDK parsean.
	for _, auth := range []string{"", "Bearer wrong", "sekret", "Bearer "} {
		rec := doChat(s, auth)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("auth=%q debio dar 401, code=%d body=%s", auth, rec.Code, rec.Body.String())
		}
		var resp struct {
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Error.Type != "authentication_error" {
			t.Fatalf("error sin forma SDK: %s", rec.Body.String())
		}
	}
	// Key correcta: 200.
	if rec := doChat(s, "Bearer sekret"); rec.Code != 200 {
		t.Fatalf("key correcta debio pasar, code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestProxyAuthCoversAllV1Paths(t *testing.T) {
	s := authServer("sekret")
	cases := []struct {
		method, path, body string
	}{
		{http.MethodPost, "/v1/messages", `{"model":"auto","messages":[{"role":"user","content":"hola"}]}`},
		{http.MethodPost, "/v1/responses", `{"model":"auto","input":"hola"}`},
		{http.MethodPost, "/v1/messages/count_tokens", `{"model":"auto","messages":[{"role":"user","content":"hola"}]}`},
		{http.MethodGet, "/v1/models", ""},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s sin auth debio dar 401, code=%d", c.path, rec.Code)
		}
	}
}

func TestProxyAuthHealthzStaysOpen(t *testing.T) {
	// Liveness: probes de orquestadores no llevan secretos.
	s := authServer("sekret")
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "ok" {
		t.Fatalf("healthz debio seguir abierto, code=%d body=%s", rec.Code, rec.Body.String())
	}
}
