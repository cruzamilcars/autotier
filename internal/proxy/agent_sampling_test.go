package proxy

// La frontera de #38 al completo: un chat con temperature:0 y @mencion
// corria la parte del AGENTE con el default del upstream (determinismo a
// medias) porque AgentCallOpts no llevaba muestreo y el chatRequest interno
// de la via agente era &chatRequest{TestsFailed} pelado. Ahora el muestreo
// crudo del cliente fluye: serveAgent -> RunAgent -> execute -> upstream,
// los sub-agentes lo heredan en la delegacion y el cache del agente separa
// por fingerprint de muestreo.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cruzamilcars/autotier/internal/agents"
)

const agentSamplingUpstreamBody = `{"id":"up","object":"chat.completion","choices":[{"index":0,` +
	`"message":{"role":"assistant","content":"Hallazgo revisado con detalle suficiente para el gate."},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":10,"completion_tokens":9,"total_tokens":19}}`

func newAgentSamplingUpstream(t *testing.T, bodies *[]string, hits *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		b, _ := io.ReadAll(r.Body)
		*bodies = append(*bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(agentSamplingUpstreamBody))
	}))
}

// TestAgentInheritsClientSampling: un chat con temperature:0 y @explore
// propaga el muestreo a TODAS las llamadas upstream del agente (raiz y
// sub-agente en la delegacion).
func TestAgentInheritsClientSampling(t *testing.T) {
	var bodies []string
	hits := 0
	upstream := newAgentSamplingUpstream(t, &bodies, &hits)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "", RateLimitPerMin: -1})
	body := `{"model":"auto","messages":[{"role":"user","content":"@explore revisa el hallazgo"}],"temperature":0}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Fatalf("request agentic fallo: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(bodies) == 0 {
		t.Fatal("el agente no llamo al upstream")
	}
	for i, b := range bodies {
		if !strings.Contains(b, `"temperature":0`) {
			t.Fatalf("la llamada %d del agente no recibio temperature:0 (muestreo no heredado): %s", i, b)
		}
	}
}

// TestAgentCacheSplitsBySampling: mismo agente y prompt con distinta
// temperatura -> el cache del agente NO comparte respuesta (falso hit del
// determinismo, mismo criterio que chatCacheKey).
func TestAgentCacheSplitsBySampling(t *testing.T) {
	var bodies []string
	hits := 0
	upstream := newAgentSamplingUpstream(t, &bodies, &hits)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "", RateLimitPerMin: -1})

	run := func(temperature string) {
		body := `{"model":"auto","messages":[{"role":"user","content":"@explore revisa el hallazgo"}],"temperature":` + temperature + `}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("request con temperature=%s fallo: code=%d body=%s", temperature, rec.Code, rec.Body.String())
		}
	}

	run("0")
	callsAfterFirst := len(bodies)
	if callsAfterFirst == 0 {
		t.Fatal("el primer run no llamo al upstream")
	}
	run("1")
	// Distinta temperatura -> miss obligatorio: el cache del agente no
	// sirve la respuesta del otro run.
	if len(bodies) <= callsAfterFirst {
		t.Fatalf("temperature=0 y temperature=1 comparten cache del agente (falso hit): llamadas=%d", len(bodies))
	}
}

// TestAgentWithoutSamplingKeepsDefaults (guardia): la via MCP (AgentCallOpts
// sin Sampling) no inventa muestreo — el upstream recibe su default, como
// antes del fix.
func TestAgentWithoutSamplingKeepsDefaults(t *testing.T) {
	var bodies []string
	hits := 0
	upstream := newAgentSamplingUpstream(t, &bodies, &hits)
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "", RateLimitPerMin: -1})
	reg, err := agents.Load("")
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.RunAgent(reg, "explore", "revisa el hallazgo", AgentCallOpts{})
	if err != nil {
		t.Fatalf("RunAgent fallo: %v", err)
	}
	if res.Text == "" {
		t.Fatal("respuesta del agente vacia")
	}
	for i, b := range bodies {
		if strings.Contains(b, `"temperature"`) || strings.Contains(b, `"top_p"`) {
			t.Fatalf("la llamada %d del agente recibio muestreo que nadie pidio (nil-safe roto): %s", i, b)
		}
	}
}
