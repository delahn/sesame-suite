// selfupdate.go — der Worker holt sich seine eigene neue Fassung.
//
// Kein Installationsprogramm: die laufende EXE wird umbenannt (unter Windows
// erlaubt, Löschen wäre es nicht), die neue an ihre Stelle gelegt und der
// Worker mit denselben Argumenten neu gestartet. Der Tausch läuft in einem
// winzigen Helfer, der auf das Ende DIESES Prozesses wartet — sonst würde er
// sich selbst den Boden wegziehen.
package main

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type hubPacket struct {
	Kind     string `json:"kind"`
	Version  string `json:"version"`
	Platform string `json:"platform"`
	File     string `json:"file"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	URL      string `json:"url"`
}

type hubDownloads struct {
	OK      bool              `json:"ok"`
	Latest  map[string]string `json:"latest"`
	Packets []hubPacket       `json:"packets"`
}

// platformTag ist die Kennzeichnung, unter der der Hub Pakete ablegt.
func platformTag() string { return runtime.GOOS + "-" + runtime.GOARCH }

// clientPacketFromHub sucht das Client-Paket für dieses System.
func clientPacketFromHub(hub string) (hubPacket, string, error) {
	var dl hubDownloads
	if _, err := hubRequest(hub, http.MethodGet, "/downloads", nil, &dl); err != nil {
		return hubPacket{}, "", err
	}
	want := ""
	for k, v := range dl.Latest {
		if k == "client" {
			want = v
		}
	}
	if want == "" {
		return hubPacket{}, "", fmt.Errorf("der Hub nennt keine Client-Fassung")
	}
	for _, p := range dl.Packets {
		if p.Kind == "client" && p.Version == want && p.Platform == platformTag() {
			return p, want, nil
		}
	}
	return hubPacket{}, want, fmt.Errorf("kein Paket für %s (Hub bietet %s)", platformTag(), want)
}

// swapScript startet den Tausch nach dem Ende dieses Prozesses.
func swapScript(exe, fresh string, args []string) *exec.Cmd {
	quoted := make([]string, 0, len(args))
	for _, a := range args {
		if strings.ContainsAny(a, " \t\"") {
			quoted = append(quoted, `"`+strings.ReplaceAll(a, `"`, `\"`)+`"`)
		} else {
			quoted = append(quoted, a)
		}
	}
	argLine := strings.Join(quoted, " ")
	if runtime.GOOS == "windows" {
		// Erst alle Instanzen dieser Datei beenden — sonst laufen zwei Prozesse
		// gegeneinander und der neue kommt nicht an den Port.
		kill := fmt.Sprintf("Get-Process -Name '%s' -ErrorAction SilentlyContinue | "+
			"Where-Object { $_.Path -eq '%s' } | Stop-Process -Force -ErrorAction SilentlyContinue; ",
			strings.TrimSuffix(filepath.Base(exe), filepath.Ext(exe)), exe)
		script := fmt.Sprintf(
			"Start-Sleep -Milliseconds 1500; %s"+
				"Start-Sleep -Milliseconds 900; "+
				"Unblock-File -LiteralPath '%s' -ErrorAction SilentlyContinue; "+
				"Move-Item -LiteralPath '%s' -Destination '%s.old' -Force -ErrorAction SilentlyContinue; "+
				"Move-Item -LiteralPath '%s' -Destination '%s' -Force; "+
				"$c = Get-ChildItem Cert:\\CurrentUser\\My -CodeSigningCert -ErrorAction SilentlyContinue | "+
				"Where-Object { $_.Subject -like '*sesame*' } | Select-Object -First 1; "+
				"if ($c) { Set-AuthenticodeSignature -FilePath '%s' -Certificate $c | Out-Null }; "+
				"Start-Process -FilePath '%s' -ArgumentList '%s'",
			kill, fresh, exe, exe, fresh, exe, exe, exe, strings.ReplaceAll(argLine, "'", "''"))
		return exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", script)
	}
	// Linux/macOS: nach dem Ende tauschen und neu starten.
	script := fmt.Sprintf("sleep 1; pkill -f '%s' 2>/dev/null; sleep 1; "+
		"mv -f '%s' '%s.old' 2>/dev/null; mv -f '%s' '%s'; exec '%s' %s",
		exe, exe, exe, fresh, exe, exe, argLine)
	return exec.Command("sh", "-c", script)
}

// installSelf lädt die neue Fassung neben die laufende und stößt den Tausch an.
// Der Aufrufer beendet sich danach; der Helfer übernimmt.
func installSelf(hub string, out func(string)) (bool, error) {
	exe, err := os.Executable()
	if err != nil {
		return false, err
	}
	exe, _ = filepath.Abs(exe)
	pkt, want, err := clientPacketFromHub(hub)
	if err != nil {
		return false, err
	}
	if !naturalLess(strings.TrimPrefix(version, "v"), strings.TrimPrefix(want, "v")) {
		out("Client bereits aktuell: " + version)
		return false, nil
	}

	fresh := exe + ".new"
	_ = os.Remove(fresh)
	out(fmt.Sprintf("hole Client %s (%s, %.1f MB)", want, pkt.Platform, float64(pkt.Size)/1048576))
	if err := downloadTo(pkt.URL, filepath.Base(fresh), filepath.Dir(fresh)); err != nil {
		return false, fmt.Errorf("Download fehlgeschlagen: %v", err)
	}
	fi, err := os.Stat(fresh)
	if err != nil || fi.Size() < 1<<20 {
		_ = os.Remove(fresh)
		return false, fmt.Errorf("die geladene Datei ist zu klein — nicht getauscht")
	}
	// Prüfsumme aus der Hub-Antwort, dann die Prozessor-Architektur: eine Datei
	// für den falschen Prozessor startet nie und lässt sich nur mühsam zurückholen.
	if err := checkDigest(fresh, pkt.SHA256); err != nil {
		_ = os.Remove(fresh)
		return false, err
	}
	if runtime.GOOS == "windows" {
		if err := checkExeFit(fresh); err != nil {
			_ = os.Remove(fresh)
			return false, err
		}
	}

	args := os.Args[1:]
	cmd := swapScript(exe, fresh, args)
	if err := cmd.Start(); err != nil {
		_ = os.Remove(fresh)
		return false, fmt.Errorf("Tausch konnte nicht angestoßen werden: %v", err)
	}
	go func() { _ = cmd.Wait() }()
	out("Tausch angestoßen: der Worker ersetzt sich und startet neu")
	return true, nil
}

// selfUpdateDue sagt, ob die nächste Prüfung fällig ist.
func selfUpdateDue(last, now time.Time, every time.Duration) bool {
	if every <= 0 {
		return false
	}
	return now.Sub(last) >= every
}
