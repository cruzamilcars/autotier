package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Compatibilidad con el wire format real de la API Anthropic Messages
// (docs.anthropic.com/en/api/messages): cada message.content puede ser un
// string (atajo de un bloque text) o un array de bloques tipados (text,
// image, document, tool_use, tool_result...). Los harnesses (Claude Code,
// Cline, Windsurf) mandan la forma array siempre que hay imagen o tool use;
// antes eso devolvia 400 "bad json" y ese trafico no ruteaba.
//
// system tambien viaja top-level (string o array): se antepone al texto para
// clasificar dominio/complejidad con el contexto real del request.
//
// Solo stdlib, sin deps nuevas: el go.mod no se toca.

// anthropicContent es el texto aplanado + senales de un content.
type anthropicContent struct {
	Text     string
	HasImage bool
	HasTools bool
}

// parseAnthropicContent acepta string o []bloques. Bloques desconocidos o
// futuros se ignoran sin fallar: anti-obsolescencia ante extensiones de la
// API (manana puede llegar un block type nuevo y el router debe seguir
// decidiendo con el texto disponible, no 400).
func parseAnthropicContent(raw json.RawMessage) anthropicContent {
	var out anthropicContent
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return out
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		out.Text = s
		return out
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return out
	}
	var sb strings.Builder
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(b.Text)
		case "image", "document":
			out.HasImage = true
		default:
			// tool_use / tool_result / mcp_tool_use_* / bloques futuros de
			// agencia: viajan como flag, no rompen el ruteo. El texto de
			// tool_result (listados, errores) NO se mezcla en la senal: son
			// salidas de herramienta, a veces enormes, que inflarian tokens
			// estimados y desestabilizarian el cache; la tarea la da el
			// ultimo texto de usuario (ver lastUserText).
			if strings.Contains(strings.ToLower(b.Type), "tool") ||
				strings.Contains(strings.ToLower(b.Type), "mcp") {
				out.HasTools = true
			}
		}
	}
	out.Text = sb.String()
	return out
}

// flattenAnthropic convierte el body de /v1/messages al chatRequest interno:
// aplana bloques a texto, propaga la senal multimodal con la misma sentinela
// "[image]" que ya entiende el path OpenAI (paridad: el clasificador ve lo
// mismo venga de donde venga) y antepone system al primer texto de usuario.
// Sin bloques ni system el resultado es identico al path anterior.
func flattenAnthropic(body []byte) (chatRequest, error) {
	var in struct {
		Model       string          `json:"model"`
		MaxTokens   int             `json:"max_tokens"`
		Agent       string          `json:"agent,omitempty"`
		Pin         string          `json:"pin,omitempty"`
		Deny        string          `json:"deny,omitempty"`
		TestsFailed bool            `json:"tests_failed,omitempty"`
		Stream      bool            `json:"stream,omitempty"`
		System      json.RawMessage `json:"system"`
		// Aceptados sin 400 aunque el flujo interno aun no los explote:
		// anti-obsolescencia ante la API real (tools del agentic loop,
		// thinking de razonamiento, tool_choice del harness).
		Tools      json.RawMessage `json:"tools,omitempty"`
		Thinking   json.RawMessage `json:"thinking,omitempty"`
		ToolChoice json.RawMessage `json:"tool_choice,omitempty"`
		Messages   []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return chatRequest{}, err
	}
	out := chatRequest{
		Model: in.Model, MaxTokens: in.MaxTokens,
		Agent: in.Agent, Pin: in.Pin, Deny: in.Deny,
		TestsFailed: in.TestsFailed, Stream: in.Stream,
	}
	anyImage := false
	anyTools := nonEmptyArray(in.Tools)
	for _, m := range in.Messages {
		c := parseAnthropicContent(m.Content)
		if c.HasImage {
			anyImage = true
		}
		if c.HasTools {
			anyTools = true
		}
		out.Messages = append(out.Messages, chatMessage{Role: m.Role, Content: c.Text, HasTools: c.HasTools})
	}
	out.HasTools = anyTools
	if sys := parseAnthropicContent(in.System); strings.TrimSpace(sys.Text) != "" {
		placed := false
		for i := range out.Messages {
			if out.Messages[i].Role == "user" {
				out.Messages[i].Content = "System: " + sys.Text + "\n\n" + out.Messages[i].Content
				placed = true
				break
			}
		}
		if !placed && len(out.Messages) > 0 {
			// Sin mensaje user (solo tool/assistant): el system va al primero.
			out.Messages[0].Content = "System: " + sys.Text + "\n\n" + out.Messages[0].Content
		}
		if sys.HasImage {
			anyImage = true
		}
	}
	if anyImage {
		// La sentinela la consume handleChat igual que en OpenAI
		// ("[image]"/"screenshot" -> hasImage -> +0.15 complejidad).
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
	}
	return out, nil
}

