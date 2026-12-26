package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Client- und Desktop-Pakete liegen nebeneinander und haben eigene
// Versionsstaende: der Desktop darf die Client-Version nicht hochziehen und
// eine alte Desktop-Fassung nicht die neue verdraengen.
func TestLocalClientUpdateSeparatesDesktop(t *testing.T) {
	dir := t.TempDir()
	write := func(ver, name string) {
		d := filepath.Join(dir, ver)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("0.6.5", "sesame-desktop.exe")
	write("0.6.7", "sesame-desktop.exe")
	write("0.17.1", "sesame-windows-amd64.exe")
	write("0.17.1", "sesame-linux-amd64")
	write("0.16.0", "sesame-windows-amd64.exe")

	info, err := localClientUpdate(dir, "http://hub:7331")
	if err != nil {
		t.Fatal(err)
	}
	if info.Latest != "0.17.1" {
		t.Fatalf("latest = %q, erwartet 0.17.1", info.Latest)
	}
	if info.Desktop != "0.6.7" {
		t.Fatalf("desktop = %q, erwartet 0.6.7", info.Desktop)
	}
	if !strings.HasSuffix(info.DesktopURL, "/client/0.6.7/sesame-desktop.exe") {
		t.Fatalf("desktop_url = %q", info.DesktopURL)
	}
	if info.Assets["windows-amd64"] == "" || info.Assets["linux-amd64"] == "" {
		t.Fatalf("Assets unvollstaendig: %v", info.Assets)
	}
	if _, ok := info.Assets["desktop-windows-amd64"]; ok {
		t.Fatal("der Desktop darf nicht als Client-Paket auftauchen")
	}
}

// Ohne Desktop-Paket bleibt das Feld leer - alte Hubs verhalten sich wie bisher.
func TestLocalClientUpdateWithoutDesktop(t *testing.T) {
	dir := t.TempDir()
	d := filepath.Join(dir, "0.17.1")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "sesame-linux-amd64"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := localClientUpdate(dir, "http://hub:7331")
	if err != nil {
		t.Fatal(err)
	}
	if info.Desktop != "" || info.DesktopURL != "" {
		t.Fatalf("Desktop-Felder muessen leer bleiben: %+v", info)
	}
}
