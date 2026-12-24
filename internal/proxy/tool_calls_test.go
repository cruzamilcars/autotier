package proxy

// El agentic loop a traves del gateway: los tools del cliente viajan al
// upstream y los tool_calls de vuelta al cliente en los tres wire formats.
// Antes los campos se parseaban y se descartaban ("aceptados sin 400 aunque
// el flujo interno aun no los explote"): el modelo nunca veia las
// herramientas, los SDK esperaban finish_reason tool_calls en vano y los
// harnesses (mcp serve, agentes) se rompian en silencio.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// toolUpstream devuelve un chat.completion con un tool_call de ejemplo
// (forma OpenAI) y captura el body recibido para los asserts.
func toolUpstream(t *testing.T, gotBody *[]byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"up","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"cmd\":\"ls\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`))
	}))
}

// upBody es el parseo parcial del body que el gateway le manda al upstream.
type upBody struct {
	Tools []struct {
		Type     string `json:"type"`
		Function struct {
			Name       string          `json:"name"`
			Parameters json.RawMessage `json:"parameters"`
		} `json:"function"`
	} `json:"tools"`
	ToolChoice      json.RawMessage `json:"tool_choice"`
	ResponseFormat  json.RawMessage `json:"response_format"`
	ReasoningEffort json.RawMessage `json:"reasoning_effort"`
}

func TestOpenAIForwardsToolsToUpstream(t *testing.T) {
	var gotBody []byte
	upstream := toolUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	body := `{"model":"auto","messages":[{"role":"user","content":"hola"}],"tools":[{"type":"function","function":{"name":"bash","description":"run","parameters":{"type":"object"}}}],"tool_choice":"required","response_format":{"type":"json_object"},"reasoning_effort":"low"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}

	var up upBody
	if err := json.Unmarshal(gotBody, &up); err != nil {
		t.Fatalf("body del upstream no parsea: %v %s", err, gotBody)
	}
	if len(up.Tools) != 1 || up.Tools[0].Type != "function" || up.Tools[0].Function.Name != "bash" {
		t.Fatalf("tools no llegaron al upstream: %s", gotBody)
	}
	if string(up.ToolChoice) != `"required"` {
		t.Fatalf("tool_choice no llego: %s", gotBody)
	}
	if string(up.ResponseFormat) != `{"type":"json_object"}` {
		t.Fatalf("response_format no llego: %s", gotBody)
	}
	if string(up.ReasoningEffort) != `"low"` {
		t.Fatalf("reasoning_effort no llego: %s", gotBody)
	}

	var resp chatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Choices) == 0 {
		t.Fatalf("respuesta del cliente no parsea: %v %s", err, rec.Body.String())
	}
	if len(resp.Choices[0].Message.ToolCalls) == 0 {
		t.Fatalf("tool_calls perdidos de vuelta al cliente: %s", rec.Body.String())
	}
	if resp.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("finish_reason=%q, esperado tool_calls", resp.Choices[0].FinishReason)
	}
}

func TestOpenAIStreamReemitsToolCallChunks(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"id\":\"up\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"up\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"cmd\\\":\\\"ls\\\"}\"}}]},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"up\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		if f != nil {
			f.Flush()
		}
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	body := `{"model":"auto","stream":true,"messages":[{"role":"user","content":"hola"}],"tools":[{"type":"function","function":{"name":"bash"}}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("stream fallo: code=%d", rec.Code)
	}
	raw := rec.Body.String()
	if !strings.Contains(raw, `"tool_calls"`) || !strings.Contains(raw, `"id":"call_1"`) || !strings.Contains(raw, `"cmd`) {
		t.Fatalf("chunk de tool_calls no reemitido al cliente: %s", raw)
	}
	if !strings.Contains(raw, `"finish_reason":"tool_calls"`) {
		t.Fatalf("finish_reason tool_calls ausente en el cierre: %s", raw)
	}
}

func TestAnthropicToolsReachUpstreamAndComeBackAsToolUse(t *testing.T) {
	var gotBody []byte
	upstream := toolUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	body := `{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":"hola"}],"tools":[{"name":"bash","description":"run","input_schema":{"type":"object","properties":{"cmd":{"type":"string"}}}}],"tool_choice":{"type":"any"}}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// El upstream (dialecto OpenAI) recibio los tools traducidos.
	var up upBody
	if err := json.Unmarshal(gotBody, &up); err != nil {
		t.Fatalf("body del upstream no parsea: %v %s", err, gotBody)
	}
	if len(up.Tools) != 1 || up.Tools[0].Type != "function" || up.Tools[0].Function.Name != "bash" {
		t.Fatalf("tools anthropic no traducidos: %s", gotBody)
	}
	if !strings.Contains(string(up.Tools[0].Function.Parameters), "properties") {
		t.Fatalf("input_schema no mapeo a parameters: %s", gotBody)
	}
	if string(up.ToolChoice) != `"required"` {
		t.Fatalf("tool_choice any no traducido a required: %s", gotBody)
	}

	// La respuesta vuelve en wire format Anthropic.
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Name string `json:"name"`
			ID   string `json:"id"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("respuesta anthropic no parsea: %v %s", err, rec.Body.String())
	}
	if out.StopReason != "tool_use" {
		t.Fatalf("stop_reason=%q, esperado tool_use: %s", out.StopReason, rec.Body.String())
	}
	found := false
	for _, c := range out.Content {
		if c.Type == "tool_use" && c.Name == "bash" && c.ID != "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("bloque tool_use ausente: %s", rec.Body.String())
	}
}

