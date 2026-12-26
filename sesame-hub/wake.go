// wake.go — einen ausgeschalteten Rechner aufwecken, bevor ein Auftrag kommt.
//
// Bei manchen Rechnern ist Wake-on-LAN unbrauchbar: das Magic Packet wirkt nur
// wenige Minuten nach dem Ausschalten. Der verlaessliche Weg ist ein physischer
// Tastendruck ueber den Fingerbot. Der Hub loest ihn aus, indem er eine Marke in
// den Tauschordner legt — der Weckdienst auf dem NAS drueckt und raeumt sie ab.
//
// SICHERHEIT: ein Druck auf einen LAUFENDEN Rechner faehrt ihn herunter. Deshalb
// nur wecken, wenn kein Lebenszeichen vorliegt (oder ausdruecklich force).
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// wakeMarker liefert den Markennamen fuer einen Rechner — aus der Konfiguration
// (peer.wake) oder abgeleitet aus dem Namen.
func wakeMarker(f *Fleet, name string) string {
	if f == nil {
		return ""
	}
	for _, net := range f.Networks {
		for _, p := range net.Peers {
			if !strings.EqualFold(strings.TrimSpace(p.Name), strings.TrimSpace(name)) {
				continue
			}
			if strings.TrimSpace(p.Wake) != "" {
				return strings.TrimSpace(p.Wake)
			}
			return "weckruf-" + strings.ToLower(strings.TrimSpace(p.Name))
		}
	}
	return ""
}

// machineOnline sagt, ob der Rechner in den letzten Minuten ein Lebenszeichen
// geschickt hat.
func machineOnline(name string, within time.Duration) bool {
	beatsMu.Lock()
	b, ok := beats[name]
	beatsMu.Unlock()
	if !ok {
		return false
	}
	t, err := time.Parse(time.RFC3339, b.LastSeen)
	return err == nil && time.Since(t) < within
}

// wakeMachine legt die Weckmarke ab. force uebergeht die Lebenszeichen-Pruefung.
func wakeMachine(f *Fleet, exchangeDir, name string, force bool) (map[string]any, error) {
	marker := wakeMarker(f, name)
	if marker == "" {
		return nil, fmt.Errorf("%s ist dem Hub nicht bekannt — dann gibt es auch keinen Weckweg", name)
	}
	if !force && machineOnline(name, 5*time.Minute) {
		return nil, fmt.Errorf("%s läuft noch (Lebenszeichen unter 5 Minuten) — ein Knopfdruck würde ihn herunterfahren. Mit force trotzdem wecken", name)
	}
	path := filepath.Join(exchangeDir, marker)
	if err := os.MkdirAll(exchangeDir, 0o750); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o640); err != nil {
		return nil, fmt.Errorf("Weckmarke nicht ablegbar: %v", err)
	}
	return map[string]any{
		"ok": true, "machine": name, "marker": marker,
		"hint": "der Weckdienst auf dem NAS drückt und räumt die Marke ab (~30 s bis der Rechner atmet)",
	}, nil
}
