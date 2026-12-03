package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// El path OpenAI lo sirven mas harnesses que el Anthropic (Cursor, Aider,
// Codex CLI, Windsurf Cascade, Kimi/OpenRouter): el array de partes es la
// forma real que mandan en cuanto hay imagen. Antes: 400 "bad json",
// trafico multimodal muerto.
func TestChatArrayTextParity(t *testing.T) {
	for _, body := range []string{
		`{"model":"auto","messages":[{"role":"user","content":"lista los archivos"}]}`,
		`{"model":"auto","messages":[{"role":"user","content":[{"type":"text","text":"lista los archivos"}]}]}`,
	} {
		s := testServer()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("code=%d body=%s input=%s", rec.Code, rec.Body.String(), body)
		}
		if !strings.Contains(rec.Body.String(), `"tier":"haiku-tier"`) {
			t.Fatalf("tier inesperado: %s input=%s", rec.Body.String(), body)
		}
	}
}

func TestChatImageURLPartShiftsTier(t *testing.T) {
	// "refactor con tests" roza el techo de haiku (0.35): la senal
	// multimodal (+0.15) debe subirlo a balanced, igual que en Anthropic.
	strForm := `{"model":"auto","messages":[{"role":"user","content":"refactor con tests"}]}`
	arrForm := `{"model":"auto","messages":[{"role":"user","content":[{"type":"text","text":"refactor con tests"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBOR"}}]}]}`
	s := testServer()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(strForm))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"tier":"haiku-tier"`) {
		t.Fatalf("string debio rutear haiku: code=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(arrForm))
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("array con image_url debio rutear, code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"tier":"balanced-tier"`) {
		t.Fatalf("image_url no movio el tier: %s", rec.Body.String())
	}
}

func TestChatImageURLPayloadNotCountedAsTokens(t *testing.T) {
	// El base64 de image_url no es texto: no debe inflar prompt_tokens
	// (4000 chars de imagen seguirian costando lo del texto "hola").
	big := strings.Repeat("A", 4000)
	body := `{"model":"auto","messages":[{"role":"user","content":[{"type":"text","text":"hola"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + big + `"}}]}]}`
	s := testServer()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"prompt_tokens":8`) {
		t.Fatalf("base64 conto como tokens: %s", rec.Body.String())
	}
}

func TestChatUnknownPartIgnored(t *testing.T) {
	// Partes futuras (input_audio, ...) se ignoran: el texto disponible
	// decide, igual que en el path Anthropic.
	body := `{"model":"auto","messages":[{"role":"user","content":[{"type":"text","text":"lista los archivos"},{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}},{"type":"futura_desconocida","x":1}]}]}`
	s := testServer()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("parte futura rompio: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"tier":"haiku-tier"`) {
		t.Fatalf("tier inesperado: %s", rec.Body.String())
	}
}

func TestChatSystemRoleFeedsClassifier(t *testing.T) {
	// Paridad con system top-level de Anthropic: el contexto critico en
	// system + user trivial rutea frontera; sin system, barato.
	withSys := `{"model":"auto","messages":[{"role":"system","content":"Eres auditor de seguridad: threat model de auth y migracion"},{"role":"user","content":"revisa esto"}]}`
	withoutSys := `{"model":"auto","messages":[{"role":"user","content":"revisa esto"}]}`
	s := testServer()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(withoutSys))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"tier":"haiku-tier"`) {
		t.Fatalf("sin system debio ser haiku: code=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(withSys))
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"tier":"frontier-tier"`) {
		t.Fatalf("system critico no subio el tier: %s", rec.Body.String())
	}
}

func TestParseOpenAIContentSignals(t *testing.T) {
	c := parseOpenAIContent([]byte(`"hola"`))
	if c.Text != "hola" || c.HasImage {
		t.Fatalf("string mal: %+v", c)
	}
	c = parseOpenAIContent([]byte(`[{"type":"text","text":"a"},{"type":"text","text":"b"}]`))
	if c.Text != "a\nb" || c.HasImage {
		t.Fatalf("textos mal: %+v", c)
	}
	c = parseOpenAIContent([]byte(`[{"type":"text","text":"mira"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBOR"}}]`))
	if c.Text != "mira" || !c.HasImage {
		t.Fatalf("image_url sin senal: %+v", c)
	}
	c = parseOpenAIContent([]byte(`[{"type":"text","text":"mira"},{"type":"image_url","image_url":"https://x/y.png"}]`))
	if c.Text != "mira" || !c.HasImage {
		t.Fatalf("image_url string sin senal: %+v", c)
	}
	// Partes futuras/desconocidas se ignoran, no rompen (anti-obsolescencia).
	c = parseOpenAIContent([]byte(`[{"type":"text","text":"sigue"},{"type":"input_audio_nuevo","x":1}]`))
	if c.Text != "sigue" || c.HasImage {
		t.Fatalf("parte futura rompio: %+v", c)
	}
	if c := parseOpenAIContent(nil); c.Text != "" || c.HasImage {
		t.Fatalf("vacio mal: %+v", c)
	}
}

