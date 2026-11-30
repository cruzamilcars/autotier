package policy

import (
	"testing"

	"github.com/cruzamilcars/autotier/internal/catalog"
)

// Typo en min-tier debe fallar cerrado, nunca ignorarse en silencio
// (el proxy/agent pasan el flag crudo; antes un typo no subia el piso).
func TestDecideWithMinTierTypoFailClosed(t *testing.T) {
	if _, err := DecideWith(0.1, "general", ModeCost, "ulttra", nil, 0, 800, 512); err == nil {
		t.Fatalf("min-tier con typo debe fallar cerrado")
	}
	if _, err := DecideWith(0.1, "general", ModeCost, "  ", nil, 0, 800, 512); err != nil {
		t.Fatalf("min-tier vacio/espacios = sin piso, no error: %v", err)
	}
}

// Alias ("sonnet"->balanced) debe normalizar y aplicar el piso:
// tarea trivial (base haiku) con piso balanced sube a balanced.
func TestDecideWithMinTierAlias(t *testing.T) {
	d, err := DecideWith(0.1, "general", ModeCost, "sonnet", nil, 0, 800, 512)
	if err != nil {
		t.Fatal(err)
	}
	if d.Tier != catalog.TierBalanced {
		t.Fatalf("alias sonnet debio subir a balanced-tier, got %s", d.Tier)
	}
}

// ID canonico en mayusculas/mixto tambien normaliza.
func TestDecideWithMinTierCaseInsensitive(t *testing.T) {
	d, err := DecideWith(0.1, "general", ModeCost, "Frontier-Tier", nil, 0, 800, 512)
	if err != nil {
		t.Fatal(err)
	}
	if d.Tier != catalog.TierFrontier {
		t.Fatalf("piso frontier debio aplicar, got %s", d.Tier)
	}
}
