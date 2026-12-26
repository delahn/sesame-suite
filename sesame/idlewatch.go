// idlewatch.go — der Nebenprozess, der nur eine Aufgabe hat.
//
// `sesame idle-watch` fragt den Hub, seit wann dieser Rechner untätig ist.
// Läuft die eingestellte Zeit ab, meldet er EINEN Ausschalt-Auftrag an den Hub
// (der ihn an genau diesen Rechner gibt) — oder führt ihn mit --local selbst
// aus. Danach ist Ruhe: erst wenn wieder ein Auftrag gelaufen ist, beginnt eine
// neue Spanne.
//
// Warum ein eigener Prozess: der Worker wird davon nicht angefasst. Ein
// Schalter in der App startet und beendet nur diesen Wächter — ein laufender
// Auftrag wird nie unterbrochen, und der Worker braucht kein Zeitgefühl.
package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"
)

type idleInfo struct {
	OK           bool   `json:"ok"`
	Machine      string `json:"machine"`
	LastFinished string `json:"last_finished"`
	SinceSeconds int    `json:"since_seconds"`
	Queued       int    `json:"queued"`
	Running      int    `json:"running"`
}

// idleDueNow entscheidet, ob ausgeschaltet werden soll. Zwei Anker zählen:
//
//   - lastFinished: solange sich der letzte Auftrag nicht ändert, wird höchstens
//     einmal gefeuert (kein Dauerfeuer).
//   - watching: der Wächter zählt NUR die Zeit, die er selbst zusieht. Ein frisch
//     gestarteter Wächter darf nicht sofort ausschalten, weil der Rechner schon
//     stundenlang untätig war — sonst feuert er genau dann, wenn man ihn gerade
//     eingeschaltet hat.
func idleDueNow(info idleInfo, after time.Duration, lastFiredFor string, watching time.Duration) bool {
	if info.Queued > 0 || info.Running > 0 {
		return false // es wartet oder läuft Arbeit
	}
	if info.SinceSeconds < 0 {
		return false // noch nie etwas gelaufen — nichts, woran die Uhr hängen könnte
	}
	if watching < after {
		return false // selbst noch nicht lange genug zugesehen
	}
	if time.Duration(info.SinceSeconds)*time.Second < after {
		return false
	}
	return info.LastFinished != lastFiredFor
}

// submitShutdown reiht den Ausschalt-Auftrag beim Hub ein — mit dem Rechnernamen
// als Tag, damit ihn genau dieser Rechner holt.
func submitShutdown(hub, machine, command string) (string, error) {
	// Die Shell richtet sich nach dem Rechner, auf dem der Wächter läuft —
	// dort wird der Befehl ausgeführt, nicht auf dem Hub.
	shell := "sh"
	if runtime.GOOS == "windows" {
		shell = "powershell"
	}
	var out struct {
		ID string `json:"id"`
	}
	// hubRequest marshalt selbst — hier also eine Map, keine fertigen Bytes.
	if _, err := hubRequest(hub, http.MethodPost, "/jobs", map[string]any{
		"title":   "Leerlauf — ausschalten",
		"command": command,
		"shell":   shell,
		"tags":    []string{strings.ToLower(machine)},
	}, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

func fetchIdle(hub, machine string) (idleInfo, error) {
	var info idleInfo
	_, err := hubRequest(hub, http.MethodGet, "/idle/"+machine, nil, &info)
	return info, err
}

func cmdIdleWatch(args []string) int {
	fs := flag.NewFlagSet("idle-watch", flag.ExitOnError)
	hubFlag := fs.String("hub", "", "Hub-Adresse")
	nameFlag := fs.String("name", "", "Rechnername (Standard: Hostname)")
	cfgPath := fs.String("config", "", "versiegeltes Bundle — liefert Rechnername und Hub")
	pf := fs.String("passphrase-file", "", "Datei mit der Passphrase")
	after := fs.Duration("after", 60*time.Minute, "Leerlaufzeit bis zum Ausschalten")
	command := fs.String("command", defaultShutdownCommand(), "Ausschaltbefehl")
	poll := fs.Duration("poll", 60*time.Second, "Abstand der Nachfrage beim Hub")
	local := fs.Bool("local", false, "Befehl hier ausführen statt beim Hub einzureihen")
	dry := fs.Bool("dry-run", false, "nur zeigen, was passieren würde")
	once := fs.Bool("once", false, "einmal prüfen, dann beenden")
	_ = fs.Parse(args)

	var cfg *Config
	if *cfgPath != "" {
		loaded, err := loadSealed(*cfgPath, *pf)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 2
		}
		cfg = loaded
	}
	hub := hubURL("", *hubFlag)
	if cfg != nil {
		hub = hubURL(cfg.Agent.Hub, *hubFlag)
	}
	if hub == "" {
		fmt.Fprintln(os.Stderr, "error: --hub http://host:7331 fehlt")
		return 2
	}
	name := strings.TrimSpace(*nameFlag)
	if name == "" && cfg != nil {
		name = strings.TrimSpace(cfg.Agent.Name)
		if name == "" {
			name = strings.TrimSpace(cfg.Name)
		}
	}
	if name == "" {
		name, _ = os.Hostname()
	}
	if *after <= 0 {
		fmt.Fprintln(os.Stderr, "error: --after muss größer als 0 sein")
		return 2
	}
	if *poll <= 0 {
		*poll = 60 * time.Second
	}

	watchStart := time.Now()
	lastFiredFor := ""
	fired := 0
	for {
		info, err := fetchIdle(hub, name)
		if err != nil {
			fmt.Fprintln(os.Stderr, "idle:", err)
		} else if idleDueNow(info, *after, lastFiredFor, time.Since(watchStart)) {
			idleSince := time.Duration(info.SinceSeconds) * time.Second
			if *dry {
				fmt.Printf("würde ausschalten: %s ist seit %s untätig\n",
					name, idleSince.Round(time.Second))
			} else if *local {
				fmt.Printf("Leerlauf %s — führe aus: %s\n", idleSince.Round(time.Second), *command)
				if err := runShutdown(*command); err != nil {
					fmt.Fprintln(os.Stderr, "aus:", err)
				}
			} else {
				id, err := submitShutdown(hub, name, *command)
				if err != nil {
					fmt.Fprintln(os.Stderr, "einreihen:", err)
				} else {
					fmt.Printf("Leerlauf %s — Auftrag %s eingereiht: %s\n",
						idleSince.Round(time.Second), id, *command)
				}
			}
			// Der Anker verhindert das Dauerfeuer: erst ein neuer Auftrag auf
			// diesem Rechner setzt eine neue Spanne.
			lastFiredFor = info.LastFinished
			fired++
		}
		if *once {
			if fired == 0 {
				fmt.Println("nichts zu tun")
			}
			return 0
		}
		time.Sleep(*poll)
	}
}
