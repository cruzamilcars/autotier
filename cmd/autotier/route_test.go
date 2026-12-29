package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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

// Fail-open: un learn.json corrupto (corte de energia a mitad de una
// escritura) no rompe el dry-run — mandan las reglas y el corrupto queda
// respaldado como *.corrupt para diagnostico. El server ya caia a fresh en
// New (proxy.go); aqui se alinea el CLI.
func TestRouteLearnCorruptFailOpen(t *testing.T) {
	corrupt := filepath.Join(t.TempDir(), "learn.json")
	if err := os.WriteFile(corrupt, []byte(`{"arms":{"haiku-tier|code":{"wi`), 0644); err != nil {
		t.Fatal(err)
	}
	if code := cmdRoute([]string{"--learn", corrupt, "lista los archivos del repo"}); code != 0 {
		t.Fatalf("route con learn corrupto devolvio %d, queria 0 (fail-open)", code)
	}
	backup := corrupt + ".corrupt"
	b, err := os.ReadFile(backup)
	if err != nil {
		t.Fatalf("el corrupto no se respaldo en %s: %v", backup, err)
	}
	if !strings.Contains(string(b), `"arms"`) {
		t.Fatalf("el respaldo no contiene el contenido corrupto original: %s", b)
	}
}

// El learn.json valido sigue funcionando como siempre (regresion del
// fail-open: la rama de exito no cambio).
func TestRouteLearnValidStillReads(t *testing.T) {
	dir := t.TempDir()
	learnPath := filepath.Join(dir, "learn.json")
	if err := os.WriteFile(learnPath, []byte(`{"arms":{"frontier-tier|code":{"wins":7,"total":9}}}`), 0644); err != nil {
		t.Fatal(err)
	}
	if code := cmdRoute([]string{"--learn", learnPath, "disena la arquitectura de pagos"}); code != 0 {
		t.Fatalf("route con learn valido devolvio %d, queria 0", code)
	}
}
