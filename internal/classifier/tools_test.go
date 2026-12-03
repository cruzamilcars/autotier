package classifier

import "testing"

// La senal agentica pesa lo mismo que la multimodal (+0.15): en el borde
// haiku/balanced ("refactor con tests") subir un rung igual que [image].
func TestScoreFullToolsBoost(t *testing.T) {
	base := ScoreFull("refactor con tests", false, false, false, 0)
	if base > 0.35 {
		t.Fatalf("base debio quedar en haiku (<=0.35), got %.4f", base)
	}
	withTools := ScoreFull("refactor con tests", false, false, true, 0)
	if d := withTools - base; d < 0.149 || d > 0.151 {
		t.Fatalf("tools debio sumar +0.15, base=%.4f tools=%.4f", base, withTools)
	}
	if withTools <= 0.35 || withTools > 0.70 {
		t.Fatalf("con tools debio quedar en balanced, got %.4f", withTools)
	}
}

// Score delega en ScoreFull con hasTools=false: sin herramientas el
// resultado es identico (cero regresion).
func TestScoreWrapperParity(t *testing.T) {
	prompts := []string{
		"hola",
		"busca donde esta la funcion login",
		"refactor con tests",
		"Disena la arquitectura de auth con threat model y plan de migracion distribuida",
	}
	for _, p := range prompts {
		for _, hc := range []bool{false, true} {
			for _, hi := range []bool{false, true} {
				for _, turns := range []int{0, 3, 8} {
					if got, want := Score(p, hc, hi, turns), ScoreFull(p, hc, hi, false, turns); got != want {
						t.Fatalf("prompt %q hc=%v hi=%v turns=%d: Score=%.4f ScoreFull=%.4f", p, hc, hi, turns, got, want)
					}
				}
			}
		}
	}
}