func TestResponsesToolsReachUpstreamAndComeBackAsFunctionCall(t *testing.T) {
	var gotBody []byte
	upstream := toolUpstream(t, &gotBody)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	body := `{"model":"auto","input":"hola","tools":[{"type":"function","name":"bash","description":"run","parameters":{"type":"object"}}],"tool_choice":{"type":"function","name":"bash"}}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("request fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}

	var up upBody
	if err := json.Unmarshal(gotBody, &up); err != nil {
		t.Fatalf("body del upstream no parsea: %v %s", err, gotBody)
	}
	if len(up.Tools) != 1 || up.Tools[0].Function.Name != "bash" {
		t.Fatalf("tools de Responses no traducidos: %s", gotBody)
	}
	if !strings.Contains(string(up.ToolChoice), `"function":{"name":"bash"`) {
		t.Fatalf("tool_choice de Responses no traducido: %s", gotBody)
	}

	var out struct {
		Output []struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			CallID    string `json:"call_id"`
			Arguments string `json:"arguments"`
		} `json:"output"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("respuesta responses no parsea: %v %s", err, rec.Body.String())
	}
	found := false
	for _, it := range out.Output {
		if it.Type == "function_call" && it.Name == "bash" && it.CallID != "" {
			found = true
		}
	}
	if !found {
		t.Fatalf("item function_call ausente en output: %s", rec.Body.String())
	}
}

func TestFlattenAnthropicTranslatesToolsToOpenAI(t *testing.T) {
	flat, err := flattenAnthropic([]byte(`{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":"hola"}],"tools":[{"name":"bash","description":"run","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"}}`))
	if err != nil {
		t.Fatalf("flatten fallo: %v", err)
	}
	if len(flat.Tools) == 0 {
		t.Fatalf("flat.Tools vacio: el flatten nunca lo llenaba")
	}
	var tools []struct {
		Type     string `json:"type"`
		Function struct {
			Name       string          `json:"name"`
			Parameters json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
	if err := json.Unmarshal(flat.Tools, &tools); err != nil || len(tools) != 1 {
		t.Fatalf("tools sin dialecto OpenAI: %v %s", err, flat.Tools)
	}
	if tools[0].Type != "function" || tools[0].Function.Name != "bash" {
		t.Fatalf("wrapper function malformado: %s", flat.Tools)
	}
	if !strings.Contains(string(tools[0].Function.Parameters), "object") {
		t.Fatalf("input_schema no mapeo a parameters: %s", flat.Tools)
	}
	if string(flat.ToolChoice) != `"required"` {
		t.Fatalf("tool_choice any -> required, got %s", flat.ToolChoice)
	}
}

func TestFlattenResponsesTranslatesToolsToOpenAI(t *testing.T) {
	flat, err := flattenResponses([]byte(`{"model":"auto","input":"hola","tools":[{"type":"function","name":"bash","parameters":{"type":"object"}}],"tool_choice":{"type":"function","name":"bash"}}`))
	if err != nil {
		t.Fatalf("flatten fallo: %v", err)
	}
	var tools []struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(flat.Tools, &tools); err != nil || len(tools) != 1 || tools[0].Function.Name != "bash" {
		t.Fatalf("tools de Responses sin dialecto OpenAI: %v %s", err, flat.Tools)
	}
	var tc struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(flat.ToolChoice, &tc); err != nil || tc.Function.Name != "bash" {
		t.Fatalf("tool_choice flat no traducido: %v %s", err, flat.ToolChoice)
	}
}

func TestUpstreamPayloadSkipsAbsentFields(t *testing.T) {
	p := upstreamPayload("m", "p", 10, false, nil)
	for _, k := range []string{"tools", "tool_choice", "response_format", "reasoning_effort"} {
		if _, ok := p[k]; ok {
			t.Fatalf("campo %q aparece en el payload sin venir del cliente", k)
		}
	}
	if p["stream"] != false {
		t.Fatalf("stream debio ser false en non-stream: %v", p["stream"])
	}
}
