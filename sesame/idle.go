package main

// idle.go — Leerlauf-Abschaltung für den Worker.
//
// Die Regel ist einfach: die Uhr läuft ab dem letzten Auftrag. Ist die
// Zeitspanne um, wird genau EINMAL ausgeschaltet. Kommt danach ein neuer
// Auftrag, beginnt eine neue Spanne — sonst wird nicht weiter genervt. Wer
// mittendrin am Rechner sitzt, merkt es daran, dass der Abschaltbefehl eine
// Gnadenfrist hat (Windows: shutdown /s /t 60) und sich abbrechen lässt.
//
// Bewusst nicht im Hub: nur der Worker weiß, wann er zuletzt gearbeitet hat.

import (
	"fmt"
	"os/exec"
	"runtime"
	"time"
)

// idleDue sagt, ob jetzt ausgeschaltet werden soll. fired verhindert das
// Dauerfeuer, after=0 schaltet die Regel ab.
func idleDue(after time.Duration, lastJob time.Time, fired bool, now time.Time) bool {
	if after <= 0 || fired {
		return false
	}
	return now.Sub(lastJob) >= after
}

// defaultShutdownCommand ist der Abschaltbefehl des Systems. Die Gnadenfrist
// ist Absicht: sie gibt dem Bediener die Möglichkeit, den Vorgang zu merken
// und abzubrechen.
func defaultShutdownCommand() string {
	if runtime.GOOS == "windows" {
		return "shutdown /s /t 60 /f"
	}
	return "systemctl poweroff"
}

// runShutdown führt den Abschaltbefehl aus — über die Shell des Systems, weil
// der Befehl Argumente enthält.
func runShutdown(command string) error {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", command)
	} else {
		cmd = exec.Command("sh", "-c", command)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v (%s)", err, string(out))
	}
	return nil
}
