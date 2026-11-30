package bench

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cruzamilcars/autotier/internal/catalog"
)

func TestBlend(t *testing.T) {
	if got := Blend(6, 7.33, 1, 1); got != 7 {
		t.Fatalf("blend(6,7.33) = %d, want 7", got)
	}
	if got := Blend(10, 8.6, 1, 1); got != 9 {
		t.Fatalf("blend(10,8.6) = %d, want 9", got)
	}
	if got := Blend(8, 7.88, 1, 1); got != 8 {
		t.Fatalf("blend(8,7.88) = %d, want 8", got)
	}
	if got := Blend(5, 9.0, 0, 0); got != 5 {
		t.Fatalf("pesos cero debe devolver prior, got %d", got)
	}
}

func TestParseFile(t *testing.T) {
	dir := t.TempDir()
	content := "# comentario\nname: test-bench\ndomain: code\nurl: https://x\ndate: 2026-09-09\nweight: 2\nscores:\n  claude-opus-5: 96.0\n  kimi-k2-5: 76.8\nexclude:\n  foo-bar: \"motivo\"\n"
	if err := os.WriteFile(filepath.Join(dir, "t.yaml"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	s, err := parseFile(filepath.Join(dir, "t.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "test-bench" || s.Domain != "code" || s.Weight != 2 {
		t.Fatalf("escalares mal: %+v", s)
	}
	if s.Scores["claude-opus-5"] != 96.0 || len(s.Scores) != 2 {
		t.Fatalf("scores mal: %+v", s.Scores)
	}
	if s.Exclude["foo-bar"] == "" {
		t.Fatalf("exclude mal: %+v", s.Exclude)
	}
}

// La generacion 2026 ya publicada en data/ debe consumirse: sonnet-5,
// sonnet-4-5, kimi-k2-6 y opus-4-7 existen en los yaml y el aliasMap los
// mapea a su familia (si se cae un alias, el score se ignora en silencio).
func TestAliasMapCoversPublishedScores(t *testing.T) {
	sources, err := LoadDir("data")
	if err != nil {
		t.Skipf("sin data dir en test: %v", err)
	}
	if orph := Orphans(sources); len(orph) > 0 {
		t.Fatalf("scores huerfanos (evidencia ignorada): %v", orph)
	}
	ev := TierEvidence(catalog.Priors(), sources, "code", nil)
	var flat []string
	for _, e := range ev {
		flat = append(flat, e.From...)
	}
	joined := strings.Join(flat, " ")
	for _, want := range []string{"sonnet-5", "sonnet-4-5", "kimi-k2-6"} {
		found := false
		for _, f := range flat {
			if strings.Contains(f, want) {
				found = true
				break
			}
		}
		_ = joined
		if !found {
			t.Fatalf("alias %s no contribuye a evidencia code", want)
		}
	}
}

func TestOrphans(t *testing.T) {
	srcs := []Source{{
		Name: "s", Domain: "code",
		Scores:  map[string]float64{"claude-opus-5": 90, "modelo-nuevo-99": 95, "vetado-x": 10},
		Exclude: map[string]string{"vetado-x": "motivo"},
	}}
	orph := Orphans(srcs)
	if len(orph) != 1 || !strings.Contains(orph[0], "modelo-nuevo-99") {
		t.Fatalf("huerfanos mal: %v", orph)
	}
}

func TestTierEvidenceRealData(t *testing.T) {
	sources, err := LoadDir("data")
	if err != nil {
		t.Skipf("sin data dir en test: %v", err)
	}
	if len(sources) != 4 {
		t.Fatalf("se esperaban 4 fuentes, got %d", len(sources))
	}
	ev := TierEvidence(catalog.Priors(), sources, "code", nil)
	// frontier: opus-5 9.6, gpt 8.0/7.63, k2-thinking sin dato
	f, ok := ev["frontier-tier"]
	if !ok || f.N == 0 {
		t.Fatalf("frontier sin evidencia: %+v", ev)
	}
	if f.Score < 7.5 || f.Score > 9.7 {
		t.Fatalf("evidencia frontier code fuera de rango: %.2f", f.Score)
	}
	// exclusion documentada: sonnet-4-6 no debe contaminar reasoning
	evR := TierEvidence(catalog.Priors(), sources, "reasoning", nil)
	for _, fr := range evR["balanced-tier"].From {
		if strings.Contains(fr, "sonnet-4-6") {
			t.Fatalf("exclusion no honrada: %s", fr)
		}
	}
	// nuevos dominios v3: multimodal (MMMU) y ocr (OCRBench)
	evM := TierEvidence(catalog.Priors(), sources, "multimodal", nil)
	if evM["frontier-tier"].N == 0 || evM["haiku-tier"].N == 0 {
		t.Fatalf("multimodal sin evidencia: %+v", evM)
	}
	evO := TierEvidence(catalog.Priors(), sources, "ocr", nil)
	if got := evO["balanced-tier"]; got.N != 1 || got.Score < 9.2 || got.Score > 9.3 {
		t.Fatalf("ocr balanced debe ser kimi-k2-5 9.23: %+v", got)
	}
	if _, ok := evO["frontier-tier"]; ok {
		t.Fatalf("frontier no tiene evidencia ocr y no debe aparecer")
	}
}
