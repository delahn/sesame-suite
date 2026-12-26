package main

// Selfupdate: der Client erneuert sich selbst - so wie der Nutzer es beschrieb:
// eigenen Ort herausfinden, neue Version holen, gegenpruefen, drueberbuegeln,
// Dienst neu starten.
//
//	sesame update            zeigt alt -> neu
//	sesame update --yes      macht es
//	sesame update --from URL nimmt genau diese Datei (Not- und Testweg)
//
// Der eigene Ort ist os.Executable - kein Suchen noetig, die Datei kennt sich.
// Die neueste Version kommt bevorzugt ueber den Hub (GET /client-update), sonst
// direkt aus den GitHub-Releases. Geprueft wird die neue Datei, indem man sie
// nach ihrer Version fragt, BEVOR sie druebergebuegelt wird. Wie dieser
// Rechner seinen Dienst neu startet, steht in SEINER Datei update.json
// (Aufgabe oder Befehl) - das Rezept bleibt global, die Startart bleibt lokal.

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// updateInfo sagt, was gerade neueste ist, und wo die Pakete liegen.
type updateInfo struct {
	Latest string            `json:"latest"`
	Assets map[string]string `json:"assets"` // "windows-amd64" -> Downloadadresse
	Source string            `json:"source,omitempty"`
	// Desktop-Paket (eigene Fassung, eigene Datei) - optional.
	Desktop    string            `json:"desktop,omitempty"`
	DesktopURL string            `json:"desktop_url,omitempty"`
	DesktopSHA string            `json:"desktop_sha256,omitempty"`
	AssetsSHA  map[string]string `json:"assets_sha256,omitempty"`
}

// selfPath ist der Ort dieser laufenden Datei (aufgeloeste Symlinks).
func selfPath() string {
	p, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return p
}

// assetKey ist der Paketschluessel dieser Plattform, z. B. "windows-amd64".
func assetKey() string { return runtime.GOOS + "-" + runtime.GOARCH }

// updateConfigPath ist die lokale Datei mit der Startart dieses Rechners.
func updateConfigPath() string {
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		return "sesame-update.json"
	}
	return filepath.Join(cfgDir, "sesame", "update.json")
}

// restartSpec beschreibt, wie dieser Rechner seinen Dienst neu startet:
// kind "task" (Windows-Aufgabe, Name), "command" (eigener Befehl) oder nichts.
type restartSpec struct {
	Kind    string `json:"kind"`
	Name    string `json:"name,omitempty"`
	Command string `json:"command,omitempty"`
}

