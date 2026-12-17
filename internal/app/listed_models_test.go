package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestListedModelsManualAndWrite(t *testing.T) {
	dir := t.TempDir()
	manual := "p2:\n  - m-b\n  - m-missing\np1:\n  - m-a\n"
	if err := os.WriteFile(filepath.Join(dir, "listed_models_manual.yaml"), []byte(manual), 0644); err != nil {
		t.Fatal(err)
	}
	idP1A := stableModelID("p1", "m-a")
	idP2B := stableModelID("p2", "m-b")
	idP2Extra := stableModelID("p2", "m-extra")
	cfg := Config{
		Directory: dir,
		Models: map[string]ModelInfo{
			idP1A:     {ID: idP1A, Provider: "p1", Name: "m-a"},
			idP2B:     {ID: idP2B, Provider: "p2", Name: "m-b"},
			idP2Extra: {ID: idP2Extra, Provider: "p2", Name: "m-extra"},
		},
	}
	got, err := displayModelsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != idP2B || got[1].ID != idP1A {
		t.Fatalf("unexpected manual display order: %+v", got)
	}

	outPath := filepath.Join(dir, "listed_models.yaml")
	if err := writeListedModelsYAML(outPath, cfg.Models); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "p1:\n  - m-a\n\np2:\n  - m-b\n  - m-extra\n"
	if string(raw) != want {
		t.Fatalf("got YAML:\n%s\nwant:\n%s", string(raw), want)
	}
}

func TestDisplayModelsFallbackAndNoCacheRead(t *testing.T) {
	dir := t.TempDir()
	idP1A := stableModelID("p1", "m-a")
	idP2B := stableModelID("p2", "m-b")
	cfg := Config{
		Directory: dir,
		Models: map[string]ModelInfo{
			idP1A: {ID: idP1A, Provider: "p1", Name: "m-a"},
			idP2B: {ID: idP2B, Provider: "p2", Name: "m-b"},
		},
	}

	got, err := displayModelsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("expected empty list without listed_models*.yaml, got: %+v", got)
	}

	if err := writeListedModelsYAML(filepath.Join(dir, "listed_models.yaml"), cfg.Models); err != nil {
		t.Fatal(err)
	}
	got, err = displayModelsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != idP1A || got[1].ID != idP2B {
		t.Fatalf("expected fallback to listed_models.yaml, got: %+v", got)
	}
}

func TestHelpCommand(t *testing.T) {
	if !isCommand("/help") {
		t.Fatal("/help should be recognized as command")
	}
	txt := helpText()
	for _, kw := range []string{"/help", "/provider", "/stop", "/new", "/meme"} {
		if !strings.Contains(txt, kw) {
			t.Fatalf("helpText missing %s", kw)
		}
	}
}
