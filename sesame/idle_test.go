package main

import (
	"testing"
	"time"
)

// Die Uhr läuft ab dem letzten Auftrag, nicht ab dem Start.
func TestIdleDueAfterLastJob(t *testing.T) {
	now := time.Now()
	last := now.Add(-61 * time.Minute)
	if !idleDue(60*time.Minute, last, false, now) {
		t.Fatal("nach 61 Minuten Leerlauf muss ausgeschaltet werden")
	}
	if idleDue(60*time.Minute, now.Add(-59*time.Minute), false, now) {
		t.Fatal("vor Ablauf der Stunde darf nichts passieren")
	}
}

// Genau einmal: nach dem Ausschalten nicht wieder.
func TestIdleFiresOnlyOnce(t *testing.T) {
	now := time.Now()
	last := now.Add(-3 * time.Hour)
	if !idleDue(60*time.Minute, last, false, now) {
		t.Fatal("erste Runde muss auslösen")
	}
	if idleDue(60*time.Minute, last, true, now) {
		t.Fatal("nach dem Ausschalten darf nicht erneut ausgelöst werden")
	}
}

// Ein neuer Auftrag stellt die Uhr zurück (fired wird an der Aufrufstelle
// zurückgesetzt, hier nur die Zeit).
func TestIdleResetsWithNewJob(t *testing.T) {
	now := time.Now()
	if idleDue(60*time.Minute, now, false, now) {
		t.Fatal("frischer Auftrag darf nicht sofort ausschalten")
	}
}

// after=0 schaltet die Regel ab.
func TestIdleDisabledByZero(t *testing.T) {
	now := time.Now()
	if idleDue(0, now.Add(-10*time.Hour), false, now) {
		t.Fatal("ohne --shutdown-after darf nie ausgeschaltet werden")
	}
}

// Der Standardbefehl enthält eine Gnadenfrist, damit man ihn merkt.
func TestDefaultShutdownCommand(t *testing.T) {
	cmd := defaultShutdownCommand()
	if cmd == "" {
		t.Fatal("kein Abschaltbefehl")
	}
}