func TestSystemTextJoins(t *testing.T) {
	ms := []chatMessage{
		{Role: "system", Content: "ctx uno"},
		{Role: "user", Content: "hola"},
		{Role: "system", Content: "ctx dos"},
	}
	if got := systemText(ms); got != "ctx uno\nctx dos" {
		t.Fatalf("system mal: %q", got)
	}
	if got := systemText([]chatMessage{{Role: "user", Content: "hola"}}); got != "" {
		t.Fatalf("sin system debio ser vacio: %q", got)
	}
}

// El trafico con tools es el dominante de 2026 (loops de Cursor, Cline,
// Codex CLI, Windsurf): "refactor con tests" roza el techo de haiku y las
// herramientas deben subirlo a balanced, igual que hace [image].
func TestChatToolsTopLevelShiftsTier(t *testing.T) {
	plain := `{"model":"auto","messages":[{"role":"user","content":"refactor con tests"}]}`
	withTools := `{"model":"auto","messages":[{"role":"user","content":"refactor con tests"}],"tools":[{"type":"function","function":{"name":"bash","description":"run"}}]}`
	s := testServer()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(plain))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"tier":"haiku-tier"`) {
		t.Fatalf("sin tools debio ser haiku: code=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(withTools))
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("tools top-level rompio: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"tier":"balanced-tier"`) {
		t.Fatalf("tools no movio el tier: %s", rec.Body.String())
	}
}

func TestChatToolCallsMessagesShiftTier(t *testing.T) {
	// Forma real del loop OpenAI: assistant con tool_calls + mensaje
	// role=tool con el resultado. Todo debe rutear, no 400.
	body := `{"model":"auto","messages":[` +
		`{"role":"user","content":"refactor con tests"},` +
		`{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"c1","content":"ok"}],` +
		`"tools":[{"type":"function","function":{"name":"bash"}}]}`
	s := testServer()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("tool_calls/role=tool rompio: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"tier":"balanced-tier"`) {
		t.Fatalf("loop con tools no subio el tier: %s", rec.Body.String())
	}
}

func TestChatMaxCompletionTokensBudget(t *testing.T) {
	// max_tokens esta deprecado: los SDKs nuevos mandan
	// max_completion_tokens. Ignorarlo subestima el costo y el techo
	// max-cost no muerde. Mismo prompt: chico cabe, grande excede.
	small := `{"model":"auto","max_tokens":16,"messages":[{"role":"user","content":"lista los archivos"}]}`
	big := `{"model":"auto","max_completion_tokens":32000,"messages":[{"role":"user","content":"lista los archivos"}]}`
	srv := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", MaxCostUSD: 0.001})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(small))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"budget_exceeded":false`) {
		t.Fatalf("max_tokens chico debio caber: code=%d body=%s", rec.Code, rec.Body.String())
	}
	srv2 := New(Config{Mock: true, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", MaxCostUSD: 0.001})
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(big))
	rec = httptest.NewRecorder()
	srv2.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("max_completion_tokens rompio: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"budget_exceeded":true`) {
		t.Fatalf("max_completion_tokens grande debio exceder: %s", rec.Body.String())
	}
}

func TestParseOpenAIToolsSignals(t *testing.T) {
	var m chatMessage
	if err := json.Unmarshal([]byte(`{"role":"assistant","content":"","tool_calls":[{"id":"c1"}]}`), &m); err != nil || !m.HasTools {
		t.Fatalf("tool_calls sin senal: %+v err=%v", m, err)
	}
	if err := json.Unmarshal([]byte(`{"role":"tool","tool_call_id":"c1","content":"ok"}`), &m); err != nil || !m.HasTools {
		t.Fatalf("role=tool sin senal: %+v err=%v", m, err)
	}
	m = chatMessage{}
	if err := json.Unmarshal([]byte(`{"role":"user","content":"hola"}`), &m); err != nil || m.HasTools {
		t.Fatalf("user simple marco tools: %+v err=%v", m, err)
	}
	// Dialectos que embeben tool_use en el array de partes: flag, no 400.
	c := parseOpenAIContent([]byte(`[{"type":"text","text":"sigue"},{"type":"tool_use_nuevo","x":1}]`))
	if c.Text != "sigue" || !c.HasTools {
		t.Fatalf("parte tool futura sin senal: %+v", c)
	}
	// Campos nuevos de la API se aceptan aunque aun no se exploten.
	var r chatRequest
	body := `{"model":"auto","max_completion_tokens":100,"tool_choice":"auto","reasoning_effort":"high","response_format":{"type":"json_object"},"messages":[{"role":"user","content":"hola"}]}`
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("campos nuevos rompieron: %v", err)
	}
	if r.MaxCompletionTokens != 100 || effectiveOutTokens(r) != 100 {
		t.Fatalf("max_completion_tokens no manda: %+v", r)
	}
	r.MaxCompletionTokens = 0
	r.MaxTokens = 16
	if effectiveOutTokens(r) != 16 {
		t.Fatalf("fallback a max_tokens roto: %+v", r)
	}
	if nonEmptyArray(nil) || nonEmptyArray([]byte(`null`)) || nonEmptyArray([]byte(`[]`)) || !nonEmptyArray([]byte(`[{"a":1}]`)) {
		t.Fatalf("nonEmptyArray mal")
	}
}
