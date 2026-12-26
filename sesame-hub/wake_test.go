package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fleetWithWake() *Fleet {
	return &Fleet{Version: 2, Networks: []Hub{{
		Name: "heute", Peers: []Peer{
			{Name: "worker"},                      // ohne eigenes Feld -> weckruf-worker
			{Name: "server", Wake: "weckruf-nas"}, // eigener Name
		},
	}}}
}

// Der Markenname kommt aus der Konfiguration oder wird abgeleitet.
func TestWakeMarker(t *testing.T) {
	f := fleetWithWake()
	if got := wakeMarker(f, "worker"); got != "weckruf-worker" {
		t.Fatalf("worker: %q", got)
	}
	if got := wakeMarker(f, "Server"); got != "weckruf-nas" {
		t.Fatalf("server: %q", got)
	}
	if got := wakeMarker(f, "fremd"); got != "" {
		t.Fatalf("unbekannter Rechner muss leer sein: %q", got)
	}
}

// Ausgeschaltet: Marke wird abgelegt.
func TestWakeWritesMarker(t *testing.T) {
	dir := t.TempDir()
	info, err := wakeMachine(fleetWithWake(), dir, "worker", false)
	if err != nil {
		t.Fatalf("unerwarteter Fehler: %v", err)
	}
	if info["marker"] != "weckruf-worker" {
		t.Fatalf("falsche Marke: %v", info["marker"])
	}
	if _, err := os.Stat(filepath.Join(dir, "weckruf-worker")); err != nil {
		t.Fatalf("Marke fehlt: %v", err)
	}
}

// Läuft der Rechner, wird NICHT gedrückt — ein Druck würde ihn ausschalten.
func TestWakeRefusesWhileRunning(t *testing.T) {
	dir := t.TempDir()
	beatsMu.Lock()
	beats["worker"] = beat{Name: "worker", LastSeen: time.Now().UTC().Format(time.RFC3339)}
	beatsMu.Unlock()
	defer func() {
		beatsMu.Lock()
		delete(beats, "worker")
		beatsMu.Unlock()
	}()

	if _, err := wakeMachine(fleetWithWake(), dir, "worker", false); err == nil {
		t.Fatal("laufender Rechner darf nicht geweckt werden")
	}
	if _, err := os.Stat(filepath.Join(dir, "weckruf-worker")); err == nil {
		t.Fatal("es darf keine Marke entstehen")
	}
	// Ausdrücklich erlaubt bleibt erlaubt.
	if _, err := wakeMachine(fleetWithWake(), dir, "worker", true); err != nil {
		t.Fatalf("force muss durchgehen: %v", err)
	}
}

// Unbekannter Rechner: klare Meldung statt stiller Marke.
func TestWakeUnknownMachine(t *testing.T) {
	if _, err := wakeMachine(fleetWithWake(), t.TempDir(), "fremd", false); err == nil {
		t.Fatal("unbekannter Rechner muss einen Fehler geben")
	}
}
