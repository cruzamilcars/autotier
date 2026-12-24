package proxy

// Metricas Prometheus del gateway (exposicion estandar 2026: los operadores
// raspan /metrics con Prometheus/VictoriaMetrics/Grafana agent). Contadores
// en memoria (convencion Prometheus: se reinician con el proceso), atomics
// para no tocar el mutex del cache en el camino caliente. Sin dependencias.
//
// Autenticada como /v1/* (leaks tier/costo); fuera del rate limit seria
// erroneo? No: entra al bucket como cualquier request - el scrape cada
// 15-30s es despreciable frente al default 240/min.

import (
	"fmt"
	"net/http"
	"sync/atomic"
)

type gatewayMetrics struct {
	requests     atomic.Uint64
	cacheHits    atomic.Uint64
	escalations  atomic.Uint64
	qualityPass  atomic.Uint64
	qualityFail  atomic.Uint64
	busyRejected atomic.Uint64
}

func (m *gatewayMetrics) render() string {
	return "# HELP autotier_requests_total Total de requests ruteados (incluye cache hits).\n" +
		"# TYPE autotier_requests_total counter\n" +
		fmt.Sprintf("autotier_requests_total %d\n", m.requests.Load()) +
		"# HELP autotier_cache_hits_total Requests servidos desde el cache exacta.\n" +
		"# TYPE autotier_cache_hits_total counter\n" +
		fmt.Sprintf("autotier_cache_hits_total %d\n", m.cacheHits.Load()) +
		"# HELP autotier_escalations_total Escaladas de tier por fallo del upstream (cascade).\n" +
		"# TYPE autotier_escalations_total counter\n" +
		fmt.Sprintf("autotier_escalations_total %d\n", m.escalations.Load()) +
		"# HELP autotier_quality_pass_total Respuestas que pasaron el gate de calidad.\n" +
		"# TYPE autotier_quality_pass_total counter\n" +
		fmt.Sprintf("autotier_quality_pass_total %d\n", m.qualityPass.Load()) +
		"# HELP autotier_quality_fail_total Respuestas que fallaron el gate de calidad.\n" +
		"# TYPE autotier_quality_fail_total counter\n" +
		fmt.Sprintf("autotier_quality_fail_total %d\n", m.qualityFail.Load()) +
		"# HELP autotier_busy_rejected_total Requests rechazados por el techo de concurrencia (503).\n" +
		"# TYPE autotier_busy_rejected_total counter\n" +
		fmt.Sprintf("autotier_busy_rejected_total %d", m.busyRejected.Load())
}

func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprint(w, s.metrics.render())
}
