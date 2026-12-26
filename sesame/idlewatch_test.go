package main

import (
	"testing"
	"time"
)

func info(since int, queued, running int, last string) idleInfo {
	return idleInfo{OK: true, Machine: "worker", SinceSeconds: since,
		Queued: queued, Running: running, LastFinished: last}
}

// Vor Ablauf der Zeit passiert nichts.
func TestIdleNotYet(t *testing.T) {
	if idleDueNow(info(600, 0, 0, "A"), 60*time.Minute, "", 2*time.Hour) {
		t.Fatal("nach 10 Minuten darf nichts passieren")
	}
}

// Abgelaufen und noch nicht gefeuert: einmal ausschalten.
func TestIdleFires(t *testing.T) {
	if !idleDueNow(info(3700, 0, 0, "A"), 60*time.Minute, "", 2*time.Hour) {
		t.Fatal("nach gut einer Stunde muss ausgeschaltet werden")
	}
}

// Für diesen Anlass wurde schon gefeuert — nicht noch einmal.
func TestIdleNoRepeat(t *testing.T) {
	if idleDueNow(info(3700, 0, 0, "A"), 60*time.Minute, "A", 2*time.Hour) {
		t.Fatal("nach dem Ausschalten darf nicht erneut gefeuert werden")
	}
}

// Ein neuer Auftrag (anderer Anker) beginnt eine neue Spanne.
func TestIdleNewAnchor(t *testing.T) {
	if !idleDueNow(info(3700, 0, 0, "B"), 60*time.Minute, "A", 2*time.Hour) {
		t.Fatal("neuer Anker muss wieder auslösen dürfen")
	}
}

// Wartende oder laufende Arbeit blockiert.
func TestIdleBlockedByWork(t *testing.T) {
	if idleDueNow(info(9000, 1, 0, "A"), 60*time.Minute, "", 2*time.Hour) {
		t.Fatal("wartender Auftrag darf das Ausschalten verhindern")
	}
	if idleDueNow(info(9000, 0, 1, "A"), 60*time.Minute, "", 2*time.Hour) {
		t.Fatal("laufender Auftrag darf das Ausschalten verhindern")
	}
}

// Ohne je gelaufenen Auftrag gibt es keinen Anker — dann nicht ausschalten.
func TestIdleNoAnchor(t *testing.T) {
	if idleDueNow(info(-1, 0, 0, ""), 60*time.Minute, "", 2*time.Hour) {
		t.Fatal("ohne letzten Auftrag darf nicht ausgeschaltet werden")
	}
}

// Ein frisch gestarteter Wächter darf nicht rückwirkend ausschalten: der
// Rechner war stundenlang untätig, aber der Wächter sieht erst seit Minuten zu.
func TestIdleFreshWatcherDoesNotFire(t *testing.T) {
	if idleDueNow(info(36000, 0, 0, "A"), 60*time.Minute, "", 5*time.Minute) {
		t.Fatal("frischer Wächter hat rückwirkend ausgeschaltet")
	}
	if !idleDueNow(info(36000, 0, 0, "A"), 60*time.Minute, "", 61*time.Minute) {
		t.Fatal("nach eigener Beobachtungszeit muss ausgeschaltet werden")
	}
}
