package main

import "testing"

// TestExpandTokensLaesstSkriptbloecke: PowerShell-Skriptblöcke in geschweiften
// Klammern sind keine Platzhalter. Wurden sie als solche behandelt, zerlegte
// der Worker den ganzen Befehl ("{ $_.CommandLine } unbekannt auf diesem
// Rechner") — jeder Auftrag mit Get-CimInstance/Where-Object schlug fehl.
func TestExpandTokensLaesstSkriptbloecke(t *testing.T) {
	table := map[string]string{"temp": "/tmp"}
	in := `Get-CimInstance Win32_Process | Where-Object { $_.CommandLine -like '*ComfyUI*' } | Select-Object -First 1`
	out, notes := expandTokens(in, table)

	if out != in {
		t.Fatalf("Befehl veraendert:\n  rein:  %s\n  raus:  %s", in, out)
	}
	if len(notes) != 0 {
		t.Fatalf("Skriptblock als Platzhalter gemeldet: %v", notes)
	}
}

// TestExpandTokensSetztEchtePlaceholder: der eigentliche Zweck bleibt erhalten.
func TestExpandTokensSetztEchtePlaceholder(t *testing.T) {
	table := map[string]string{"temp": "/tmp"}
	out, notes := expandTokens(`copy {temp}\a.txt`, table)
	if out != `copy /tmp/a.txt` {
		t.Fatalf("Platzhalter nicht ersetzt: %q (Notizen: %v)", out, notes)
	}
}

// TestIsPlaceholderName grenzt die Form ab.
func TestIsPlaceholderName(t *testing.T) {
	for _, ok := range []string{"blender", "temp", "comfyui", "python3", "_x", "A_b"} {
		if !isPlaceholderName(ok) {
			t.Fatalf("%q sollte ein Platzhalter sein", ok)
		}
	}
	for _, nein := range []string{"", " $_.CommandLine ", "{x}", "a b", "a.b", "a-b", "ä"} {
		if isPlaceholderName(nein) {
			t.Fatalf("%q sollte KEIN Platzhalter sein", nein)
		}
	}
}
