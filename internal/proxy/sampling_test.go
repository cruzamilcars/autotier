package proxy

// Los tres wire formats del gateway descartaban todo parametro de
// muestreo: temperature=0 (el determinismo que exigen evals, tests de
// regresion y harnesses de CI), top_p, seed, stop y penalties nunca
// llegaban al upstream - el modelo respondia con su default, en silencio.
// Y tampoco entraban en la clave del cache: dos requests con distinta
// temperatura compartian la misma respuesta (falso hit, CWE-200 de
// consistencia). Cubre el reenvio por los 3 paths y la clave.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// bodyDeChat arma un request de chat con los parametros de muestreo que
// se quieran probar (extra = `"temperature":0,...` o vacio).
func bodyDeChat(extra string) string {
	if extra != "" {
		extra = "," + extra
	}
	return `{"model":"auto","messages":[{"role":"user","content":"hola"}]` + extra + `}`
}

func postChat(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// TestUpstreamReceivesSamplingParams: temperature=0 y el resto de
// parametros llegan intactos al upstream en la via OpenAI. El 0 es el
// caso critico: con un tipo numerico + omitempty se habria borrado.
func TestUpstreamReceivesSamplingParams(t *testing.T) {
	var gotBody []byte
	upstream := captureUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	rec := postChat(t, s, bodyDeChat(`"temperature":0,"top_p":0.5,"seed":7,"stop":["FIN"],"presence_penalty":0.25,"frequency_penalty":-0.5,"user":"end-user-42","parallel_tool_calls":false,"logprobs":true,"top_logprobs":5,"logit_bias":{"50256":-100}`))
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{
		`"temperature":0`,
		`"top_p":0.5`,
		`"seed":7`,
		`"stop":["FIN"]`,
		`"presence_penalty":0.25`,
		`"frequency_penalty":-0.5`,
		`"user":"end-user-42"`,
		`"parallel_tool_calls":false`,
		`"logprobs":true`,
		`"top_logprobs":5`,
		`"logit_bias":{"50256":-100}`,
	} {
		if !strings.Contains(string(gotBody), want) {
			t.Fatalf("el upstream no recibio %s: %s", want, gotBody)
		}
	}
}

// TestAbsentSamplingParamsNotForwarded (guardia): ausente = no seteado,
// para que el upstream use su default en vez de recibir nulls inventados.
func TestAbsentSamplingParamsNotForwarded(t *testing.T) {
	var gotBody []byte
	upstream := captureUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	rec := postChat(t, s, bodyDeChat(""))
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, absent := range []string{
		`"temperature"`, `"top_p"`, `"seed"`, `"stop"`,
		`"presence_penalty"`, `"frequency_penalty"`,
		`"user":"`, `"parallel_tool_calls"`, `"logprobs"`, `"top_logprobs"`,
		`"logit_bias"`,
	} {
		if strings.Contains(string(gotBody), absent) {
			t.Fatalf("el upstream recibio %s sin que el cliente lo pidiera: %s", absent, gotBody)
		}
	}
}

// TestCacheSplitsBySamplingParams: la respuesta cacheada depende del
// muestreo. Sin los campos en la clave, temperature=1 servia la respuesta
// cacheada de temperature=0 (y el determinismo pedido se anulaba).
func TestCacheSplitsBySamplingParams(t *testing.T) {
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"up","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"respuesta suficientemente larga para pasar el quality gate del cascade"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})

	send := func(extra string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(bodyDeChat(extra)))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec.Code
	}

	if code := send(`"temperature":0`); code != 200 {
		t.Fatalf("primer request fallo: code=%d", code)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("el primer request debio ir al upstream: hits=%d", got)
	}
	// Identico -> hit: no vuelve a salir.
	if code := send(`"temperature":0`); code != 200 {
		t.Fatalf("segundo request fallo: code=%d", code)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("request identico debio ser cache hit, upstream llamado %d veces", got)
	}
	// Misma conversacion, distinta temperatura -> miss obligatorio.
	if code := send(`"temperature":1`); code != 200 {
		t.Fatalf("request con temperature=1 fallo: code=%d", code)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("temperature=0 y temperature=1 no pueden compartir cache: upstream llamado %d veces (hit falso)", got)
	}
	// Ahora su propio hit.
	if code := send(`"temperature":1`); code != 200 {
		t.Fatalf("cuarto request fallo: code=%d", code)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("temperature=1 debio cachearse tras su miss: upstream llamado %d veces", got)
	}
}

