package proxy

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Compatibilidad con el wire format real de Chat Completions cuando el
// cliente manda content como array de partes (SDKs OpenAI-compatibles:
// Cursor, Aider, Windsurf Cascade, Codex CLI, Kimi/OpenRouter con imagen).
// Antes eso devolvia 400 "bad json" y ese trafico multimodal no ruteaba:
// el mismo hueco que se cerro en /v1/messages (ver anthropic.go), pero en
// el path que sirve a mas harnesses.
//
// Solo stdlib, sin deps nuevas: el go.mod no se toca.

// openAIContent es el texto aplanado + senal multimodal de un content.
type openAIContent struct {
	Text     string
	HasImage bool
}

// parseOpenAIContent acepta string o []partes. Partes desconocidas o futuras
// (input_audio, ...) se ignoran sin fallar: anti-obsolescencia ante
// extensiones de la API. El payload de image_url (url o data: base64) se
// ignora a proposito: no es texto y contar su base64 como tokens inflaria
// el costo estimado y el cache key.
func parseOpenAIContent(raw json.RawMessage) openAIContent {
	var out openAIContent
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return out
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		out.Text = s
		return out
	}
	var parts []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		ImageURL json.RawMessage `json:"image_url"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return out
	}
	var sb strings.Builder
	for _, p := range parts {
		switch p.Type {
		case "text":
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(p.Text)
		case "image_url", "image":
			out.HasImage = true
		default:
			// Parte futura o de otro dialecto: se ignora sin romper el
			// ruteo, salvo que traiga image_url (forma no canonica de
			// imagen), que si propaga la senal multimodal.
			if len(bytes.TrimSpace(p.ImageURL)) != 0 {
				out.HasImage = true
			}
		}
	}
	out.Text = sb.String()
	return out
}

// UnmarshalJSON acepta content como string o array de partes OpenAI
// (text/image_url/...). Sin partes el resultado es identico al anterior:
// el texto se aplana y la imagen viaja como sentinela "[image]", la misma
// que ya entiende handleChat (paridad con el path Anthropic).
func (m *chatMessage) UnmarshalJSON(b []byte) error {
	var in struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return err
	}
	m.Role = in.Role
	c := parseOpenAIContent(in.Content)
	m.Content = c.Text
	if c.HasImage && !strings.Contains(m.Content, "[image]") {
		if m.Content != "" {
			m.Content += " "
		}
		m.Content += "[image]"
	}
	return nil
}

// systemText junta los mensajes role=system para clasificar con el contexto
// real del request (paridad con el system top-level de /v1/messages).
func systemText(ms []chatMessage) string {
	var parts []string
	for _, m := range ms {
		if m.Role == "system" && strings.TrimSpace(m.Content) != "" {
			parts = append(parts, strings.TrimSpace(m.Content))
		}
	}
	return strings.Join(parts, "\n")
}
