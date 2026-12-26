package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Ein neues Geraet braucht eine Stelle, die zeigt, was es gibt: Kern je
// Plattform, Desktop als eigene Sorte, neueste Fassung zuerst.
func TestScanDownloadsListsBothKinds(t *testing.T) {
	dir := t.TempDir()
	write := func(ver, name, body string) {
		d := filepath.Join(dir, ver)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("0.17.1", "sesame-windows-amd64.exe", "alt")
	write("0.17.2", "sesame-windows-amd64.exe", "windows")
	write("0.17.2", "sesame-linux-amd64", "linux")
	write("0.6.7", "sesame-desktop.exe", "desktop")
	write("0.17.2", "liesmich.txt", "kein Paket")

	got, err := scanDownloads(dir, "http://hub:7331")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("%d Eintraege, erwartet 4: %+v", len(got), got)
	}
	if got[0].Version != "0.17.2" || got[0].Kind != "client" {
		t.Fatalf("erster Eintrag: %+v", got[0])
	}
	// Der Desktop taucht als eigene Sorte auf, mit eigener Fassung.
	var desk *downloadEntry
	for i := range got {
		if got[i].Kind == "desktop" {
			desk = &got[i]
		}
	}
	if desk == nil || desk.Version != "0.6.7" || desk.Platform != "windows-amd64" {
		t.Fatalf("Desktop-Eintrag: %+v", desk)
	}
	if got[0].SHA256 == "" {
		t.Fatal("Pruefsumme fehlt")
	}
	if got[0].Size == 0 || got[0].URL == "" {
		t.Fatalf("Groesse oder Adresse fehlt: %+v", got[0])
	}
}

// Die Pruefsumme wird zwischengespeichert: ein 50-MB-Paket darf nicht bei
// jedem Aufruf erneut gelesen werden.
func TestFileSHACache(t *testing.T) {
	f := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(f, []byte("inhalt"), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(f)
	a := shaCached(f, fi.Size(), fi.ModTime())
	b := shaCached(f, fi.Size(), fi.ModTime())
	if a == "" || a != b {
		t.Fatalf("Pruefsumme unstet: %q / %q", a, b)
	}
}
