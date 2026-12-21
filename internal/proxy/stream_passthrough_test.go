package proxy

import (
	"bufio"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Passthrough real: el primer delta del upstream llega al cliente ANTES de
// que el upstream termine (TTFT en vivo, no bufferizado). Con el modelo
// anterior (complete + writeSSE) el primer byte salia solo al final.
func TestStreamPassthroughTTFT(t *testing.T) {
	upstreamDone := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hola \"}}]}\n\n")
		if f != nil {
			f.Flush()
		}
		time.Sleep(600 * time.Millisecond)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"mundo\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		if f != nil {
			f.Flush()
		}
		close(upstreamDone)
	}))
	defer upstream.Close()

	s := New(Config{Mock: false, UpstreamURL: upstream.URL, LogPath: "test.log.jsonl", AgentsDir: "test-agents-none", RateLimitPerMin: -1})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	body := `{"model":"auto","stream":true,"messages":[{"role":"user","content":"hola"}]}`
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	start := time.Now()
	reader := bufio.NewReader(resp.Body)
	var firstLine string
	for {
		line, err := reader.ReadString('\n')
		firstLine = line
		if err != nil || strings.Contains(line, "data:") {
			break
		}
	}
	elapsed := time.Since(start)
	select {
	case <-upstreamDone:
		t.Fatalf("el primer delta llego DESPUES de que el upstream termino (bufferizado, elapsed=%v)", elapsed)
	default:
	}
	if elapsed > 450*time.Millisecond {
		t.Fatalf("primer delta tardo %v (upstream duerme 600ms tras el primero)", elapsed)
	}
	if !strings.Contains(firstLine, "hola") && !strings.Contains(firstLine, "data:") {
		t.Fatalf("primer evento inesperado: %q", firstLine)
	}
	// Drenar el resto: debe cerrar con finish_reason y [DONE].
	rest := make([]byte, 0, 4096)
	buf := make([]byte, 1024)
	for {
		n, err := resp.Body.Read(buf)
		rest = append(rest, buf[:n]...)
		if err != nil {
			break
		}
	}
	all := firstLine + string(rest)
	if !strings.Contains(all, "finish_reason") || !strings.Contains(all, "[DONE]") {
		t.Fatalf("cierre SSE invalido:\n%s", all)
	}
	if !strings.Contains(all, "hola") || !strings.Contains(all, "mundo") {
		t.Fatalf("texto incompleto:\n%s", all)
	}
	if resp.Header.Get("X-Autotier-Tier") == "" {
		t.Fatalf("headers de decision ausentes en passthrough")
	}
}
