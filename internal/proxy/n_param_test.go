package proxy

// El parametro n (numero de alternativas) se descartaba en silencio: el
// cliente que pedia n:3 recibia UNA choice sin saberlo — respuesta
// silenciosamente incompleta. La convencion del repo (pin desconocido ->
// 400 honesto) la convierte en 400 explícito: el gateway entrega UNA
// respuesta por request (cascade/gate/cache disenados para 1 choice).
// n=1 o ausente (el default) siguen su camino; n=1 explicito viaja tal
// cual al upstream (paridad cruda con los demas parametros).

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newNParamUpstream(t *testing.T, gotBody *[]byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"up","object":"chat.completion","choices":[{"index":0,` +
			`"message":{"role":"assistant","content":"respuesta suficientemente larga para el gate de calidad"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":10,"completion_tokens":9,"total_tokens":19}}`))
	}))
}

// TestNGreaterThanOneHonest400: n:3 -> 400 con el motivo, nunca 200 con
// una choice y el cliente creyendo que tiene tres.
func TestNGreaterThanOneHonest400(t *testing.T) {
	var gotBody []byte
	upstream := newNParamUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	rec := postChat(t, s, bodyDeChat(`"n":3`))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("n:3 debio responder 400 honesto, got code=%d body=%s (descarte silencioso)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "n>1") {
		t.Fatalf("el 400 debe explicar la frontera: %s", rec.Body.String())
	}
	// El 400 se resuelve ANTES de tocar el upstream: sin fan-out de pago.
	if len(gotBody) != 0 {
		t.Fatalf("el 400 no debe llegar al upstream: %s", gotBody)
	}
}

// TestNOneExplicitPassesThrough: n:1 explicito viaja al upstream tal cual
// (paridad cruda con los demas parametros) y la respuesta es 200 normal.
func TestNOneExplicitPassesThrough(t *testing.T) {
	var gotBody []byte
	upstream := newNParamUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	rec := postChat(t, s, bodyDeChat(`"n":1`))

	if rec.Code != 200 {
		t.Fatalf("n:1 debio pasar: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(string(gotBody), `"n":1`) {
		t.Fatalf("el upstream no recibio n:1 explicito: %s", gotBody)
	}
}

// TestNAbsentNotForwarded (guardia): sin n, el upstream no recibe el campo.
func TestNAbsentNotForwarded(t *testing.T) {
	var gotBody []byte
	upstream := newNParamUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	rec := postChat(t, s, bodyDeChat(""))

	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(string(gotBody), `"n"`) {
		t.Fatalf("el upstream recibio n sin que el cliente lo pidiera: %s", gotBody)
	}
}

// TestNNonNumericHonest400: n:"tres" o n:null con comillas -> 400 (no se
// adivina la intencion; el campo crudo no viaja sin validacion).
func TestNNonNumericHonest400(t *testing.T) {
	var gotBody []byte
	upstream := newNParamUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	for _, bad := range []string{`"n":"tres"`, `"n":0`, `"n":-2`} {
		rec := postChat(t, s, bodyDeChat(bad))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s debio responder 400, got code=%d body=%s", bad, rec.Code, rec.Body.String())
		}
	}
}
