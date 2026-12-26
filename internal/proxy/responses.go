package proxy

// Compatibilidad con la OpenAI Responses API (POST /v1/responses,
// platform.openai.com/docs/api-reference/responses): el estandar de los
// harnesses agenticos 2026 (Codex CLI migró Chat Completions -> Responses;
// GPT-5.x y SDKs nuevos lo usan por defecto). Antes ese trafico no tenia
// endpoint y caia en 404: no ruteaba, ni gratis ni de pago.
//
// Mapeo (paridad con los paths OpenAI/Anthropic ya cerrados):
//   - input string | array de items. Items "message" con role
//     user/assistant/system/developer (developer -> system) y content string
//     o partes (input_text/output_text tienen text; input_image activa la
//     sentinela "[image]" del clasificador).
//   - instructions (string o bloques) alimenta dominio/complejidad igual que
//     el system top-level de /v1/messages.
//   - items function_call / function_call_output / mcp_* cuentan como senal
//     agentica (HasTools) sin mezclar su texto en la senal (salidas enormes
//     inflarian tokens y cache).
//   - items futuros/unknown (reasoning, item_reference, ...) se ignoran sin
//     400: anti-obsolescencia ante extensiones de la API.
//   - max_output_tokens -> presupuesto interno (mismo papel que
//     max_completion_tokens).
//   - stream:true emite el wire format de Responses SSE
//     (response.created -> response.output_text.delta* -> response.completed,
//     con linea event: por frame). El upstream se consume completo antes de
//     emitir (la senal de routing se decide pre-request): wire-compatible,
//     no reduce TTFT todavia.
//
// Solo stdlib, sin deps nuevas: el go.mod no se toca.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// flattenResponses convierte el body de /v1/responses al chatRequest interno.
// responsesToolsToOpenAI traduce los tools de la Responses API (forma
// flat: {type:"function", name, description, parameters}) al wrapper de
// /chat/completions ({type:"function", function:{...}}). Herramientas no
// function (web_search, etc.) no existen en chat/completions: se
// descartan. Forma rara -> nil.
func responsesToolsToOpenAI(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var in []struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	}
	if err := json.Unmarshal(raw, &in); err != nil || len(in) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(in))
	for _, t := range in {
		if t.Type != "" && t.Type != "function" {
			continue
		}
		if t.Name == "" {
			continue
		}
		fn := map[string]any{"name": t.Name}
		if t.Description != "" {
			fn["description"] = t.Description
		}
		if len(t.Parameters) > 0 {
			fn["parameters"] = t.Parameters
		}
		out = append(out, map[string]any{"type": "function", "function": fn})
	}
	if len(out) == 0 {
		return nil
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return b
}

// responsesToolChoiceToOpenAI: strings identicos en ambos dialectos;
// {type:"function", name} (flat) -> {type:"function", function:{name}}.
func responsesToolChoiceToOpenAI(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "auto" || s == "none" || s == "required" {
			return raw
		}
		return nil
	}
	var obj struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil || obj.Type != "function" || obj.Name == "" {
		return nil
	}
	b, err := json.Marshal(map[string]any{
		"type":     "function",
		"function": map[string]string{"name": obj.Name},
	})
	if err != nil {
		return nil
	}
	return b
}

