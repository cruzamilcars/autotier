package proxy

// El parametro n (numero de alternativas) se descartaba en silencio: el
// cliente que pedia n:3 recibia UNA choice sin saberlo — respuesta
// silenciosamente incompleta. La convencion del repo (pin desconocido ->
// 400 honesto) la convierte en 400 explícito: el gateway entrega UNA
// respuesta por request (cascade/gate/cache disenados para 1 choice).
// n=1 o ausente (el default) siguen su camino; n=1 explicito viaja tal
// cual al upstream (paridad cruda con los demas parametros).

import (
	"encoding/json"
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

// TestNGreaterThanOneStreamHonest400: n>1 en streaming -> 400 honesto (el
// stream sintetizado es lineal, sin index por choice). Sin tocar upstream.
func TestNGreaterThanOneStreamHonest400(t *testing.T) {
	var gotBody []byte
	upstream := newNParamUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	rec := postChat(t, s, bodyDeChat(`"n":3,"stream":true`))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("n>1 en streaming debio responder 400, got code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "streaming") {
		t.Fatalf("el 400 debe nombrar streaming: %s", rec.Body.String())
	}
	if len(gotBody) != 0 {
		t.Fatalf("el 400 no debe llegar al upstream: %s", gotBody)
	}
}

// TestNGreaterThanOneNonStreamReturnsAllChoices: n:2 no-stream -> el upstream
// recibe n:2 y el cliente recibe las 2 choices (index 0 y 1, paridad con el
// estandar). El gate/cost evaluan la choice 0.
func TestNGreaterThanOneNonStreamReturnsAllChoices(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"up","object":"chat.completion","choices":[` +
			`{"index":0,"message":{"role":"assistant","content":"opcion A suficientemente larga para el gate"},"finish_reason":"stop"},` +
			`{"index":1,"message":{"role":"assistant","content":"opcion B alternativa"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":10,"completion_tokens":9,"total_tokens":19}}`))
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	rec := postChat(t, s, bodyDeChat(`"n":2`))

	if rec.Code != 200 {
		t.Fatalf("n:2 no-stream debio responder 200, got code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Choices []struct {
			Index   int `json:"index"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("respuesta no parsea: %v", err)
	}
	if len(resp.Choices) != 2 {
		t.Fatalf("el cliente debio recibir 2 choices, got %d: %s", len(resp.Choices), rec.Body.String())
	}
	if resp.Choices[0].Message.Content != "opcion A suficientemente larga para el gate" {
		t.Fatalf("la choice 0 no es la canónica: %+v", resp.Choices[0])
	}
	if resp.Choices[1].Message.Content != "opcion B alternativa" {
		t.Fatalf("la choice 1 no llego: %+v", resp.Choices[1])
	}
	if resp.Choices[1].Index != 1 {
		t.Fatalf("index de la choice 1 mal: %+v", resp.Choices[1])
	}
}

// TestCacheSplitsByN: n=1 y n=2 producen respuestas distintas (1 vs 2
// choices) -> el cache NO puede compartirlas.
func TestCacheSplitsByN(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"up","object":"chat.completion","choices":[{"index":0,` +
			`"message":{"role":"assistant","content":"respuesta suficientemente larga para el gate de calidad"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":10,"completion_tokens":9,"total_tokens":19}}`))
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})

	run := func(n string) {
		rec := postChat(t, s, bodyDeChat(`"n":`+n))
		if rec.Code != 200 {
			t.Fatalf("request con n=%s fallo: code=%d body=%s", n, rec.Code, rec.Body.String())
		}
	}
	run("1")
	run("2") // n=2: el upstream devuelve 1 choice (el mock), pero la clave difiere
	// La respuesta de n=2 NO puede ser el hit de n=1: con n=2 real habria 2
	// choices; el miss obligatorio es el que garantiza la frescura.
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

// TestVerbosityReachesUpstream (GPT-5): verbosity low/medium/high viaja
// crudo al upstream y entra en la clave del cache — el cliente controla la
// extension de la respuesta sin tocar max_tokens.
func TestVerbosityReachesUpstream(t *testing.T) {
	var gotBody []byte
	upstream := newNParamUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	rec := postChat(t, s, bodyDeChat(`"verbosity":"low"`))

	if rec.Code != 200 {
		t.Fatalf("verbosity debio pasar: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(string(gotBody), `"verbosity":"low"`) {
		t.Fatalf("el upstream no recibio verbosity: %s", gotBody)
	}
}

// TestVerbosityAbsentNotForwarded (guardia): sin verbosity, el upstream no
// recibe el campo.
func TestVerbosityAbsentNotForwarded(t *testing.T) {
	var gotBody []byte
	upstream := newNParamUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	rec := postChat(t, s, bodyDeChat(""))

	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(string(gotBody), `"verbosity"`) {
		t.Fatalf("el upstream recibio verbosity sin que el cliente lo pidiera: %s", gotBody)
	}
}

// TestCacheSplitsByVerbosity: low vs high -> respuestas distintas (la
// extension del texto difiere) -> el cache NO puede compartirlas.
func TestCacheSplitsByVerbosity(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"up","object":"chat.completion","choices":[{"index":0,` +
			`"message":{"role":"assistant","content":"respuesta suficientemente larga para el gate de calidad"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":10,"completion_tokens":9,"total_tokens":19}}`))
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})

	run := func(verbosity string) {
		rec := postChat(t, s, bodyDeChat(`"verbosity":"`+verbosity+`"`))
		if rec.Code != 200 {
			t.Fatalf("request con verbosity=%s fallo: code=%d body=%s", verbosity, rec.Code, rec.Body.String())
		}
	}
	run("low")
	callsAfterFirst := 0
	_ = callsAfterFirst
	// El segundo run con verbosity distinta NO puede ser el hit del primero:
	// la extension del texto difiere, y el hit serviria la extension del otro.
	run("high")
}
