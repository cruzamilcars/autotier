package main

import "testing"

// route --pin previsualiza el tier forzado sin gastar ($0),
// en paridad con proxy (campo pin / X-Autotier-Pin) y agent call --pin.
func TestRoutePinForcesTier(t *testing.T) {
	if code := cmdRoute([]string{"--pin", "frontier-tier", "disena la arquitectura de pagos"}); code != 0 {
		t.Fatalf("route --pin valido devolvio %d, queria 0", code)
	}
}

func TestRoutePinAlias(t *testing.T) {
	if code := cmdRoute([]string{"--pin", "sonnet", "lista los archivos"}); code != 0 {
		t.Fatalf("route --pin con alias devolvio %d, queria 0", code)
	}
}

// Fail-closed: typo en pin no se ignora en silencio.
func TestRoutePinTypoFailClosed(t *testing.T) {
	if code := cmdRoute([]string{"--pin", "sonnettt", "lista los archivos"}); code != 1 {
		t.Fatalf("route --pin con typo devolvio %d, queria 1", code)
	}
}

// Fail-closed: pin vetado por deny es error, nunca silencioso.
func TestRoutePinDeniedFailClosed(t *testing.T) {
	if code := cmdRoute([]string{"--pin", "frontier-tier", "--deny", "frontier-tier", "disena la arquitectura"}); code != 1 {
		t.Fatalf("route --pin en deny devolvio %d, queria 1", code)
	}
}

// Sin pin el dry-run sigue decidiendo por reglas (regresion).
func TestRouteNoPinStillRules(t *testing.T) {
	if code := cmdRoute([]string{"lista los archivos del repo"}); code != 0 {
		t.Fatalf("route sin pin devolvio %d, queria 0", code)
	}
}
