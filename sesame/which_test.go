package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestIsStoreStubErkenntPlatzhalter: die Store-Hülle liegt in ...\WindowsApps
// und ist leer. Beides darf nicht als Werkzeug gelten.
func TestIsStoreStubErkenntPlatzhalter(t *testing.T) {
	stub := `C:\Users\beispiel\AppData\Local\Microsoft\WindowsApps\python3.exe`
	fi, err := os.Stat(os.Args[0]) // irgendeine echte Datei als Größenlieferant
	if err != nil {
		t.Fatal(err)
	}
	if !isStoreStub(stub, fi) {
		t.Fatalf("Store-Pfad nicht erkannt: %s", stub)
	}
	echt := `C:\Users\beispiel\AppData\Local\Programs\Python\Python312\python.exe`
	if isStoreStub(echt, fi) {
		t.Fatalf("echte Installation faelschlich abgelehnt: %s", echt)
	}
}

// TestWhichUeberspringtLeereDatei: ein leeres Programm im PATH wird
// übergangen, das nächste genommen (nur unter Windows, weil dort die
// Store-Hüllen leer sind).
func TestWhichUeberspringtLeereDatei(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("leere Hüllen sind ein Windows-Fall")
	}
	dir := t.TempDir()
	leer := filepath.Join(dir, "probe.cmd")
	if err := os.WriteFile(leer, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	alt := os.Getenv("PATH")
	defer os.Setenv("PATH", alt)
	os.Setenv("PATH", dir)
	if got := which("probe"); got != "" {
		t.Fatalf("leere Datei als Werkzeug gemeldet: %q", got)
	}
}
