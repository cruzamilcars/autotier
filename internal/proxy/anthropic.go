package proxy

import (
	"bytes"
	"encoding/json"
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

// anthropicContent es el texto aplanado + senal multimodal de un content.
type anthropicContent struct {
	Text     string
	HasImage bool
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
		System      json.RawMessage `json:"system"`
		Messages    []struct {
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
		TestsFailed: in.TestsFailed,
	}
	anyImage := false
	for _, m := range in.Messages {
		c := parseAnthropicContent(m.Content)
		if c.HasImage {
			anyImage = true
		}
		out.Messages = append(out.Messages, chatMessage{Role: m.Role, Content: c.Text})
	}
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
