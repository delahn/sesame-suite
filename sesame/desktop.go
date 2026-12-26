package main

// Desktop-Aktualisierung. Der Desktop ist eine eigene EXE, die den Kern
// einbettet; sie liegt auf dem Rechner des Bedieners, nicht im Hub. Damit der
// Hub sie ansprechen kann, meldet der Desktop beim Start seinen eigenen Pfad
// an den Kern (--desktop). Der Kern legt ihn in den Heartbeat und kann die
// Datei auf Anweisung ersetzen.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

var (
	// desktopPath ist der Ort der Desktop-EXE, wie ihn der Desktop meldet.
	desktopPath string
	// desktopVersion ist die Fassung, die der Desktop von sich kennt.
	desktopVersion string
)

// desktopAssetKey ist der Paketschluessel des Desktop-Pakets im Hub.
func desktopAssetKey() string { return "desktop-" + runtime.GOOS + "-" + runtime.GOARCH }

// desktopSwap: die laufende EXE laesst sich unter Windows umbenennen, die neue
// rueckt nach. Weil der Kern ein Kind des Desktops ist, darf er sich nicht
// selbst im Weg stehen - deshalb erledigt ein abgekoppelter PowerShell-Lauf
// den Tausch eine Sekunde spaeter und startet den Desktop neu.
func desktopSwapCmd(exe, fresh, restartArgs string) *exec.Cmd {
	// Der Start nach dem Tausch nimmt die Argumente mit, mit denen die App
	// vorher lief — sonst startet sie blank (ohne --silent o. Ä.).
	start := fmt.Sprintf("Start-Process -FilePath '%s'", exe)
	if strings.TrimSpace(restartArgs) != "" {
		start = fmt.Sprintf("Start-Process -FilePath '%s' -ArgumentList '%s'",
			exe, strings.ReplaceAll(restartArgs, "'", "''"))
	}
	// Nach dem Warten die ALTEN Instanzen beenden: Windows laesst das Umbenennen
	// einer laufenden EXE zu, aber zwei Instanzen streiten um Port und Token —
	// die neue kommt dann nicht durch. Mit beendet werden die Kindprozesse aus
	// demselben Kern-Ordner (ui, work, idle-watch).
	kill := fmt.Sprintf(
		"Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath -eq '%s' -or "+
			"($_.CommandLine -like '*%s*' -and $_.Name -like 'sesame*') } | "+
			"ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }; ",
		exe, strings.ReplaceAll(filepath.Dir(exe), "'", "''"))
	script := fmt.Sprintf(
		"Start-Sleep -Milliseconds 1500; %s"+
			"Start-Sleep -Milliseconds 900; "+
			"Unblock-File -LiteralPath '%s' -ErrorAction SilentlyContinue; "+
			"Move-Item -LiteralPath '%s' -Destination '%s.old' -Force -ErrorAction SilentlyContinue; "+
			"Move-Item -LiteralPath '%s' -Destination '%s' -Force; "+
			"$c = Get-ChildItem Cert:\\CurrentUser\\My -CodeSigningCert -ErrorAction SilentlyContinue | "+
			"Where-Object { $_.Subject -like '*sesame*' } | Select-Object -First 1; "+
			"if ($c) { Set-AuthenticodeSignature -FilePath '%s' -Certificate $c | Out-Null }; %s",
		kill, fresh, exe, exe, fresh, exe, exe, start)
	return exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", script)
}

// updateDesktop holt das Desktop-Paket und legt es bereit. Getauscht wird erst
// nach dem Ende dieses Prozesses - sonst zieht der Tausch dem Kern den Boden
// unter den Fuessen weg.
func updateDesktop(hub, exe, restartArgs string, out func(string)) error {
	if runtime.GOOS != "windows" {
		return fmt.Errorf("den Desktop gibt es nur unter Windows")
	}
	exe = strings.TrimSpace(exe)
	if exe == "" {
		return fmt.Errorf("kein Desktop-Pfad bekannt (der Desktop muss seinen Pfad melden)")
	}
	if fi, err := os.Stat(exe); err != nil || fi.IsDir() {
		return fmt.Errorf("Desktop-Datei nicht gefunden: %s", exe)
	}
	info, err := fetchUpdateInfo(hub)
	if err != nil {
		return fmt.Errorf("Desktop-Paket nicht ermittelbar: %v", err)
	}
	url := info.DesktopURL
	if url == "" {
		return fmt.Errorf("der Hub bietet kein Desktop-Paket an")
	}
	if info.Desktop != "" && !naturalLess(strings.TrimPrefix(desktopVersion, "v"), strings.TrimPrefix(info.Desktop, "v")) {
		out("Desktop bereits aktuell: " + desktopVersion)
		return nil
	}

	fresh := exe + ".new.exe"
	_ = os.Remove(fresh)
	out("hole Desktop " + info.Desktop + ": " + url)
	if err := downloadTo(url, filepath.Base(fresh), filepath.Dir(fresh)); err != nil {
		return fmt.Errorf("Download fehlgeschlagen: %v", err)
	}
	fi, err := os.Stat(fresh)
	if err != nil || fi.Size() < 1<<20 {
		_ = os.Remove(fresh)
		return fmt.Errorf("die geladene Datei ist zu klein - nicht getauscht")
	}
	// Prüfsumme zuerst: eine halb geladene Datei besteht Größe und PE-Kopf und
	// scheitert erst beim Start ("Diese App kann auf dem PC nicht ausgeführt werden").
	if err := checkDigest(fresh, info.DesktopSHA); err != nil {
		_ = os.Remove(fresh)
		return err
	}
	if err := checkExeFit(fresh); err != nil {
		_ = os.Remove(fresh)
		return err
	}
	out(fmt.Sprintf("geprueft: %d Bytes, gueltige EXE", fi.Size()))

	cmd := desktopSwapCmd(exe, fresh, restartArgs)
	if err := cmd.Start(); err != nil {
		_ = os.Remove(fresh)
		return fmt.Errorf("Tausch konnte nicht angestossen werden: %v", err)
	}
	go func() { _ = cmd.Wait() }()
	out("Tausch angestossen: der Desktop wird in einer Sekunde ersetzt und neu gestartet")
	return nil
}

// readHead liest die ersten n Bytes als Text (fuer die EXE-Pruefung "MZ").
func readHead(path string, n int) string {
	b := make([]byte, n)
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	read, _ := f.Read(b)
	return string(b[:read])
}

// reportDesktop haengt den Desktop an die Faehigkeiten, damit der Hub weiss,
// wo er ihn findet und wie alt er ist.
func reportDesktop(tools map[string]string) {
	if strings.TrimSpace(desktopPath) == "" {
		return
	}
	tools["sesame-desktop"] = desktopPath
}

// desktopWait ist die Zeit, die ein frisch gestarteter Desktop braucht, bevor
// der Kern seine Meldung schickt - nur fuer Anzeigen wie "zuletzt gesehen".
const desktopWait = 2 * time.Second