func flattenResponses(body []byte) (chatRequest, error) {
	var in struct {
		Model           string          `json:"model"`
		MaxOutputTokens int             `json:"max_output_tokens"`
		Instructions    json.RawMessage `json:"instructions"`
		Stream          bool            `json:"stream"`
		Tools           json.RawMessage `json:"tools"`
		ToolChoice      json.RawMessage `json:"tool_choice"`
		// Extensiones autotier (paridad con los otros paths; no existen en
		// la API oficial pero los harnesses internos ya las mandan).
		Agent       string `json:"agent,omitempty"`
		Pin         string `json:"pin,omitempty"`
		Deny        string `json:"deny,omitempty"`
		TestsFailed bool   `json:"tests_failed,omitempty"`
		// Muestreo (dialecto Responses): temperature (0-2) y top_p (0-1)
		// existen en create response segun la referencia oficial.
		Temperature json.RawMessage `json:"temperature,omitempty"`
		TopP        json.RawMessage `json:"top_p,omitempty"`
		Input       json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return chatRequest{}, err
	}
	out := chatRequest{
		Model: in.Model, MaxTokens: in.MaxOutputTokens,
		Agent: in.Agent, Pin: in.Pin, Deny: in.Deny,
		TestsFailed: in.TestsFailed, Stream: in.Stream,
		HasTools: nonEmptyArray(in.Tools),
		// Traducidos al dialecto OpenAI (upstream /chat/completions): el
		// campo existia pero este flatten nunca lo llenaba.
		Tools:       responsesToolsToOpenAI(in.Tools),
		ToolChoice:  responsesToolChoiceToOpenAI(in.ToolChoice),
		Temperature: in.Temperature,
		TopP:        in.TopP,
	}

	// instructions: string o bloques {text} (input_text). Van al principio
	// del primer mensaje como "System: ..." (paridad systemText).
	if sys := parseAnthropicContent(in.Instructions); strings.TrimSpace(sys.Text) != "" {
		out.Messages = append(out.Messages, chatMessage{Role: "system", Content: sys.Text})
	}

	anyImage := false
	// input string = un solo mensaje de usuario.
	if len(bytes.TrimSpace(in.Input)) > 0 && string(bytes.TrimSpace(in.Input))[0] == '"' {
		var s string
		if err := json.Unmarshal(in.Input, &s); err != nil {
			return chatRequest{}, err
		}
		out.Messages = append(out.Messages, chatMessage{Role: "user", Content: s})
		return finishResponses(out, anyImage), nil
	}

	var items []struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if len(bytes.TrimSpace(in.Input)) > 0 && string(bytes.TrimSpace(in.Input)) != "null" {
		if err := json.Unmarshal(in.Input, &items); err != nil {
			return chatRequest{}, err
		}
	}
	for _, it := range items {
		switch {
		case it.Type == "function_call" || it.Type == "function_call_output" ||
			strings.Contains(strings.ToLower(it.Type), "mcp"):
			// Senal agentica; el texto de salidas de herramientas NO entra en
			// la senal (paridad con tool_result en /v1/messages).
			out.HasTools = true
			continue
		case it.Type == "" || it.Type == "message":
			role := strings.ToLower(it.Role)
			if role == "developer" {
				role = "system"
			}
			if role == "" {
				role = "user"
			}
			c := parseResponsesContent(it.Content)
			if c.HasImage {
				anyImage = true
			}
			if c.HasTools {
				out.HasTools = true
			}
			out.Messages = append(out.Messages, chatMessage{Role: role, Content: c.Text})
		default:
			// reasoning, item_reference, bloques futuros: ignorar sin 400.
			continue
		}
	}
	return finishResponses(out, anyImage), nil
}

// finishResponses coloca la sentinela multimodal como en el resto de paths:
// handleChat clasifica por la senal (system + ultimo texto de usuario), asi
// que el "[image]" debe llegar al ultimo mensaje de usuario.
func finishResponses(out chatRequest, anyImage bool) chatRequest {
	if !anyImage {
		return out
	}
	target := -1
	for i := len(out.Messages) - 1; i >= 0; i-- {
		if out.Messages[i].Role == "user" {
			target = i
			break
		}
	}
	if target < 0 && len(out.Messages) > 0 {
		target = len(out.Messages) - 1
	}
	if target >= 0 && !strings.Contains(out.Messages[target].Content, "[image]") {
		out.Messages[target].Content += " [image]"
	}
	return out
}

