package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// La forma array de content es la que mandan Claude Code/Cline/Windsurf en
// cuanto hay imagen o tool use. Antes: 400 "bad json", trafico muerto.
func TestAnthropicArrayTextParity(t *testing.T) {
	for _, body := range []string{
		`{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":"lista los archivos"}]}`,
		`{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"lista los archivos"}]}]}`,
	} {
		s := testServer()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("code=%d body=%s input=%s", rec.Code, rec.Body.String(), body)
		}
		if !strings.Contains(rec.Body.String(), `"autotier_tier":"haiku-tier"`) {
			t.Fatalf("tier inesperado: %s input=%s", rec.Body.String(), body)
		}
	}
}

func TestAnthropicImageBlockRoutesMultimodal(t *testing.T) {
	s := testServer()
	body := `{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"lista los archivos"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBOR"}}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("bloque image debio rutear, code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAnthropicAgenticLoopShapes(t *testing.T) {
	// Vuelta real de agentic loop: assistant con tool_use, user con tool_result.
	s := testServer()
	body := `{"model":"auto","max_tokens":64,"messages":[` +
		`{"role":"user","content":[{"type":"text","text":"lista los archivos"}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"voy a listar"},{"type":"tool_use","id":"t1","name":"bash","input":{"cmd":"ls"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"a.go b.go"}]}` +
		`]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("tool_use/tool_result debio rutear, code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAnthropicSystemStringAndBlocks(t *testing.T) {
	for _, sys := range []string{
		`"system":"eres un asistente de codigo"`,
		`"system":[{"type":"text","text":"eres un asistente de codigo"}]`,
	} {
		s := testServer()
		body := `{"model":"auto","max_tokens":64,` + sys + `,"messages":[{"role":"user","content":"lista los archivos"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("system debio aceptarse, code=%d body=%s sys=%s", rec.Code, rec.Body.String(), sys)
		}
	}
}

func TestParseAnthropicContentSignals(t *testing.T) {
	c := parseAnthropicContent([]byte(`"hola"`))
	if c.Text != "hola" || c.HasImage {
		t.Fatalf("string mal: %+v", c)
	}
	c = parseAnthropicContent([]byte(`[{"type":"text","text":"a"},{"type":"text","text":"b"}]`))
	if c.Text != "a\nb" || c.HasImage {
		t.Fatalf("textos mal: %+v", c)
	}
	c = parseAnthropicContent([]byte(`[{"type":"text","text":"mira"},{"type":"image","source":{}}]`))
	if c.Text != "mira" || !c.HasImage {
		t.Fatalf("image sin senal: %+v", c)
	}
	// Bloques futuros/desconocidos se ignoran, no rompen (anti-obsolescencia).
	c = parseAnthropicContent([]byte(`[{"type":"text","text":"sigue"},{"type":"mcp_tool_use_nuevo","x":1}]`))
	if c.Text != "sigue" || c.HasImage {
		t.Fatalf("bloque futuro rompio: %+v", c)
	}
	if c := parseAnthropicContent(nil); c.Text != "" || c.HasImage {
		t.Fatalf("vacio mal: %+v", c)
	}
}

func TestFlattenAnthropicImageAndSystem(t *testing.T) {
	flat, err := flattenAnthropic([]byte(`{"model":"auto","system":"contexto de auth","messages":[{"role":"user","content":[{"type":"text","text":"revisa esto"},{"type":"image","source":{}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(flat.Messages) != 1 {
		t.Fatalf("mensajes: %+v", flat)
	}
	got := flat.Messages[0].Content
	if !strings.Contains(got, "System: contexto de auth") {
		t.Fatalf("system perdido: %q", got)
	}
	if !strings.Contains(got, "[image]") {
		t.Fatalf("sentinela multimodal perdida: %q", got)
	}
	// Sin bloques ni system: identico al path anterior (cero regresion).
	flat, err = flattenAnthropic([]byte(`{"model":"auto","messages":[{"role":"user","content":"hola"}]}`))
	if err != nil || len(flat.Messages) != 1 || flat.Messages[0].Content != "hola" {
		t.Fatalf("forma string cambio: %+v err=%v", flat, err)
	}
	if flat.HasTools {
		t.Fatalf("forma string marco tools: %+v", flat)
	}
}

// Paridad con OpenAI: tools top-level sube el tier igual que [image].
func TestAnthropicToolsTopLevelShiftsTier(t *testing.T) {
	plain := `{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":"refactor con tests"}]}`
	withTools := `{"model":"auto","max_tokens":64,"tools":[{"name":"bash","description":"run","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"refactor con tests"}]}`
	s := testServer()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(plain))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"autotier_tier":"haiku-tier"`) {
		t.Fatalf("sin tools debio ser haiku: code=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(withTools))
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("tools top-level rompio: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"autotier_tier":"balanced-tier"`) {
		t.Fatalf("tools no movio el tier: %s", rec.Body.String())
	}
}

func TestAnthropicToolLoopKeepsTaskSignal(t *testing.T) {
	// El loop real termina en un user que es SOLO tool_result (sin texto
	// tras aplanar). La tarea original debe seguir mandando (+ flag tools):
	// ni 400, ni haiku por senal vacia.
	s := testServer()
	body := `{"model":"auto","max_tokens":64,"messages":[` +
		`{"role":"user","content":[{"type":"text","text":"refactor con tests"}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"voy a listar"},{"type":"tool_use","id":"t1","name":"bash","input":{"cmd":"ls"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}` +
		`]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("tool_result final rompio: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"autotier_tier":"balanced-tier"`) {
		t.Fatalf("loop agentico no subio el tier: %s", rec.Body.String())
	}
}

func TestParseAnthropicToolsSignals(t *testing.T) {
	c := parseAnthropicContent([]byte(`[{"type":"text","text":"voy"},{"type":"tool_use","id":"t1","name":"bash"}]`))
	if c.Text != "voy" || !c.HasTools {
		t.Fatalf("tool_use sin senal: %+v", c)
	}
	c = parseAnthropicContent([]byte(`[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]`))
	if !c.HasTools {
		t.Fatalf("tool_result sin senal: %+v", c)
	}
	// Bloques futuros de agencia (mcp, ...) cuentan como tools sin romper.
	c = parseAnthropicContent([]byte(`[{"type":"text","text":"sigue"},{"type":"mcp_tool_use_nuevo","x":1}]`))
	if c.Text != "sigue" || !c.HasTools {
		t.Fatalf("bloque mcp futuro sin senal: %+v", c)
	}
	c = parseAnthropicContent([]byte(`[{"type":"text","text":"hola"}]`))
	if c.HasTools {
		t.Fatalf("texto simple marco tools: %+v", c)
	}
	// Campos nuevos de la API se aceptan aunque aun no se exploten.
	flat, err := flattenAnthropic([]byte(`{"model":"auto","max_tokens":64,"thinking":{"type":"enabled","budget_tokens":1000},"tool_choice":{"type":"auto"},"tools":[{"name":"bash"}],"messages":[{"role":"user","content":"hola"}]}`))
	if err != nil {
		t.Fatalf("campos nuevos rompieron: %v", err)
	}
	if !flat.HasTools {
		t.Fatalf("tools top-level perdido: %+v", flat)
	}
}
