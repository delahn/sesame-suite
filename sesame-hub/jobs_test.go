package main

// Auftrags-Zuweisung: Rollen und Tags entscheiden, wer arbeiten darf. Der
// Rechnername gilt als eigenes Tag - damit erreicht ein Auftrag genau eine
// bestimmte Maschine.

import "testing"

func TestHasTags(t *testing.T) {
	// Ohne geforderte Tags darf jeder ran.
	if !hasTags(nil, "worker", nil) {
		t.Fatal("leere Anforderung muss passen")
	}
	// Der Rechnername zaehlt als eigenes Tag.
	if !hasTags([]string{"worker"}, "worker", nil) {
		t.Fatal("Rechnername muss als Tag gelten")
	}
	// Eigene Tags werden gelesen, ohne Gross/Klein.
	if !hasTags([]string{"GPU"}, "worker", []string{"gpu", "buero"}) {
		t.Fatal("eigene Tags muessen greifen")
	}
	// Ein fremdes Tag haelt den Auftrag zurueck.
	if hasTags([]string{"nur-auf-dem-anderen"}, "worker", []string{"gpu"}) {
		t.Fatal("fremdes Tag darf nicht passen")
	}
}

func TestHasRoles(t *testing.T) {
	if !hasRoles(nil, nil) {
		t.Fatal("leere Rollen muessen passen")
	}
	if !hasRoles([]string{"gpu"}, []string{"GPU", "comfyui"}) {
		t.Fatal("Rollen muessen ohne Gross/Klein greifen")
	}
	if hasRoles([]string{"gpu"}, []string{"nur-cpu"}) {
		t.Fatal("fehlende Rolle darf nicht passen")
	}
}
