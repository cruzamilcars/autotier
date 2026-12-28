package proxy

// El gateway reportaba estimaciones locales como `usage` en los tres wire
// formats: el upstream ya trae el conteo real en la respuesta no-stream
// (se parseaba y se DESCARTABA), en streaming no se le pedia
// (stream_options nunca viajaba) y el cache-hit en streaming fabricaba
// prompt_tokens = longitud de la respuesta. Para un gateway que vende
// ahorro de costo, usage estimado presentado como real es mentira de
// precision: costo, ahorro, registros y dashboards se alimentan de esos
// numeros.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cruzamilcars/autotier/internal/agents"
)

const usageLongText = "respuesta suficientemente larga para pasar el quality gate del cascade sin escaladas"

func newUsageServer(t *testing.T, gotBody *[]byte, usage string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"up","object":"chat.completion","choices":[{"index":0,` +
			`"message":{"role":"assistant","content":"` + usageLongText + `"},"finish_reason":"stop"}]` + usage + `}`))
	}))
}

func postChatStream(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// TestNonStreamUsageComesFromUpstream: el conteo real del upstream llega
// al cliente, al costo y al registro; no estimaciones locales.
func TestNonStreamUsageComesFromUpstream(t *testing.T) {
	var gotBody []byte
	upstream := newUsageServer(t, &gotBody, `,"usage":{"prompt_tokens":111,"completion_tokens":22,"total_tokens":133}`)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	rec := postChat(t, s, bodyDeChat(""))
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("respuesta no parsea: %v", err)
	}
	if resp.Usage.PromptTokens != 111 || resp.Usage.CompletionTokens != 22 {
		t.Fatalf("usage no es el real del upstream (111/22): %+v", resp.Usage)
	}
}

// TestStreamRequestsUsageFromUpstream: el proxy pide usage en nombre del
// cliente (stream_options siempre viaja al upstream), y el chunk final de
// usage (choices vacio, que el scanner descartaba) llega al cierre del
// stream del cliente.
func TestStreamRequestsUsageFromUpstream(t *testing.T) {
	var gotBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"up\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"" + usageLongText + "\"}}]}\n\n" +
			"data: {\"id\":\"up\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: {\"id\":\"up\",\"choices\":[],\"usage\":{\"prompt_tokens\":321,\"completion_tokens\":45}}\n\n" +
			"data: [DONE]\n\n"))
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	rec := postChatStream(t, s, `{"model":"auto","messages":[{"role":"user","content":"hola"}],"stream":true}`)
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(string(gotBody), `"stream_options":{"include_usage":true}`) {
		t.Fatalf("el upstream no recibio stream_options.include_usage: %s", gotBody)
	}
	if !strings.Contains(rec.Body.String(), `"prompt_tokens":321`) ||
		!strings.Contains(rec.Body.String(), `"completion_tokens":45`) {
		t.Fatalf("el cierre del stream no lleva el usage real (321/45): %s", rec.Body.String())
	}
}

// TestStreamUsageFallbackWithoutUsage (guardia): upstream sin usage (mock,
// providers viejos) -> estimaciones como antes, nunca ceros ni rotura.
func TestStreamUsageFallbackWithoutUsage(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"up\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"" + usageLongText + "\"}}]}\n\n" +
			"data: {\"id\":\"up\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: [DONE]\n\n"))
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	rec := postChatStream(t, s, `{"model":"auto","messages":[{"role":"user","content":"hola"}],"stream":true}`)
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"prompt_tokens":`) {
		t.Fatalf("el cierre del stream debe llevar usage (estimado como fallback): %s", rec.Body.String())
	}
}

// TestCacheHitStreamEmitsStoredUsage: el hit en streaming sirve el usage
// real guardado en el miss original; fabricar uno aqui reportaba
// prompt_tokens = longitud de la respuesta.
func TestCacheHitStreamEmitsStoredUsage(t *testing.T) {
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"up\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"" + usageLongText + "\"}}]}\n\n" +
			"data: {\"id\":\"up\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: {\"id\":\"up\",\"choices\":[],\"usage\":{\"prompt_tokens\":111,\"completion_tokens\":22}}\n\n" +
			"data: [DONE]\n\n"))
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	body := `{"model":"auto","messages":[{"role":"user","content":"hola"}],"stream":true}`

	first := postChatStream(t, s, body)
	if first.Code != 200 {
		t.Fatalf("primer request fallo: code=%d", first.Code)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("el primer request debio ir al upstream: hits=%d", got)
	}
	second := postChatStream(t, s, body)
	if second.Code != 200 {
		t.Fatalf("segundo request fallo: code=%d", second.Code)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("el segundo request debio ser cache hit: hits=%d", got)
	}
	if !strings.Contains(second.Body.String(), `"prompt_tokens":111`) ||
		!strings.Contains(second.Body.String(), `"completion_tokens":22`) {
		t.Fatalf("el cache hit no sirve el usage real guardado (111/22): %s", second.Body.String())
	}
}

// TestAgentUsageRealFromUpstream: la via de agentes usa el conteo real del
// upstream (paridad con handleChat desde #39); antes reportaba
// estimateTokens(prompt+respuesta) incluso con usage disponible — el costo,
// el ahorro y el registro del agente se calculaban sobre estimaciones.
func TestAgentUsageRealFromUpstream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"up","object":"chat.completion","choices":[{"index":0,` +
			`"message":{"role":"assistant","content":"` + usageLongText + `"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":111,"completion_tokens":22,"total_tokens":133}}`))
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	reg := map[string]agents.Agent{
		"auditor": {Name: "auditor", Tier: "haiku-tier", System: "Eres un auditor."},
	}
	res, err := s.RunAgent(reg, "auditor", "revisa el siguiente hallazgo", AgentCallOpts{})
	if err != nil {
		t.Fatalf("RunAgent fallo: %v", err)
	}
	if res.PromptTokens != 111 || res.CompletionTokens != 22 {
		t.Fatalf("usage del agente no es el real del upstream (111/22): %+v / %+v",
			res.PromptTokens, res.CompletionTokens)
	}
	if res.CostUSD <= 0 {
		t.Fatalf("el costo del agente debe ser positivo sobre el usage real: %f", res.CostUSD)
	}
}
