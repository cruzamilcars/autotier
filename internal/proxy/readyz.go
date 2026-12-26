package proxy

// /readyz: readiness de operadores (diferente de liveness). /healthz dice
// "el proceso vive"; /readyz dice "puede servir trafico REAL ahora":
// upstream alcanzable (si hay upstream configurado), tamano del cache y
// policy activa. 503 cuando el upstream configurado no responde - asi el
// orquestador saca el pod del balanceo en vez de mandar trafico a un router
// que fallara. Exenta de auth y rate limit (los probes no llevan secretos).
//
// Esa exencion trae dos obligaciones, porque cualquier caller sin key puede
// pegarle a este endpoint:
//   - No filtrar la URL interna del upstream: err.Error() de client.Get
//     trae la URL completa (host:puerto, path, y credenciales embebidas si
//     las hubiera) - topologia de red del operador hacia afuera (CWE-209,
//     el mismo criterio que publicError en los paths de chat, #34).
//   - No multiplicar conexiones salientes: sin techo, cada probe abria una
//     conexion al upstream. Cooldown (readyzProbeTTL) + single-flight: un
//     solo outbound por ventana, el resto sirve el veredicto cacheado
//     (CWE-770, la misma familia que el techo de concurrencia de /v1/*).

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// readyzProbeTTL: ventana en la que el ultimo veredicto sirve sin volver
// a salir. Cubre el ritmo normal de un probe de orquestador (k8s: 10 s)
// y hace que un flood cueste como mucho un outbound por ventana; el
// recovery de un upstream se refleja con 2 s de retraso maximo.
const readyzProbeTTL = 2 * time.Second

// readyzVerdict: resultado del ultimo probe, ya sin detalle interno.
type readyzVerdict struct {
	code           int
	status         string // ready | not_ready
	upstream       string // reachable | unreachable | unhealthy
	upstreamStatus int    // solo con upstream=unhealthy
}

func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	if s.cfg.Mock || s.cfg.UpstreamURL == "" {
		w.Header().Set("Content-Type", "application/json")
		writeJSON(w, map[string]any{
			"status":   "ready",
			"upstream": "mock",
		})
		return
	}
	// Cooldown + single-flight: el lock se sostiene DURANTE el probe, asi
	// que los probes concurrentes esperan y luego leen el veredicto recien
	// guardado en vez de abrir cada uno su propia conexion saliente.
	s.readyzMu.Lock()
	if s.readyzAt.IsZero() || time.Since(s.readyzAt) >= readyzProbeTTL {
		s.readyzV = s.probeUpstream()
		s.readyzAt = time.Now()
	}
	v := s.readyzV
	s.readyzMu.Unlock()
	s.writeReadyz(w, v)
}

// probeUpstream hace el chequeo real. El error de transporte se descarta
// a proposito: client.Get devuelve *url.Error con la URL interna completa
// y este endpoint no pide auth (CWE-209).
func (s *Server) probeUpstream() readyzVerdict {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(strings.TrimRight(s.cfg.UpstreamURL, "/") + "/models")
	if err != nil {
		return readyzVerdict{
			code:     http.StatusServiceUnavailable,
			status:   "not_ready",
			upstream: "unreachable",
		}
	}
	// Drenar antes de cerrar para que la conexion se reutilice: sin esto
	// cada probe abre un socket nuevo al upstream (churn evitable).
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 500 {
		return readyzVerdict{
			code:           http.StatusServiceUnavailable,
			status:         "not_ready",
			upstream:       "unhealthy",
			upstreamStatus: resp.StatusCode,
		}
	}
	return readyzVerdict{code: http.StatusOK, status: "ready", upstream: "reachable"}
}

// writeReadyz emite el veredicto en el shape estable del endpoint: sin
// detalle del error de transporte, solo el estado que al orquestador le
// importa para sacar o devolver el pod.
func (s *Server) writeReadyz(w http.ResponseWriter, v readyzVerdict) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(v.code)
	switch v.upstream {
	case "unreachable":
		fmt.Fprint(w, `{"status":"not_ready","upstream":"unreachable"}`+"\n")
	case "unhealthy":
		fmt.Fprintf(w, `{"status":"not_ready","upstream":"unhealthy","upstream_status":%d}`+"\n", v.upstreamStatus)
	default:
		s.mu.Lock()
		entries := len(s.cache)
		s.mu.Unlock()
		fmt.Fprintf(w, `{"status":"ready","upstream":"reachable","cache_entries":%d}`+"\n", entries)
	}
}
