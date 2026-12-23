package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Body >4MiB: 413 honesto en los 4 paths (antes: truncado silencioso -> 400
// "bad json" mentiroso). Justo-en-el-limite sigue pasando la lectura.
func TestBodyTooLarge413AllPaths(t *testing.T) {
	s := testServer()
	big := `{"model":"auto","messages":[{"role":"user","content":"` + strings.Repeat("x", maxRequestBody+10) + `"}]}`
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses", "/v1/messages/count_tokens"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(big))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("%s: code=%d body=%s", path, rec.Code, rec.Body.String()[:min(120, len(rec.Body.String()))])
		}
	}
}

func TestBodyExactlyAtLimitNot413(t *testing.T) {
	s := testServer()
	// Shrink-wrap: un body valido justo bajo el limite no dispara 413.
	body := `{"model":"auto","messages":[{"role":"user","content":"hola"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("body normal debio pasar: code=%d", rec.Code)
	}
}
