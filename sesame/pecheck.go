// pecheck.go — ist eine geladene EXE für DIESEN Rechner gebaut?
//
// Bisher wurde nur Größe und der "MZ"-Kopf geprüft. Eine Datei für die falsche
// Prozessor-Architektur (oder eine halb geladene) besteht beides und scheitert
// erst beim Start mit "Diese App kann auf dem PC nicht ausgeführt werden".
package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"runtime"
)

// PE-Maschinenkennungen
const (
	machineI386  = 0x014c
	machineAMD64 = 0x8664
	machineARM64 = 0xAA64
	machineARM   = 0x01c0
)

// expectedMachine sagt, welche Kennung zu diesem Prozess gehört.
func expectedMachine() uint16 {
	switch runtime.GOARCH {
	case "amd64":
		return machineAMD64
	case "arm64":
		return machineARM64
	case "arm":
		return machineARM
	case "386":
		return machineI386
	}
	return 0
}

func machineName(m uint16) string {
	switch m {
	case machineAMD64:
		return "x64"
	case machineARM64:
		return "ARM64"
	case machineARM:
		return "ARM"
	case machineI386:
		return "32-Bit x86"
	}
	return fmt.Sprintf("unbekannt (0x%04x)", m)
}

// exeMachine liest die Prozessor-Kennung aus dem PE-Kopf.
func exeMachine(path string) (uint16, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	head := make([]byte, 0x40)
	if _, err := io.ReadFull(f, head); err != nil {
		return 0, fmt.Errorf("zu kurz für einen EXE-Kopf")
	}
	if head[0] != 'M' || head[1] != 'Z' {
		return 0, fmt.Errorf("kein Windows-Programm (kein MZ-Kopf)")
	}
	off := int64(binary.LittleEndian.Uint32(head[0x3c:]))
	if off <= 0 || off > 1<<20 {
		return 0, fmt.Errorf("unbrauchbarer Programm-Kopf")
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	// "PE\0\0" sind vier Bytes, danach kommt sofort die Prozessor-Kennung.
	sig := make([]byte, 4)
	if _, err := io.ReadFull(f, sig); err != nil {
		return 0, fmt.Errorf("Programm-Kopf unvollständig")
	}
	if sig[0] != 'P' || sig[1] != 'E' || sig[2] != 0 || sig[3] != 0 {
		return 0, fmt.Errorf("kein PE-Programm")
	}
	m := make([]byte, 2)
	if _, err := io.ReadFull(f, m); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint16(m), nil
}

// checkExeFit prüft, ob die Datei auf DIESEM Rechner laufen kann.
func checkExeFit(path string) error {
	got, err := exeMachine(path)
	if err != nil {
		return err
	}
	want := expectedMachine()
	if want != 0 && got != want {
		return fmt.Errorf("die geladene Datei ist für %s gebaut, dieser Rechner ist %s — nicht getauscht",
			machineName(got), machineName(want))
	}
	return nil
}

// sha256Of bildet die Prüfsumme einer Datei.
func sha256Of(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// checkDigest vergleicht die Prüfsumme mit der Angabe des Hubs.
func checkDigest(path, want string) error {
	if want == "" {
		return nil
	}
	got, err := sha256Of(path)
	if err != nil {
		return err
	}
	if !equalFold(got, want) {
		return fmt.Errorf("Prüfsumme stimmt nicht (geladen %s…, erwartet %s…) — nicht getauscht",
			got[:12], want[:12])
	}
	return nil
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'F' {
			ca += 32
		}
		if cb >= 'A' && cb <= 'F' {
			cb += 32
		}
		if ca != cb {
			return false
		}
	}
	return true
}
