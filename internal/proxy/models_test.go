package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func modelIDs(t *testing.T, s *Server, path string) []string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("%s: code=%d body=%s", path, rec.Code, rec.Body.String())
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s no parsea: %v", path, err)
	}
	ids := make([]string, 0, len(out.Data))
	for _, d := range out.Data {
		ids = append(ids, d.ID)
	}
	return ids
}

// Sin filtro: comportamiento previo ("auto" + ejemplos de los 3 tiers).
func TestModelsUnfilteredKeepsAuto(t *testing.T) {
	ids := modelIDs(t, testServer(), "/v1/models")
	if len(ids) == 0 || ids[0] != "auto" {
		t.Fatalf("sin filtro debe empezar con auto: %v", ids)
	}
	for _, want := range []string{"claude-haiku-4-5", "claude-sonnet-4-6", "claude-opus-5"} {
		found := false
		for _, id := range ids {
			if id == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("falta %s en catalogo sin filtro: %v", want, ids)
		}
	}
}

// ?tier= filtra a ese tier: id del tier + sus ejemplos, sin "auto" ni
// ejemplos de otros tiers. Acepta alias y el ID completo.
func TestModelsTierFilter(t *testing.T) {
	s := testServer()
	ids := modelIDs(t, s, "/v1/models?tier=haiku")
	if len(ids) == 0 || ids[0] != "haiku-tier" {
		t.Fatalf("primer id debio ser haiku-tier: %v", ids)
	}
	for _, id := range ids {
		if id == "auto" || strings.Contains(id, "sonnet") || strings.Contains(id, "opus") {
			t.Fatalf("filtro haiku contamino: %v", ids)
		}
	}
	ids2 := modelIDs(t, s, "/v1/models?tier=frontier-tier")
	if len(ids2) == 0 || ids2[0] != "frontier-tier" {
		t.Fatalf("primer id debio ser frontier-tier: %v", ids2)
	}
}

// Tier invalido: 400 con forma de error del SDK, nunca catalogo completo
// silencioso (un typo no debe degradar a "todos los modelos").
func TestModelsInvalidTier400(t *testing.T) {
	s := testServer()
	req := httptest.NewRequest(http.MethodGet, "/v1/models?tier=banana", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("tier invalido debio dar 400, code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"type":"invalid_request_error"`) {
		t.Fatalf("400 sin forma SDK: %s", rec.Body.String())
	}
}
