package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// count_tokens cierra la superficie Anthropic: los SDK y Claude Code lo
// llaman antes de mandar contextos largos; sin el, el workflow muere en 404.
func TestCountTokensShapeAndParity(t *testing.T) {
	s := testServer()
	body := `{"model":"auto","messages":[{"role":"user","content":"lista los archivos del modulo"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("count_tokens rompio: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("respuesta no parsea: %v %s", err, rec.Body.String())
	}
	if resp.InputTokens < 8 {
		t.Fatalf("input_tokens irrazonable: %d", resp.InputTokens)
	}
	// Paridad con el estimador interno: mismo texto -> mismo numero.
	if want := estimateTokens("lista los archivos del modulo\n"); resp.InputTokens != want {
		t.Fatalf("input_tokens=%d want=%d (senala estimador distinto)", resp.InputTokens, want)
	}
}

func TestCountTokensCountsSystemImageAndTools(t *testing.T) {
	s := testServer()
	small := `{"model":"auto","messages":[{"role":"user","content":"hola"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(small))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	var base struct {
		InputTokens int `json:"input_tokens"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &base)

	// system + imagen + tools deben sumar por encima del texto solo.
	big := `{"model":"auto","system":"eres un asistente de codigo en produccion con reglas estrictas de seguridad","tools":[{"name":"bash","description":"run commands","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hola"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBOR"}}]}]}`
	req2 := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(big))
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	var with struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &with); err != nil {
		t.Fatalf("bloques no parsean: %v %s", err, rec2.Body.String())
	}
	if with.InputTokens <= base.InputTokens {
		t.Fatalf("system/imagen/tools no suman: base=%d with=%d", base.InputTokens, with.InputTokens)
	}
}

func TestCountTokensBadJsonErrorShape(t *testing.T) {
	s := testServer()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader("{no json"))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("bad json debio dar 400, code=%d", rec.Code)
	}
	var resp struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Type != "error" {
		t.Fatalf("error sin forma Anthropic: %s", rec.Body.String())
	}
	if resp.Error.Type == "" {
		t.Fatalf("error.type ausente: %s", rec.Body.String())
	}
}

func TestCountTokensMethodNotAllowed(t *testing.T) {
	s := testServer()
	req := httptest.NewRequest(http.MethodGet, "/v1/messages/count_tokens", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET debio dar 405, code=%d", rec.Code)
	}
}
