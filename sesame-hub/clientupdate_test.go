package main

// Versionswaehler und Paketordnung des Hub-Auslieferungslagers muessen sitzen:
// die hoechste Zahl gewinnt, Beinamen zaehlen nicht.

import "testing"

func TestVerLess(t *testing.T) {
	if !verLess("0.9.9", "0.10.0") {
		t.Fatal("0.9.9 muss kleiner als 0.10.0 sein (Zahlen, nicht Text)")
	}
	if verLess("0.16.0", "0.16.0") {
		t.Fatal("gleich ist nicht kleiner")
	}
	if verLess("0.16.1", "0.16.0") {
		t.Fatal("hoehere Version darf nicht kleiner sein")
	}
	if !verLess("v0.15.4", "0.16.0") {
		t.Fatal("v-Praefix muss egal sein")
	}
}

func TestHubAssetKey(t *testing.T) {
	if k, ok := hubAssetKey("sesame-windows-amd64.exe"); !ok || k != "windows-amd64" {
		t.Fatalf("windows-Paket falsch: %q %v", k, ok)
	}
	if k, ok := hubAssetKey("sesame-linux-arm64"); !ok || k != "linux-arm64" {
		t.Fatalf("linux-Paket falsch: %q %v", k, ok)
	}
	for _, n := range []string{"sesame", "sesame.exe", "sesame-hub-linux-amd64"} {
		if _, ok := hubAssetKey(n); ok {
			t.Fatalf("%s darf nicht zaehlen", n)
		}
	}
}
