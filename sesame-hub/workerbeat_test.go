package main

import "testing"

// TestMergeBeatUeberlebtUIMeldung: der Worker meldet sich, danach tickt die
// Oberfläche desselben Rechners. Die Marke „hier arbeitet jemand" und die
// Desktop-Fassung dürfen dabei nicht verschwinden — sonst sieht der Hub einen
// laufenden Worker nie und meldet den Rechner als „online, tut nichts".
func TestMergeBeatUeberlebtUIMeldung(t *testing.T) {
	worker := beat{Name: "worker", Worker: true, DesktopVersion: "1.0",
		LastSeen: "2026-01-01T00:00:00Z"}
	got := mergeBeat(beat{}, false, worker)
	if got.WorkerSeen != worker.LastSeen {
		t.Fatalf("Worker-Marke nicht gesetzt: %q", got.WorkerSeen)
	}

	ui := beat{Name: "worker", LastSeen: "2026-01-01T00:01:00Z"}
	got = mergeBeat(got, true, ui)
	if got.WorkerSeen != worker.LastSeen {
		t.Fatalf("UI-Meldung hat die Worker-Marke geloescht: %q", got.WorkerSeen)
	}
	if got.DesktopVersion != "1.0" {
		t.Fatalf("UI-Meldung hat die Desktop-Fassung geloescht: %q", got.DesktopVersion)
	}
	if got.LastSeen != ui.LastSeen {
		t.Fatalf("Lebenszeichen nicht uebernommen: %q", got.LastSeen)
	}
}

// TestMergeBeatOhneVorwissen: die erste Meldung eines unbekannten Rechners
// bleibt unverändert — nichts wird erfunden.
func TestMergeBeatOhneVorwissen(t *testing.T) {
	b := beat{Name: "neu", LastSeen: "2026-01-01T00:00:00Z"}
	got := mergeBeat(beat{}, false, b)
	if got.WorkerSeen != "" {
		t.Fatalf("Marke erfunden: %q", got.WorkerSeen)
	}
}

// TestMergeBeatFuehrtWerkzeugeZusammen: die Oberfläche meldet ihren Pfad, der
// Worker meldet andere Werkzeuge ohne diesen Eintrag. Beide Angaben müssen
// erhalten bleiben, sonst kann der Hub den Desktop nicht aktualisieren.
func TestMergeBeatFuehrtWerkzeugeZusammen(t *testing.T) {
	ui := beat{Name: "worker", LastSeen: "2026-01-01T00:00:00Z",
		Tools: map[string]string{"sesame-desktop": `C:pp\sesame-desktop.exe`, "git": `C:\git\git.exe`}}
	arbeit := beat{Name: "worker", Worker: true, LastSeen: "2026-01-01T00:01:00Z",
		Tools: map[string]string{"git": `C:\git\git.exe`, "python": `C:\py\python.exe`}}

	got := mergeBeat(ui, true, arbeit)
	if got.Tools["sesame-desktop"] == "" {
		t.Fatal("Worker-Meldung hat den Desktop-Pfad geloescht")
	}
	if got.Tools["python"] == "" {
		t.Fatal("Werkzeug des Workers fehlt")
	}
	if got.WorkerSeen == "" {
		t.Fatal("Worker-Marke fehlt")
	}
}
