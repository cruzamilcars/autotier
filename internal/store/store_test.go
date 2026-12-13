package store

import (
	"os"
	"path/filepath"
	"testing"
)

// Sin techo, un JSONL de-append-para-siempre agota el disco en routers de
// larga ejecucion. Con techo: al superarlo rota a .1 y el activo arranca
// de cero (a lo sumo 2 x maxBytes en disco).
func TestAppendWithLimitRotates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log.jsonl")
	r := Record{Tier: "haiku-tier", Decider: "rules"}

	// maxBytes pequeno (200): 2-3 records por archivo.
	if err := AppendWithLimit(path, r, 200); err != nil {
		t.Fatal(err)
	}
	if err := AppendWithLimit(path, r, 200); err != nil {
		t.Fatal(err)
	}
	// Todavia no rota (por debajo del techo).
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf(".1 existio antes de superar el techo")
	}

	for i := 0; i < 10; i++ {
		if err := AppendWithLimit(path, r, 200); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("sin rotacion tras superar el techo: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 400 {
		t.Fatalf("activo sin acotar: %d bytes", info.Size())
	}
	// El backup es el archivo previo: legible y no vacio.
	backup, err := ReadAll(path + ".1")
	if err != nil || len(backup) == 0 {
		t.Fatalf("backup ilegible o vacio: %v %d", err, len(backup))
	}
}

// maxBytes <= 0 = off (comportamiento previo, opt-in explicito).
func TestAppendUnlimitedWhenDisabled(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log.jsonl")
	for i := 0; i < 5; i++ {
		if err := AppendWithLimit(path, Record{Tier: "haiku-tier"}, -1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("rotacion activa con limit off")
	}
	recs, err := ReadAll(path)
	if err != nil || len(recs) != 5 {
		t.Fatalf("records: %v %d", err, len(recs))
	}
}
