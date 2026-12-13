package proxy

// /readyz: readiness de operadores (diferente de liveness). /healthz dice
// "el proceso vive"; /readyz dice "puede servir trafico REAL ahora":
// upstream alcanzable (si hay upstream configurado), tamano del cache y
// policy activa. 503 cuando el upstream configurado no responde - asi el
// orquestador saca el pod del balanceo en vez de mandar trafico a un router
// que fallara. Exenta de auth y rate limit (los probes no llevan secretos).

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.cfg.Mock || s.cfg.UpstreamURL == "" {
		writeJSON(w, map[string]any{
			"status":   "ready",
			"upstream": "mock",
		})
		return
	}
	client := &http.Client{Timeout: 2 * time.Second}
	url := strings.TrimRight(s.cfg.UpstreamURL, "/") + "/models"
	resp, err := client.Get(url)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, `{"status":"not_ready","upstream":"unreachable","error":%q}`+"\n", err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, `{"status":"not_ready","upstream":"unhealthy","upstream_status":%d}`+"\n", resp.StatusCode)
		return
	}
	writeJSON(w, map[string]any{
		"status":        "ready",
		"upstream":      "reachable",
		"cache_entries": len(s.cache),
	})
}
