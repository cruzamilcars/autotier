package proxy

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// La forma pública (la que ve el cliente) nunca lleva el detalle interno:
// ni cuerpo del proveedor (puede traer fragmentos de API key), ni URL
// interna del upstream (topología de red del operador). CWE-209.
func TestUpstreamErrorPublicOcultaInternos(t *testing.T) {
	withBody := &upstreamError{
		status: 401,
		detail: `{"error":{"message":"Incorrect API key provided: sk-secret-42"}}`,
	}
	// Interno: conserva todo (es lo que verían logs/tests).
	if !strings.Contains(withBody.Error(), "upstream 401") || !strings.Contains(withBody.Error(), "sk-secret-42") {
		t.Fatalf("Error() debe conservar status y detalle: %s", withBody.Error())
	}
	if got := withBody.Public(); got != "upstream HTTP 401" {
		t.Fatalf("Public() = %q, quiero solo el codigo", got)
	}
	if strings.Contains(withBody.Public(), "sk-secret-42") || strings.Contains(withBody.Public(), "error") {
		t.Fatalf("Public() filtra el cuerpo: %s", withBody.Public())
	}

	transport := &upstreamError{
		detail: `Post "http://10.0.0.5:8080/v1/chat/completions": dial tcp 10.0.0.5:8080: connectex: connection refused`,
	}
	if got := transport.Public(); got != "upstream request failed" {
		t.Fatalf("Public() de transporte = %q", got)
	}
	if strings.Contains(transport.Public(), "http://") || strings.Contains(transport.Public(), "10.0.0.5") {
		t.Fatalf("Public() filtra la URL interna: %s", transport.Public())
	}
	// La forma interna del transporte sí la conserva.
	if !strings.Contains(transport.Error(), "10.0.0.5") {
		t.Fatalf("Error() debe conservar la URL para diagnostico: %s", transport.Error())
	}
}

// Los errores propios del proxy (deny, bad json, registry, policy) no son
// upstream: publicError los deja intactos, identico al comportamiento previo.
func TestPublicErrorErroresPropiosPasanTalCual(t *testing.T) {
	if got := publicError(errors.New("bad json")); got != "bad json" {
		t.Fatalf("publicError(error propio) = %q", got)
	}
	// Envuelto con %w (escalaciones u otros wrappers) tambien se detecta.
	wrapped := fmt.Errorf("escalacion: %w", &upstreamError{status: 502, detail: "body interno"})
	if got := publicError(wrapped); got != "upstream HTTP 502" {
		t.Fatalf("publicError(envuelto) = %q", got)
	}
}

// End-to-end: un upstream que responde 500 con un body sensible no puede
// verter ese body (ni su URL) al cliente. El cliente ve el codigo, no el
// detalle.
func TestUpstreamErrorBodyNoSeFiltraAlCliente(t *testing.T) {
	sensible := `{"error":{"message":"Incorrect API key provided: sk-secret-42 at http://10.0.0.5:8080/v1"}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(sensible))
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	body := `{"model":"auto","messages":[{"role":"user","content":"hola"}]}`
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	gotB, _ := io.ReadAll(resp.Body)
	got := string(gotB)

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, quiero 502 (body: %s)", resp.StatusCode, got)
	}
	for _, leak := range []string{"sk-secret-42", "10.0.0.5", "http://"} {
		if strings.Contains(got, leak) {
			t.Fatalf("el body del cliente filtra %q: %s", leak, got)
		}
	}
	if !strings.Contains(got, "upstream HTTP 500") {
		t.Fatalf("el cliente debe ver el codigo upstream: %s", got)
	}
	// La forma interna sigue completa (diagnostico en logs/tests).
	ue := &upstreamError{status: 500, detail: sensible}
	if !strings.Contains(ue.Error(), "sk-secret-42") {
		t.Fatalf("Error() interno pierde el detalle: %s", ue.Error())
	}
}

// La via de agentes nombrados (serveAgent) expone el mismo filtro.
func TestServeAgentNoFiltraUpstreamInterno(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`upstream exploded at http://10.9.9.9:11434`))
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	body := `{"model":"auto","agent":"judge","messages":[{"role":"user","content":"hola"}]}`
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	gotB, _ := io.ReadAll(resp.Body)
	got := string(gotB)

	if strings.Contains(got, "10.9.9.9") || strings.Contains(got, "http://") {
		t.Fatalf("serveAgent filtra el upstream: %s", got)
	}
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, quiero 502 (body: %s)", resp.StatusCode, got)
	}
}
