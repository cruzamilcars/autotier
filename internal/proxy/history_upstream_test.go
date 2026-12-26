package proxy

// El proxy multi-turno perdia la conversacion: upstreamPayload armaba el
// payload del upstream con UN solo user message (lastUserText), asi que el
// system prompt, los turnos anteriores y el resultado de las herramientas
// nunca llegaban al modelo. Un harness con historial (Cursor chat, Claude
// Code, Codex CLI) preguntaba "sigue?" y el modelo respondia a ciegas.
// Paridad con count_tokens: ahi ya se estimaba sobre todo el historial
// mientras el presupuesto del chat solo miraba el ultimo turno.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// captureUpstream devuelve un upstream que guarda el body recibido y
// responde un chat.completion simple (para no depender del mock).
func captureUpstream(t *testing.T, gotBody *[]byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"up","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
}

// upstreamMsgs parsea el array "messages" del body que llego al upstream.
func upstreamMsgs(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	var up struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(body, &up); err != nil {
		t.Fatalf("body del upstream no parsea: %v %s", err, body)
	}
	return up.Messages
}

func TestUpstreamReceivesFullConversation(t *testing.T) {
	var gotBody []byte
	upstream := captureUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	body := `{"model":"auto","messages":[` +
		`{"role":"system","content":"eres un asistente util"},` +
		`{"role":"user","content":"hola"},` +
		`{"role":"assistant","content":"hey"},` +
		`{"role":"user","content":"sigue"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}

	msgs := upstreamMsgs(t, gotBody)
	if len(msgs) != 4 {
		t.Fatalf("el upstream solo recibio %d mensaje(s): el historial se pierde en el gateway: %s", len(msgs), gotBody)
	}
	if msgs[0]["role"] != "system" || msgs[0]["content"] != "eres un asistente util" {
		t.Fatalf("system prompt no llego al upstream: %s", gotBody)
	}
	if msgs[2]["role"] != "assistant" || msgs[2]["content"] != "hey" {
		t.Fatalf("turno assistant no llego al upstream: %s", gotBody)
	}
	if msgs[3]["content"] != "sigue" {
		t.Fatalf("ultimo turno no llego al upstream: %s", gotBody)
	}
	for _, m := range msgs {
		if _, ok := m["has_tools"]; ok {
			t.Fatalf("el campo interno has_tools se filtro al upstream: %s", gotBody)
		}
	}
}

func TestUpstreamKeepsToolLoopHistory(t *testing.T) {
	var gotBody []byte
	upstream := captureUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	body := `{"model":"auto","messages":[` +
		`{"role":"user","content":"lista los archivos"},` +
		`{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"call_1","content":"archivo.txt"},` +
		`{"role":"user","content":"ahora borra el temporal"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}

	msgs := upstreamMsgs(t, gotBody)
	if len(msgs) != 4 {
		t.Fatalf("el loop de tools perdio historial: %d mensajes al upstream: %s", len(msgs), gotBody)
	}
	// El assistant con tool_calls debe conservar el par tool_call_id:
	// sin el, los upstreams estrictos rechazan el mensaje role=tool.
	if _, ok := msgs[1]["tool_calls"]; !ok {
		t.Fatalf("tool_calls del assistant no llegaron al upstream: %s", gotBody)
	}
	if msgs[2]["role"] != "tool" || msgs[2]["tool_call_id"] != "call_1" {
		t.Fatalf("mensaje tool sin tool_call_id emparejado: %s", gotBody)
	}
	if msgs[3]["content"] != "ahora borra el temporal" {
		t.Fatalf("turno posterior al tool result perdido: %s", gotBody)
	}
}

func TestPromptTokensCoversHistory(t *testing.T) {
	// El presupuesto (max-cost) y el costo reportado se calculan con
	// estIn: si estIn solo mide el ultimo turno, una sesion larga viaja
	// con el techo de costo calculado sobre una fraccion de lo enviado.
	// El ultimo turno solo (floor del estimador) da 8; con el historial
	// debe dar > 100.
	long := strings.Repeat("contexto previo del proyecto con detalles. ", 20)
	body := `{"model":"auto","messages":[` +
		`{"role":"user","content":"primera pregunta"},` +
		`{"role":"assistant","content":"` + long + `"},` +
		`{"role":"user","content":"y ahora?"}]}`
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}

	var resp chatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("respuesta no parsea: %v %s", err, rec.Body.String())
	}
	if resp.Usage.PromptTokens < 100 {
		t.Fatalf("prompt_tokens=%d ignora el historial (solo el ultimo turno): %s", resp.Usage.PromptTokens, rec.Body.String())
	}
}

// Control: un request de un solo turno conserva el estimado previo (el
// floor de 8 del estimador) - cero regresion en el camino corto.
func TestSingleTurnPromptTokensUnchanged(t *testing.T) {
	body := `{"model":"auto","messages":[{"role":"user","content":"hola"}]}`
	s := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), fmt.Sprintf(`"prompt_tokens":%d`, estimateTokens("hola"))) {
		t.Fatalf("prompt_tokens de un solo cambio respecto al estimado previo: %s", rec.Body.String())
	}
}