// writeAnthropicSSE emite la respuesta de /v1/messages en el wire format de
// streaming de Anthropic (docs.anthropic.com/en/api/messages-streaming):
// message_start -> content_block_start -> content_block_delta* ->
// content_block_stop -> message_delta -> message_stop.
//
// Antes, con "stream": true, el handler devolvia un JSON plano (el flag se
// perdia al aplanar al chatRequest interno): los SDK de Anthropic —Claude
// Code, Cline, SDK Python/TS— esperan SSE y se quedaban colgados o fallaban
// al parsear. Emitir los eventos con nombre (linea "event:") es obligatorio:
// sin ella el SDK no reconoce los frames.
func writeAnthropicSSE(w http.ResponseWriter, model, text string, inTokens, outTokens int) {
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
	emit("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": "msg_autotier", "type": "message", "role": "assistant",
			"model": model, "content": []any{},
			"stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]int{"input_tokens": inTokens, "output_tokens": 0},
		},
	})
	emit("content_block_start", map[string]any{
		"type": "content_block_start", "index": 0,
		"content_block": map[string]any{"type": "text", "text": ""},
	})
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
		emit("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": chunk},
		})
	}
	emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	emit("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
		"usage": map[string]int{"output_tokens": outTokens},
	})
	emit("message_stop", map[string]any{"type": "message_stop"})
}

// writeAnthropicSSEError responde un error en la forma que espera el SDK de
// Anthropic en streaming (event: error); http.Error romperia su parser.
func writeAnthropicSSEError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(status)
	b, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": "api_error", "message": msg},
	})
	fmt.Fprintf(w, "event: error\ndata: %s\n\n", b)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// handleCountTokens sirve POST /v1/messages/count_tokens, el endpoint de la
// API Anthropic que los SDK y Claude Code llaman antes de enviar contextos
// largos; sin el, el workflow del SDK muere en 404. Reusa flattenAnthropic:
// el estimado cuenta system + texto aplanado de mensajes + sentinela [image]
// + definiciones de tools, igual que la senal con la que el router estima
// costo internamente (paridad: el numero que ve el SDK es el mismo que manda
// el presupuesto).
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAnthropicJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	b, err := readRequestBody(r)
	if err == errBodyTooLarge {
		writeAnthropicJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	if err != nil {
		writeAnthropicJSONError(w, http.StatusBadRequest, "bad body")
		return
	}
	flat, err := flattenAnthropic(b)
	if err != nil {
		writeAnthropicJSONError(w, http.StatusBadRequest, "bad json")
		return
	}
	var sb strings.Builder
	if sys := systemText(flat.Messages); sys != "" {
		sb.WriteString(sys)
		sb.WriteString("\n")
	}
	for _, m := range flat.Messages {
		sb.WriteString(m.Content)
		sb.WriteString("\n")
	}
	total := estimateTokens(sb.String())
	if nonEmptyArray(flat.Tools) {
		total += estimateTokens(string(flat.Tools))
	}
	writeJSON(w, map[string]int{"input_tokens": total})
}

// writeAnthropicJSONError responde errores en la forma {"type":"error",...}
// que el SDK de Anthropic sabe parsear (un texto plano lo rompe).
func writeAnthropicJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": "invalid_request_error", "message": msg},
	})
}
