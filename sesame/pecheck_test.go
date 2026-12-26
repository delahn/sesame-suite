package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// fakePE schreibt eine minimale Datei mit gültigem PE-Kopf und gewünschter
// Prozessor-Kennung.
func fakePE(t *testing.T, machine uint16) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "probe.exe")

	buf := make([]byte, 0x400)
	buf[0], buf[1] = 'M', 'Z'
	binary.LittleEndian.PutUint32(buf[0x3c:], 0x80) // PE-Kopf bei 0x80
	copy(buf[0x80:], []byte{'P', 'E', 0, 0})
	binary.LittleEndian.PutUint16(buf[0x84:], machine)
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// Die eigene Architektur wird erkannt und passt.
func TestCheckExeFitOwnMachine(t *testing.T) {
	path := fakePE(t, expectedMachine())
	if err := checkExeFit(path); err != nil {
		t.Fatalf("eigene Architektur muss passen: %v", err)
	}
}

// Eine Datei für einen anderen Prozessor wird abgelehnt — sonst kommt beim
// Start "Diese App kann auf dem PC nicht ausgeführt werden".
func TestCheckExeFitForeignMachine(t *testing.T) {
	foreign := uint16(machineARM64)
	if expectedMachine() == foreign {
		foreign = machineAMD64
	}
	err := checkExeFit(fakePE(t, foreign))
	if err == nil {
		t.Fatal("fremde Architektur muss abgelehnt werden")
	}
}

// Kein PE-Kopf = keine gültige EXE.
func TestCheckExeFitNoPE(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "kaputt.exe")
	if err := os.WriteFile(path, []byte("MZ zu kurz"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkExeFit(path); err == nil {
		t.Fatal("unvollständige Datei muss abgelehnt werden")
	}
}

// Prüfsumme: stimmt / stimmt nicht.
func TestCheckDigest(t *testing.T) {
	path := fakePE(t, expectedMachine())
	sum, err := sha256Of(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkDigest(path, sum); err != nil {
		t.Fatalf("gleiche Summe muss durchgehen: %v", err)
	}
	if err := checkDigest(path, "0000000000000000000000000000000000000000000000000000000000000000"); err == nil {
		t.Fatal("falsche Summe muss abgelehnt werden")
	}
	if err := checkDigest(path, ""); err != nil {
		t.Fatalf("ohne Angabe darf nicht geprüft werden: %v", err)
	}
}
