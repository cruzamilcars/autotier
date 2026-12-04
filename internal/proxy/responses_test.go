package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// La Responses API es el estandar 2026 de los harnesses agenticos (Codex
// CLI). Antes /v1/responses caia en 404: ese trafico no ruteaba.
func TestResponsesStringInputParity(t *testing.T) {
	s := testServer()
	body := `{"model":"auto","max_output_tokens":64,"input":"refactor con tests"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("input string debio rutear, code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Status string `json:"status"`
		Model  string `json:"model"`
		Output []struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("respuesta no parsea: %v %s", err, rec.Body.String())
	}
	if resp.Status != "completed" || resp.Model == "" {
		t.Fatalf("status/model inesperado: %+v", resp)
	}
	if len(resp.Output) != 1 || resp.Output[0].Role != "assistant" ||
		len(resp.Output[0].Content) != 1 || resp.Output[0].Content[0].Type != "output_text" ||
		resp.Output[0].Content[0].Text == "" {
		t.Fatalf("output inesperado: %+v", resp.Output)
	}
	if resp.Usage.TotalTokens < resp.Usage.InputTokens+resp.Usage.OutputTokens {
		t.Fatalf("usage inconsistente: %+v", resp.Usage)
	}
	// Paridad con el path OpenAI: mismo prompt, mismo texto del mock.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"refactor con tests"}]}`))
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	var cc struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &cc)
	if resp.Output[0].Content[0].Text != cc.Choices[0].Message.Content {
		t.Fatalf("texto difiere del path OpenAI:\nresponses=%q\nchat=%q", resp.Output[0].Content[0].Text, cc.Choices[0].Message.Content)
	}
}

func TestResponsesInstructionsShiftTier(t *testing.T) {
	// instructions alimenta la senal como el system top-level: mismo prompt
	// con y sin instructions criticas no puede rutear igual.
	plain := `{"model":"auto","max_output_tokens":64,"input":"refactor con tests"}`
	withInstr := `{"model":"auto","max_output_tokens":64,"instructions":"Eres un arquitecto de seguridad en produccion; disena auth y razona el esquema completo.","input":"refactor con tests"}`
	s := testServer()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(plain))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"autotier_tier":"haiku-tier"`) {
		t.Fatalf("sin instructions debio ser haiku: code=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(withInstr))
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"autotier_tier":"frontier-tier"`) {
		t.Fatalf("instructions no mando la senal: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestResponsesArrayInputRolesAndImage(t *testing.T) {
	s := testServer()
	body := `{"model":"auto","max_output_tokens":64,"input":[` +
		`{"type":"message","role":"developer","content":"Contexto interno de ops"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"lista los archivos"},{"type":"input_image","image_url":"data:image/png;base64,iVBOR"}]},` +
		`{"type":"reasoning","summary":[]}` +
		`]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	// reasoning (item futuro) no rompe; imagen + texto rutea multimodal.
	if rec.Code != 200 {
		t.Fatalf("array con imagen/reasoning debio rutear, code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"[image]"`) && !strings.Contains(rec.Body.String(), `[image]`) {
		t.Fatalf("sentinela multimodal perdida: %s", rec.Body.String())
	}
}

func TestResponsesFunctionCallOutputAgentic(t *testing.T) {
	// Loop real de Codex CLI: user -> function_call -> function_call_output.
	s := testServer()
	body := `{"model":"auto","max_output_tokens":64,"tools":[{"type":"function","name":"shell"}],"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"refactor con tests"}]},` +
		`{"type":"function_call","call_id":"c1","name":"shell","arguments":"{\"cmd\":\"ls\"}"},` +
		`{"type":"function_call_output","call_id":"c1","output":"a.go b.go"}` +
		`]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("loop function_call debio rutear, code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"autotier_tier":"balanced-tier"`) {
		t.Fatalf("senal agentica no subio el tier: %s", rec.Body.String())
	}
}

func TestResponsesStreamWireFormat(t *testing.T) {
	s := testServer()
	body := `{"model":"auto","max_output_tokens":64,"stream":true,"input":"refactor con tests"}`

	// Referencia: mismo prompt sin stream.
	plain := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(strings.Replace(body, `"stream":true,`, "", 1)))
	pRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(pRec, plain)
	var ref struct {
		Output []struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(pRec.Body.Bytes(), &ref); err != nil || len(ref.Output) == 0 {
		t.Fatalf("referencia no parseo: %v %s", err, pRec.Body.String())
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("stream rompio: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content-type no SSE: %s", ct)
	}
	raw := rec.Body.String()
	if strings.Contains(raw, "[DONE]") {
		t.Fatalf("[DONE] es Chat Completions, no Responses: %s", raw)
	}
	want := []string{"response.created", "response.output_text.delta", "response.completed"}
	var got []string
	var text strings.Builder
	for _, block := range strings.Split(strings.TrimSpace(raw), "\n\n") {
		var ev, data string
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				ev = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				data = strings.TrimPrefix(line, "data: ")
			}
		}
		if ev == "" {
			t.Fatalf("evento sin nombre: %q", block)
		}
		if len(got) == 0 || got[len(got)-1] != ev {
			got = append(got, ev)
		}
		var payload struct {
			Type     string `json:"type"`
			Delta    string `json:"delta"`
			Response struct {
				Status string `json:"status"`
				Usage  struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
				} `json:"usage"`
			} `json:"response"`
		}
		_ = json.Unmarshal([]byte(data), &payload)
		switch ev {
		case "response.output_text.delta":
			text.WriteString(payload.Delta)
		case "response.completed":
			if payload.Response.Status != "completed" || payload.Response.Usage.OutputTokens <= 0 {
				t.Fatalf("response.completed sin usage: %s", data)
			}
		}
	}
	if len(got) != len(want) {
		t.Fatalf("secuencia de eventos: got=%v want=%v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("orden de eventos: got=%v want=%v", got, want)
		}
	}
	if text.String() != ref.Output[0].Content[0].Text {
		t.Fatalf("texto reensamblado difiere:\nstream=%q\nplain=%q", text.String(), ref.Output[0].Content[0].Text)
	}
}

func TestResponsesErrorShape(t *testing.T) {
	s := testServer()
	// Bad json -> 400 con forma {"error":{message,type}}, nunca texto plano.
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{no json"))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("bad json debio dar 400, code=%d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"error"`) || !strings.Contains(rec.Body.String(), `"message"`) {
		t.Fatalf("error sin forma Responses API: %s", rec.Body.String())
	}
}

func TestFlattenResponsesStringVsArray(t *testing.T) {
	flat, err := flattenResponses([]byte(`{"model":"auto","input":"hola"}`))
	if err != nil || len(flat.Messages) != 1 || flat.Messages[0].Content != "hola" {
		t.Fatalf("forma string cambio: %+v err=%v", flat, err)
	}
	flat, err = flattenResponses([]byte(`{"model":"auto","instructions":"sys","input":[{"type":"message","role":"developer","content":"dev rules"},{"type":"message","role":"user","content":"hola"}]}`))
	if err != nil {
		t.Fatalf("bloques rompieron: %v", err)
	}
	if len(flat.Messages) != 3 {
		t.Fatalf("mensajes: %+v", flat.Messages)
	}
	if flat.Messages[0].Role != "system" || flat.Messages[1].Role != "system" {
		t.Fatalf("instructions/developer debieron ser system: %+v", flat.Messages)
	}
}