// parseResponsesContent acepta content string o array de partes tipadas:
// input_text/output_text/text llevan text; input_image activa la senal
// multimodal; refusal y partes futuras se ignoran sin fallar.
func parseResponsesContent(raw json.RawMessage) anthropicContent {
	var out anthropicContent
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return out
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		out.Text = s
		return out
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		// Forma desconocida: no romper el ruteo por el content.
		return out
	}
	var sb strings.Builder
	for _, p := range parts {
		switch {
		case p.Type == "input_image":
			out.HasImage = true
		case p.Type == "input_text" || p.Type == "output_text" || p.Type == "text":
			sb.WriteString(p.Text)
		default:
			// refusal, summary_text, partes futuras: ignorar.
		}
	}
	out.Text = sb.String()
	return out
}

// handleResponses sirve POST /v1/responses traduciendo al flujo interno.
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeResponsesError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
		return
	}
	b, err := readRequestBody(r)
	if err == errBodyTooLarge {
		writeResponsesError(w, http.StatusRequestEntityTooLarge, "request body too large", "invalid_request_error")
		return
	}
	if err != nil {
		writeResponsesError(w, http.StatusBadRequest, "bad body", "invalid_request_error")
		return
	}
	flat, err := flattenResponses(b)
	if err != nil {
		writeResponsesError(w, http.StatusBadRequest, "bad json", "invalid_request_error")
		return
	}
	// El sub-request SIEMPRE va sin stream: se captura el JSON completo y
	// luego se re-emite en el wire format que pida el cliente.
	sub, _ := json.Marshal(chatRequest{
		Model: flat.Model, Messages: flat.Messages, MaxTokens: flat.MaxTokens,
		Agent: flat.Agent, Pin: flat.Pin, Deny: flat.Deny,
		TestsFailed: flat.TestsFailed, HasTools: flat.HasTools,
		Tools: flat.Tools, ToolChoice: flat.ToolChoice,
		Temperature: flat.Temperature, TopP: flat.TopP,
	})
	r2, _ := http.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(sub))
	r2.Header = r.Header
	rec := &captureWriter{header: http.Header{}}
	s.handleChat(rec, r2)
	if rec.status >= 400 {
		msg := strings.TrimSpace(rec.body.String())
		if flat.Stream {
			writeResponsesStreamError(w, rec.status, msg)
			return
		}
		writeResponsesError(w, rec.status, msg, "api_error")
		return
	}
	var cr chatResponse
	if err := json.Unmarshal(rec.body.Bytes(), &cr); err != nil || len(cr.Choices) == 0 {
		if flat.Stream {
			writeResponsesStreamError(w, http.StatusBadGateway, "autotier error")
			return
		}
		writeResponsesError(w, http.StatusBadGateway, "autotier error", "api_error")
		return
	}
	// Replicar los headers de decision del sub-response al cliente real.
	setAutotierHeaders(w, cr, false)
	if flat.Stream {
		writeResponsesSSE(w, cr)
		return
	}
	writeResponsesJSON(w, cr)
}

// responseOutputItems: items de output (mensaje + function_call) comunes
// al payload no-stream y a los eventos del stream. Con tool_calls la
// respuesta ya no es solo texto: el SDK necesita los items function_call
// para disparar el loop agentic.
func responseOutputItems(cr chatResponse) []map[string]any {
	text := cr.Choices[0].Message.Content
	toolCalls := parseToolCalls(cr.Choices[0].Message.ToolCalls)
	out := []map[string]any{}
	if text != "" || len(toolCalls) == 0 {
		out = append(out, map[string]any{
			"id": "msg_autotier", "type": "message", "status": "completed",
			"role": "assistant",
			"content": []map[string]any{{
				"type": "output_text", "text": text, "annotations": []any{},
			}},
		})
	}
	for i, tc := range toolCalls {
		out = append(out, map[string]any{
			"id": fmt.Sprintf("fc_autotier_%d", i), "type": "function_call",
			"call_id": toolCallID(tc, i), "name": tc.Function.Name,
			"arguments": tc.Function.Arguments, "status": "completed",
		})
	}
	return out
}