// TestAnthropicSamplingReachesUpstream: la via /v1/messages traduce
// stop_sequences a stop y reenvia temperature/top_p a traves del
// sub-request (la whitelist de handleAnthropic era el punto donde se
// caian los campos aunque el flatten los leyera).
func TestAnthropicSamplingReachesUpstream(t *testing.T) {
	var gotBody []byte
	upstream := captureUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	body := `{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":"hola"}],` +
		`"temperature":0,"top_p":0.9,"stop_sequences":["FIN"]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{`"temperature":0`, `"top_p":0.9`, `"stop":["FIN"]`} {
		if !strings.Contains(string(gotBody), want) {
			t.Fatalf("el upstream no recibio %s por la via anthropic: %s", want, gotBody)
		}
	}
}

// TestResponsesSamplingReachesUpstream: la via /v1/responses reenvia
// temperature/top_p (existentes en create response) a traves de su
// sub-request hacia handleChat.
func TestResponsesSamplingReachesUpstream(t *testing.T) {
	var gotBody []byte
	upstream := captureUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	body := `{"model":"auto","input":"hola","temperature":0.3,"top_p":0.8}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, want := range []string{`"temperature":0.3`, `"top_p":0.8`} {
		if !strings.Contains(string(gotBody), want) {
			t.Fatalf("el upstream no recibio %s por la via responses: %s", want, gotBody)
		}
	}
}

// TestFlattenAnthropicMapsSampling (blanco): stop_sequences -> stop en el
// dialecto interno; temperature/top_p crudos.
func TestFlattenAnthropicMapsSampling(t *testing.T) {
	flat, err := flattenAnthropic([]byte(`{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":"hola"}],"temperature":0,"top_p":0.9,"stop_sequences":["FIN"]}`))
	if err != nil {
		t.Fatalf("flatten fallo: %v", err)
	}
	if string(flat.Temperature) != "0" {
		t.Fatalf("temperature no llego al chatRequest interno: %q", flat.Temperature)
	}
	if string(flat.TopP) != "0.9" {
		t.Fatalf("top_p no llego al chatRequest interno: %q", flat.TopP)
	}
	if string(flat.Stop) != `["FIN"]` {
		t.Fatalf("stop_sequences no se tradujo a stop: %q", flat.Stop)
	}
}

// TestChatCacheKeyCoversSampling (blanco): cada parametro de muestreo
// cambia la clave; ausente vs 0 tambien (son comportamientos distintos).
func TestChatCacheKeyCoversSampling(t *testing.T) {
	base := chatRequest{Model: "m", Messages: []chatMessage{{Role: "user", Content: "hola"}}}
	with := func(mut func(*chatRequest)) string {
		r := base
		mut(&r)
		return chatCacheKey(r, false, "", nil, false)
	}
	k := chatCacheKey(base, false, "", nil, false)

	cases := map[string]func(*chatRequest){
		"temperature=0": func(r *chatRequest) { r.Temperature = json.RawMessage("0") },
		"temperature=1": func(r *chatRequest) { r.Temperature = json.RawMessage("1") },
		"top_p":         func(r *chatRequest) { r.TopP = json.RawMessage("0.5") },
		"seed":          func(r *chatRequest) { r.Seed = json.RawMessage("7") },
		"stop":          func(r *chatRequest) { r.Stop = json.RawMessage(`["A"]`) },
		"presence":      func(r *chatRequest) { r.PresencePenalty = json.RawMessage("0.25") },
		"frequency":     func(r *chatRequest) { r.FrequencyPenalty = json.RawMessage("-0.5") },
		"user":          func(r *chatRequest) { r.User = json.RawMessage(`"u-42"`) },
		"parallel_tc":   func(r *chatRequest) { r.ParallelToolCalls = json.RawMessage("false") },
		"logprobs":      func(r *chatRequest) { r.Logprobs = json.RawMessage("true") },
		"top_logprobs":  func(r *chatRequest) { r.TopLogprobs = json.RawMessage("5") },
		"logit_bias":    func(r *chatRequest) { r.LogitBias = json.RawMessage(`{"50256":-100}`) },
	}
	for name, mut := range cases {
		if with(mut) == k {
			t.Errorf("%s no cambia la clave del cache: un hit serviria la respuesta de otro request", name)
		}
	}
	// temperature=0 != temperature=1 (no basta con que "exista" el campo).
	if with(func(r *chatRequest) { r.Temperature = json.RawMessage("0") }) ==
		with(func(r *chatRequest) { r.Temperature = json.RawMessage("1") }) {
		t.Error("temperature=0 y temperature=1 comparten clave")
	}
}
