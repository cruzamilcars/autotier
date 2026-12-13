package proxy

// Headers X-Autotier-* en cada respuesta: el harness ve la decision del
// router (tier, modelo, costo, ahorro, escaladas, decider) sin abrir logs
// ni parsear el cuerpo. Los dashboards de 2026 raspan headers, no cuerpos.
// Deben setearse ANTES de escribir el cuerpo (incluido el primer frame SSE).

import (
	"fmt"
	"net/http"
	"strconv"
)

func setAutotierHeaders(w http.ResponseWriter, cr chatResponse, cached bool) {
	w.Header().Set("X-Autotier-Tier", cr.Router.Tier)
	w.Header().Set("X-Autotier-Model", cr.Router.Model)
	w.Header().Set("X-Autotier-Decider", cr.Router.Decider)
	w.Header().Set("X-Autotier-Cost-USD", strconv.FormatFloat(cr.Router.CostUSD, 'f', -1, 64))
	w.Header().Set("X-Autotier-Savings-Pct", strconv.FormatFloat(cr.Router.SavingsPct, 'f', -1, 64))
	if cr.Router.Escalations > 0 {
		w.Header().Set("X-Autotier-Escalations", fmt.Sprintf("%d", cr.Router.Escalations))
	}
	if cached {
		w.Header().Set("X-Autotier-Cached", "true")
	}
}
