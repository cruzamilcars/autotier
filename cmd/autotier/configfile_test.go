package main

import (
	"strings"
	"testing"
)

func TestParseConfigContentBasico(t *testing.T) {
	m, err := parseConfigContent("# comentario\nport: 4100\nmode: balance\nquiet: true\nupstream: \"https://api.openrouter.ai/v1\" # trailing\n")
	if err != nil {
		t.Fatal(err)
	}
	if m["port"] != "4100" || m["mode"] != "balance" || m["quiet"] != "true" {
		t.Fatalf("mapa inesperado: %v", m)
	}
	if m["upstream"] != "https://api.openrouter.ai/v1" {
		t.Fatalf("url con comillas/trailing rota: %q", m["upstream"])
	}
}

func TestParseConfigUnknownKeyFails(t *testing.T) {
	_, err := parseConfigContent("puerto: 4100\n")
	if err == nil {
		t.Fatalf("clave desconocida debio fallar (un typo nunca se ignora)")
	}
	if !strings.Contains(err.Error(), "desconocida") {
		t.Fatalf("error sin detalle: %v", err)
	}
}

func TestParseConfigLineaSinColonFails(t *testing.T) {
	if _, err := parseConfigContent("esto no vale\n"); err == nil {
		t.Fatalf("linea sin ':' debio fallar")
	}
}

func TestParseConfigVacio(t *testing.T) {
	m, err := parseConfigContent("\n# solo comentarios\n\n")
	if err != nil || len(m) != 0 {
		t.Fatalf("vacio inesperado: %v %v", m, err)
	}
}
