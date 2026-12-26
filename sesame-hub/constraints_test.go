package main

// constraints_test.go — Punkt 4: POST /jobs prüft only:<rechner> und
// needs:comfy>=<fassung> aus den Vorlagen-Tags. Themen-Tags der Vorlage werden
// nie gegen Auftrags-Tags gehalten (Thema ≠ Zielrechner).

import "testing"

func TestParseConstraints(t *testing.T) {
	c := parseConstraints([]string{"bild", "Only:pc1", "needs:comfy>=0.49", "direct3d"})
	if len(c.Only) != 1 || c.Only[0] != "pc1" {
		t.Fatalf("only: falsch gelesen: %v", c.Only)
	}
	if c.Needs["comfy"] != ">=0.49" {
		t.Fatalf("needs: falsch gelesen: %v", c.Needs)
	}
	// Themen-Tags sind keine Beschränkungen.
	if !c.empty() == false {
		t.Fatal("leere Constraints erkannt?")
	}
	if len(parseConstraints([]string{"bild", "t2i"}).Only) != 0 {
		t.Fatal("Thema als only: gelesen")
	}
	// Mehrere only: = ODER-Liste.
	multi := parseConstraints([]string{"only:pc1", "only:pc3"})
	if len(multi.Only) != 2 {
		t.Fatalf("OR-Liste: %v", multi.Only)
	}
	if !multi.empty() == false {
		t.Fatal("multi darf nicht leer sein")
	}
}

func TestVersionSatisfies(t *testing.T) {
	faelle := []struct {
		bedingung, habe string
		ok              bool
	}{
		{">=0.49", "0.49.3", true},
		{">=0.49", "0.45.0", false},
		{">=0.49", "0.49", true},
		{">0.49", "0.49", false},
		{">0.49", "0.50", true},
		{"==0.49.3", "0.49.3", true},
		{"==0.49", "0.49.3", false},
		{"<=0.49", "0.45.0", true},
	}
	for _, f := range faelle {
		if got := versionSatisfies(f.bedingung, f.habe); got != f.ok {
			t.Fatalf("%s gegen %s: %v statt %v", f.bedingung, f.habe, got, f.ok)
		}
	}
}

func testMachines() []machineInfo {
	return []machineInfo{
		{Name: "pc1", Tags: []string{"gpu", "comfyui"}, Roles: []string{"gpu"}, ComfyUIVer: "0.49.3"},
		{Name: "pc3", Tags: []string{"gpu", "comfyui"}, Roles: []string{"gpu"}, ComfyUIVer: "0.45.0"},
	}
}

// Notbremse: ein uneingeengter Auftrag darf nicht auf eine Vorlage mit only:,
// weil er sonst auch auf dem falschen Rechner landen würde.
func TestCheckOnlyBremst(t *testing.T) {
	cons := parseConstraints([]string{"only:pc1"})
	_, err := checkJobConstraints(cons, job{Tags: nil}, testMachines())
	if err == nil {
		t.Fatal("uneingeengter Auftrag auf only:pc1 hätte abgelehnt werden müssen")
	}
	// Explizit gezielt: erlaubt.
	warns, err := checkJobConstraints(cons, job{Tags: []string{"pc1"}}, testMachines())
	if err != nil {
		t.Fatalf("gezielt auf pc1 abgelehnt: %v", err)
	}
	if len(warns) != 0 {
		t.Fatalf("unerwartete Warnungen: %v", warns)
	}
	// Auf den falschen Rechner gezielt: abgelehnt.
	if _, err := checkJobConstraints(cons, job{Tags: []string{"pc3"}}, testMachines()); err == nil {
		t.Fatal("gezielt auf pc3 hätte abgelehnt werden müssen")
	}
}

// needs: wird geprüft, sobald die Fassung bekannt ist — und meldet (ohne
// abzulehnen), wenn sie unbekannt ist.
func TestCheckNeedsComfy(t *testing.T) {
	cons := parseConstraints([]string{"needs:comfy>=0.49"})
	// Bekannte Verletzung: hart abgelehnt (pc3 hat 0.45.0).
	if _, err := checkJobConstraints(cons, job{Tags: []string{"pc3"}}, testMachines()); err == nil {
		t.Fatal("bekannte Verletzung von needs:comfy>=0.49 nicht abgelehnt")
	}
	// Erfüllt: durchgelassen.
	if _, err := checkJobConstraints(cons, job{Tags: []string{"pc1"}}, testMachines()); err != nil {
		t.Fatalf("pc1 (0.49.3) erfüllt >=0.49, aber abgelehnt: %v", err)
	}
	// Unbekannte Fassung: Warnung, kein Fehler.
	m := []machineInfo{{Name: "pc1", Tags: []string{"gpu"}}}
	warns, err := checkJobConstraints(cons, job{Tags: []string{"pc1"}}, m)
	if err != nil {
		t.Fatalf("unbekannte Fassung darf nicht ablehnen: %v", err)
	}
	if len(warns) == 0 {
		t.Fatal("unbekannte Fassung muss gemeldet werden")
	}
}

// Die Falle aus Bots Liste: Themen-Tags der Vorlage dürfen den Auftrag nicht
// bremsen. tags:["bild"] auf die Vorlage "foto" muss durchgehen.
func TestCheckThemenTagsHaltenNicht(t *testing.T) {
	cons := parseConstraints([]string{"bild", "t2i", "qwen"})
	warns, err := checkJobConstraints(cons, job{Tags: []string{"pc1"}}, testMachines())
	if err != nil {
		t.Fatalf("Themen-Tags haben gehalten: %v", err)
	}
	if len(warns) != 0 {
		t.Fatalf("Themen-Tags haben gewarnt: %v", warns)
	}
}

// Kein bekannter Rechner passt: melden statt raten.
func TestCheckKeinZiel(t *testing.T) {
	cons := parseConstraints([]string{"only:pc1"})
	warns, err := checkJobConstraints(cons, job{Tags: []string{"nirgendwo"}}, testMachines())
	if err != nil {
		t.Fatalf("unbekanntes Ziel darf nicht ablehnen: %v", err)
	}
	if len(warns) == 0 {
		t.Fatal("unbekanntes Ziel muss gemeldet werden")
	}
}
