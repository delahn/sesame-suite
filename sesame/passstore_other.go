//go:build !windows

package main

// Ohne DPAPI gibt es keinen systemweiten Schlüsselbund, den jedes Binary ohne
// Zusatzpaket erreicht. Die Datei liegt deshalb mit Modus 0600 im
// Benutzer-Konfigurationsverzeichnis — Schutz durch Dateirechte.

func secretProtect(data []byte) ([]byte, error) {
	return append([]byte(nil), data...), nil
}

func secretUnprotect(data []byte) ([]byte, error) {
	return append([]byte(nil), data...), nil
}