func readRestartSpec(path string) restartSpec {
	b, err := os.ReadFile(path)
	if err != nil {
		return restartSpec{}
	}
	var cfg struct {
		Restart restartSpec `json:"restart"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return restartSpec{}
	}
	return cfg.Restart
}

// fetchUpdateInfo holt die neueste Client-Version: erst den Hub fragen, sonst
// direkt die GitHub-Releases lesen.
func fetchUpdateInfo(hub string) (updateInfo, error) {
	// Kennt der Rechner einen Hub, ist ER die Quelle. GitHub ist bei einem
	// privaten Projekt unsichtbar (404) und darf nicht als Ausweg dienen —
	// sonst laeuft eine Aktualisierung ins Leere, obwohl der Hub liefert.
	if hub != "" {
		var info updateInfo
		code, err := hubRequest(hub, http.MethodGet, "/client-update", nil, &info)
		if err != nil {
			return updateInfo{}, fmt.Errorf("Hub %s nicht erreichbar: %v", hub, err)
		}
		if code != http.StatusOK {
			return updateInfo{}, fmt.Errorf("Hub %s antwortete %d auf /client-update", hub, code)
		}
		if info.Latest == "" || len(info.Assets) == 0 {
			return updateInfo{}, fmt.Errorf("Hub %s nennt keine Fassung — liegt dort ein Paket unter client/?", hub)
		}
		info.Source = firstNonEmpty(info.Source, "hub")
		return info, nil
	}
	return latestFromGitHub()
}

// latestFromGitHub liest die Releases des Projekts und nimmt das neueste
// sesame-vX.Y.Z (hub-vX.Y.Z ist der Hub und fuehrt hier in die Irre).
func latestFromGitHub() (updateInfo, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get("https://api.github.com/repos/" + clientReleaseRepo + "/releases?per_page=20")
	if err != nil {
		return updateInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return updateInfo{}, fmt.Errorf("GitHub antwortete %d", resp.StatusCode)
	}
	var raw []struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return updateInfo{}, err
	}
	info, err := parseClientReleases(raw)
	if err != nil {
		return updateInfo{}, err
	}
	info.Source = "github"
	return info, nil
}

// clientReleaseRepo ist das Projekt mit den Releases beider Komponenten.
const clientReleaseRepo = "delahn/sesame-suite"

// parseClientReleases waehlt aus der Release-Liste das neueste sesame-v* und
// ordnet die Pakete nach Plattform. Getrennt, damit es der Test fassen kann.
func parseClientReleases(raw []struct {
	TagName    string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Assets     []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}) (updateInfo, error) {
	for _, rel := range raw { // GitHub liefert neueste zuerst
		if rel.Draft || rel.Prerelease || !strings.HasPrefix(rel.TagName, "sesame-v") {
			continue
		}
		info := updateInfo{
			Latest: strings.TrimPrefix(rel.TagName, "sesame-v"),
			Assets: map[string]string{},
		}
		for _, a := range rel.Assets {
			if key, ok := assetKeyOf(a.Name); ok {
				info.Assets[key] = a.URL
			}
		}
		if len(info.Assets) == 0 {
			return updateInfo{}, fmt.Errorf("Release %s traegt keine Plattform-Pakete", rel.TagName)
		}
		return info, nil
	}
	return updateInfo{}, fmt.Errorf("kein sesame-Release auf GitHub")
}

// assetKeyOf liest "sesame-windows-amd64.exe" -> "windows-amd64". Die
// Beinamen (sesame, sesame.exe) zaehlen nicht - sie sind Kopien.
func assetKeyOf(name string) (string, bool) {
	n := strings.TrimSuffix(strings.TrimPrefix(name, "sesame-"), ".exe")
	if n == name || n == "" { // kein "sesame-" Praefix
		return "", false
	}
	parts := strings.Split(n, "-")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	return parts[0] + "-" + parts[1], true
}

// doUpdate fuehrt die Kette aus: holen, pruefen, drueberbuegeln, neustarten.
// Rueckgabe ist die Meldung fuer den Bildschirm; err nur bei echtem Versagen.
func doUpdate(fromURL, hub string, out func(string)) error {
	exe := selfPath()
	if exe == "" {
		return fmt.Errorf("eigener Ort unbekannt")
	}
	// Rest eines frueheren Laufs wegraeumen (kann gesperrt sein - egal).
	_ = os.Remove(exe + ".old")

	url := fromURL
	expected := ""
	wantSum := ""
	source := "--from"
	if url == "" {
		info, err := fetchUpdateInfo(hub)
		if err != nil {
			return fmt.Errorf("neueste Version nicht ermittelbar: %v", err)
		}
		url = info.Assets[assetKey()]
		expected = info.Latest
		source = info.Source
		if sum, ok := info.AssetsSHA[assetKey()]; ok {
			wantSum = sum
		}
		if url == "" {
			return fmt.Errorf("kein Paket fuer %s in %s", assetKey(), info.Latest)
		}
		if !naturalLess(strings.TrimPrefix(version, "v"), strings.TrimPrefix(expected, "v")) {
			out(fmt.Sprintf("bereits aktuell: %s (Quelle %s)", version, source))
			return nil
		}
	}
	out(fmt.Sprintf("hole neue Version%s: %s", map[bool]string{true: " " + expected, false: ""}[expected != ""], url))

	// 1) neben sich ablegen (auf Windows muss die Datei auf .exe enden,
	//    sonst laeuft die Gegenpruefung nicht)
	dst := exe + ".new"
	if runtime.GOOS == "windows" {
		dst = exe + ".new.exe"
	}
	_ = os.Remove(dst)
	if err := downloadTo(url, filepath.Base(dst), filepath.Dir(dst)); err != nil {
		return fmt.Errorf("Download fehlgeschlagen: %v", err)
	}
	// 1b) Prüfsumme: eine halb geladene Datei ist keine gültige Fassung.
	if err := checkDigest(dst, wantSum); err != nil {
		_ = os.Remove(dst)
		return err
	}
	// 2) gegenpruefen: die neue Datei muss ihre Version koennen
	if runtime.GOOS != "windows" {
		_ = os.Chmod(dst, 0o755)
	}
	check := exec.Command(dst, "version")
	checkOut, err := check.CombinedOutput()
	if err != nil || !strings.Contains(string(checkOut), "sesame") {
		_ = os.Remove(dst)
		return fmt.Errorf("die neue Datei antwortet nicht richtig - nicht getauscht (%v, %s)", err, strings.TrimSpace(string(checkOut)))
	}
	out("geprueft: " + strings.TrimSpace(string(checkOut)))

	// 3) drueberbuegeln: die laufende Datei darf umbenannt werden (Windows
	//    erlaubt das auch bei laufendem Programm), die neue rueckt nach.
	if err := os.Rename(exe, exe+".old"); err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("die alte Datei weicht nicht: %v", err)
	}
	if err := os.Rename(dst, exe); err != nil {
		// zuruecknehmen, damit nichts halb ist
		_ = os.Rename(exe+".old", exe)
		return fmt.Errorf("die neue Datei rutscht nicht ein: %v", err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(exe, 0o755)
	}
	out("druebergebuegelt: " + exe)

	// 4) Dienst so neu starten, wie ESSE Rechner gelernt hat (lokal!).
	spec := readRestartSpec(updateConfigPath())
	switch spec.Kind {
	case "task":
		out("starte Aufgabe " + spec.Name + " neu")
		startDetached(fmt.Sprintf("Start-Sleep 2; schtasks /end /tn '%s'; Start-Sleep 1; schtasks /run /tn '%s'", spec.Name, spec.Name), true)
	case "command":
		out("starte den Dienst neu")
		startDetached(spec.Command, false)
	default:
		out("fertig. Startart nicht hinterlegt (" + updateConfigPath() + ") - bitte die App/den Dienst einmal neu starten.")
	}
	_ = os.Remove(exe + ".old") // klappt selten (noch in Benutzung) - naechster Lauf raeumt auf
	return nil
}

// startDetached loest einen Neustart aus, ohne dass ihn der eigene Abgang
// mitreisst: PowerShell-Aufgabe (task) oder eigener Befehl, immer abgekoppelt.
func startDetached(script string, isPowerShell bool) {
	var cmd *exec.Cmd
	if isPowerShell {
		cmd = exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", script)
	} else if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", "start", "/b", "", script)
	} else {
		cmd = exec.Command("sh", "-c", script+" &")
	}
	_ = cmd.Start()
	go func() { _ = cmd.Wait() }() // Zombie vermeiden
}

func cmdUpdate(args []string) int {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	yes := fs.Bool("yes", false, "wirklich tauschen")
	from := fs.String("from", "", "genau diese Datei nehmen (Not- und Testweg)")
	hubFlag := fs.String("hub", "", "Hub-Adresse fuer die Versionsfrage")
	asJSON := fs.Bool("json", false, "maschinenlesbar")
	desktop := fs.String("desktop", "", "zusaetzlich die Desktop-EXE an diesem Pfad aktualisieren")
	restartArgs := fs.String("restart-args", "", "Argumente, mit denen der Desktop nach dem Tausch neu startet (sonst ohne)")
	_ = fs.Parse(args)

	lines := []string{}
	say := func(s string) {
		lines = append(lines, s)
		if !*asJSON {
			fmt.Println("» " + s)
		}
	}
	if !*yes {
		// nur zeigen, was waere
		info, err := fetchUpdateInfo(firstNonEmpty(*hubFlag, activeHubURL()))
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 2
		}
		if *asJSON {
			b, _ := json.Marshal(map[string]any{"ok": true, "version": version,
				"latest": info.Latest, "source": info.Source, "url": info.Assets[assetKey()]})
			fmt.Println(string(b))
			return 0
		}
		fmt.Printf("dieser Client: %s\nneueste Version: %s (Quelle %s)\n", version, info.Latest, info.Source)
		if !naturalLess(strings.TrimPrefix(version, "v"), strings.TrimPrefix(info.Latest, "v")) {
			fmt.Println("bereits aktuell.")
			return 0
		}
		fmt.Println("Update vorhanden. Wirklich? Dann mit --yes erneut aufrufen.")
		return 0
	}
	if err := doUpdate(*from, firstNonEmpty(*hubFlag, activeHubURL()), say); err != nil {
		fmt.Fprintln(os.Stderr, "FEHLER:", err)
		return 1
	}
	// Der Desktop ist eine eigene Datei - der Kern tauscht ihn mit, damit ein
	// Auftrag beides erledigt. Scheitert er, bleibt der neue Kern trotzdem.
	desktopErr := ""
	if strings.TrimSpace(*desktop) != "" {
		if err := updateDesktop(firstNonEmpty(*hubFlag, activeHubURL()), *desktop, *restartArgs, say); err != nil {
			desktopErr = err.Error()
			say("Desktop NICHT aktualisiert: " + err.Error())
		}
	}
	if *asJSON {
		out := map[string]any{"ok": true, "log": lines}
		if desktopErr != "" {
			out["desktop_error"] = desktopErr
		}
		b, _ := json.Marshal(out)
		fmt.Println(string(b))
	}
	if desktopErr != "" {
		return 1
	}
	return 0
}