// responsesPayload arma el objeto "response" (no-stream y base del stream).
func responsesPayload(cr chatResponse) map[string]any {
	inT, outT := cr.Usage.PromptTokens, cr.Usage.CompletionTokens
	return map[string]any{
		"id":            "resp_autotier",
		"object":        "response",
		"created_at":    time.Now().Unix(),
		"status":        "completed",
		"model":         cr.Router.Model,
		"output":        responseOutputItems(cr),
		"usage":         map[string]int{"input_tokens": inT, "output_tokens": outT, "total_tokens": inT + outT},
		"autotier_tier": cr.Router.Tier,
	}
}

func writeResponsesJSON(w http.ResponseWriter, cr chatResponse) {
	writeJSON(w, responsesPayload(cr))
}

// writeResponsesSSE emite el wire format de streaming de la Responses API:
// response.created -> response.output_text.delta* -> response.completed.
// El SDK exige la linea "event:"; sin ella no reconoce los frames.
func writeResponsesSSE(w http.ResponseWriter, cr chatResponse) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	emit := func(event string, v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	created := map[string]any{
		"type": "response.created",
		"response": map[string]any{
			"id": "resp_autotier", "object": "response", "status": "in_progress",
			"model": cr.Router.Model, "output": []any{},
		},
	}
	emit("response.created", created)
	items := responseOutputItems(cr)
	for outputIndex, item := range items {
		switch item["type"] {
		case "message":
			text := cr.Choices[0].Message.Content
			runes := []rune(text)
			n := len(runes)
			parts := 8
			if n < parts {
				parts = 1
			}
			for i := 0; i < parts; i++ {
				chunk := string(runes[i*n/parts : (i+1)*n/parts])
				if chunk == "" {
					continue
				}
				emit("response.output_text.delta", map[string]any{
					"type": "response.output_text.delta", "item_id": "msg_autotier",
					"output_index": outputIndex, "content_index": 0, "delta": chunk,
				})
			}
		case "function_call":
			// Eventos del ciclo completo de un function_call: added ->
			// arguments delta/done -> item done (los SDK los exigen en
			// ese orden para disparar el loop agentic).
			itemID, _ := item["id"].(string)
			args, _ := item["arguments"].(string)
			emit("response.output_item.added", map[string]any{
				"type": "response.output_item.added", "output_index": outputIndex,
				"item": map[string]any{
					"id": itemID, "type": "function_call", "status": "in_progress",
					"call_id": item["call_id"], "name": item["name"], "arguments": "",
				},
			})
			emit("response.function_call_arguments.delta", map[string]any{
				"type": "response.function_call_arguments.delta", "item_id": itemID,
				"output_index": outputIndex, "delta": args,
			})
			emit("response.function_call_arguments.done", map[string]any{
				"type": "response.function_call_arguments.done", "item_id": itemID,
				"output_index": outputIndex, "arguments": args,
			})
			emit("response.output_item.done", map[string]any{
				"type": "response.output_item.done", "output_index": outputIndex,
				"item": item,
			})
		}
	}
	emit("response.completed", map[string]any{
		"type": "response.completed", "response": responsesPayload(cr),
	})
}

// writeResponsesError responde errores en la forma de la Responses API:
// {"error": {"message", "type"}}; un texto plano romperia el SDK.
func writeResponsesError(w http.ResponseWriter, status int, msg, typ string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"message": msg, "type": typ},
	})
}

// writeResponsesStreamError emite el error como response.failed en SSE
// (la forma que espera un cliente ya en modo stream).
func writeResponsesStreamError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(status)
	b, _ := json.Marshal(map[string]any{
		"type": "response.failed",
		"response": map[string]any{
			"id": "resp_autotier", "object": "response", "status": "failed",
			"error": map[string]string{"code": "api_error", "message": msg},
		},
	})
	fmt.Fprintf(w, "event: response.failed\ndata: %s\n\n", b)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
