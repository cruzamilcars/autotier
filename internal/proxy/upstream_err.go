package proxy

import (
	"errors"
	"fmt"
)

// upstreamError separa el detalle interno (URL del upstream, cuerpo del
// proveedor, trazas de transporte) de la forma pública que sale hacia el
// cliente. CWE-209: un mensaje de error no debe exponer información
// sensible del sistema — el body de un 4xx/5xx del proveedor puede
// traer fragmentos de API key, y el err de transporte trae la URL
// interna del upstream (topología de red del operador).
type upstreamError struct {
	status int    // HTTP del upstream; 0 = fallo de transporte
	detail string // interno: cuerpo truncado o err de transporte
}

// newUpstreamError construye el error con su detalle interno completo.
func newUpstreamError(status int, detail string) error {
	return &upstreamError{status: status, detail: detail}
}

// Error: forma interna — la que ven logs, tests y la clasificación
// 502 (contains "upstream") en los handlers.
func (e *upstreamError) Error() string {
	if e.status > 0 {
		return fmt.Sprintf("upstream %d: %s", e.status, e.detail)
	}
	return "upstream request failed: " + e.detail
}

// Public: la única forma que llega al cliente. Nunca URL interna, nunca
// el cuerpo del proveedor, nunca un fragmento de clave.
func (e *upstreamError) Public() string {
	if e.status > 0 {
		return fmt.Sprintf("upstream HTTP %d", e.status)
	}
	return "upstream request failed"
}

// publicError: mensaje seguro para http.Error. Los errores upstream se
// reducen a su forma pública; el resto (errores propios del proxy:
// deny, bad json, registry, policy…) ya son mensajes controlados y
// pasan tal cual, idéntico al comportamiento previo.
func publicError(err error) string {
	var ue *upstreamError
	if errors.As(err, &ue) {
		return ue.Public()
	}
	return err.Error()
}
