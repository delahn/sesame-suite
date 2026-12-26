package main

// Werkzeuge: erkennen, was auf diesem Rechner installiert ist, und das Fehlende
// auf Wunsch nachinstallieren. Der Chat-Agent auf dem Hub baut seine Auftraege aus
// diesen Angaben - ein geratener Pfad ist ein gescheiterter Auftrag.

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type ToolStatus struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Present     bool   `json:"present"`
	Path        string `json:"path,omitempty"`
	Source      string `json:"source,omitempty"` // festlegung | prozess | registry | pfad | suche
	Version     string `json:"version,omitempty"`
	Installable bool   `json:"installable"`
	Note        string `json:"note,omitempty"`
	Hint        string `json:"hint,omitempty"` // was fehlt und warum es zaehlt
}

// toolNames sind die Komponenten, die ein Rechner fuer Studio-Auftraege braucht.
var toolNames = []string{"python", "studio", "comfyui", "blender", "ffmpeg", "git"}

// ---------------------------------------------------------------- Katalog

// catalogTool ist die Beschreibung einer Komponente, wie der Hub sie fuehrt.
// Der Client baut seinen Scan daraus, damit "Software-Liste" im Dashboard
// wirklich bestimmt, was erkannt und installiert wird.
type catalogTool struct {
	Name        string          `json:"name"`
	Label       string          `json:"label"`
	Hint        string          `json:"hint,omitempty"`
	Installable bool            `json:"installable"`
	Marker      string          `json:"marker,omitempty"`
	Paths       []string        `json:"paths,omitempty"`
	Which       []string        `json:"which,omitempty"`
	Version     []string        `json:"version,omitempty"`
	DefaultPath string          `json:"default_path,omitempty"`
	Install     *catalogInstall `json:"install,omitempty"`
}

type catalogInstall struct {
	Kind         string          `json:"kind"`
	Repo         string          `json:"repo,omitempty"`
	URL          string          `json:"url,omitempty"`
	File         string          `json:"file,omitempty"`
	Resolve      *catalogResolve `json:"resolve,omitempty"` // aktuellen Stand ermitteln
	Methods      []catalogMethod `json:"methods,omitempty"` // Art "command": mehrere Installationswege
	Pip          []string        `json:"pip,omitempty"`
	Requirements string          `json:"requirements,omitempty"`
	Venv         bool            `json:"venv,omitempty"`
}

// fetchCatalog holt die Software-Liste vom Hub. Ohne Hub oder ohne Antwort
// bleibt es beim eingebauten Stand - ein Client soll auch allein starten.
func fetchCatalog(hub string) []catalogTool {
	hub = strings.TrimRight(strings.TrimSpace(hub), "/")
	if hub == "" {
		hub = strings.TrimRight(os.Getenv("SESAME_HUB"), "/")
	}
	if hub == "" {
		return nil
	}
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get(hub + "/tools")
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	var out struct {
		Tools []catalogTool `json:"tools"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil
	}
	return out.Tools
}

// expandStudio loest {studio} auf: der Ordnner, in dem tools/comfy.py liegt.
func expandStudio(p string) string {
	if !strings.Contains(p, "{studio}") {
		return p
	}
	root := "/opt/studio"
	for _, r := range studioRoots() {
		if fileExists(filepath.Join(r, "tools", "comfy.py")) {
			root = r
			break
		}
	}
	return strings.ReplaceAll(p, "{studio}", root)
}

// detectTool prueft Kandidatenpfade (mit * moeglich) und den PATH.
func detectTool(t catalogTool) (bool, string) {
	for _, cand := range t.Paths {
		cand = os.ExpandEnv(expandStudio(cand))
		matches, _ := filepath.Glob(cand)
		if len(matches) == 0 {
			continue
		}
		for _, m := range matches {
			if t.Marker != "" {
				// Pfad kann der Ordner selbst oder die Datei darin sein.
				if fileExists(filepath.Join(m, filepath.FromSlash(t.Marker))) {
					return true, m
				}
				if filepath.Base(m) == filepath.Base(t.Marker) {
					return true, filepath.Dir(m)
				}
				continue
			}
			return true, m
		}
	}
	for _, name := range t.Which {
		if p := which(name); p != "" {
			return true, p
		}
	}
	return false, ""
}

func scanFromCatalog(specs []catalogTool) []ToolStatus {
	out := []ToolStatus{}
	for _, t := range specs {
		// Fundort-Pipeline: Festlegung, Prozess, Registry, Pfad, Suche.
		f := findTool(t)
		st := ToolStatus{Name: t.Name, Label: t.Label, Present: f.Path != "", Path: f.Path, Source: f.Source,
			Installable: t.Installable, Hint: t.Hint}
		if st.Present && len(t.Version) > 0 {
			st.Version = firstLineOf(runOut(st.Path, t.Version...))
		}
		if t.Name == "comfyui" {
			// Dienst und Programmordner sind zwei Dinge; der Ordner steht am
			// zuverlaessigsten in der laufenden Kommandozeile (deckt die
			// Pipeline oben als "prozess" bereits ab). Hier bleibt die Frage,
			// ob der Dienst auch wirklich antwortet.
			if ver, err := comfyReachable(defaultComfyURL()); err == nil {
				st.Version = ver
				st.Present = true
				st.Note = "laeuft"
			} else if st.Present {
				st.Note = "installiert, Dienst nicht erreichbar"
			}
		}
		out = append(out, st)
	}
	return out
}

// hintFound sucht im gemerkten Zielordner (auch tiefer) nach dem Programm.
// Der eingebaute Lauf kennt keine Katalog-Eintraege — das Erkennungszeichen
// kommt deshalb aus den eingebauten Regeln.
func hintFound(name string) string {
	if p := hintFor(name); p != "" {
		return walkInDir(builtinSpec(name), p)
	}
	return ""
}

func scanTools() []ToolStatus {
	out := []ToolStatus{}

	// Python: am liebsten der Interpreter der Studio-Umgebung, sonst der Systempython.
	pyPath, pyVer := "", ""
	for _, root := range studioRoots() {
		for _, cand := range []string{
			filepath.Join(root, "venv", "Scripts", "python.exe"),
			filepath.Join(root, "venv", "bin", "python3"),
		} {
			if fileExists(cand) {
				pyPath = cand
				break
			}
		}
		if pyPath != "" {
			break
		}
	}
	if pyPath == "" {
		pyPath = which("python3")
		if pyPath == "" {
			pyPath = which("python")
		}
	}
	if pyPath != "" {
		pyVer = firstLineOf(runOut(pyPath, "--version"))
	}
	out = append(out, ToolStatus{Name: "python", Label: "Python", Present: pyPath != "", Path: pyPath,
		Version: pyVer, Installable: true,
		Hint: "Python 3.10+ wird fuer ComfyUI und die Studio-Skripte gebraucht."})

	// Studio: die Skripte selbst (comfy.py, blender.py, mocap.py).
	studioPath := ""
	for _, root := range studioRoots() {
		if fileExists(filepath.Join(root, "tools", "comfy.py")) {
			studioPath = root
			break
		}
	}
	out = append(out, ToolStatus{Name: "studio", Label: "Studio-Skripte (comfy.py)", Present: studioPath != "",
		Path: studioPath, Installable: false,
		Hint: "Die Skripte kommen aus dem Studio-Ordner; der Installer legt nur die Abhaengigkeiten an."})

	// ComfyUI: Programmordner und laufender Dienst sind zwei Dinge. Den Ordner
	// findet man am zuverlaessigsten dort, wo er gerade laeuft - eine
	// Installationsform (Portable, Easy-Install, git clone) sieht jedes Mal
	// anders aus.
	comfyDir := comfyDirFromProcess()
	if comfyDir == "" {
		for _, cand := range comfyCandidates() {
			if fileExists(filepath.Join(cand, "main.py")) {
				comfyDir = cand
				break
			}
		}
	}
	if comfyDir == "" {
		// Zielordner des Bedieners: dort gezielt suchen, auch in Unterordnern.
		comfyDir = hintFound("comfyui")
	}
	liveVer, _ := comfyReachable(defaultComfyURL())
	live := liveVer != ""
	note := ""
	switch {
	case comfyDir != "" && !live:
		note = "installiert, Dienst nicht erreichbar"
	case live && comfyDir == "":
		note = "Dienst laeuft, Programmordner nicht gefunden"
	case live:
		note = "laeuft"
	}
	out = append(out, ToolStatus{Name: "comfyui", Label: "ComfyUI", Present: comfyDir != "" || live,
		Path: comfyDir, Note: note, Version: liveVer, Installable: comfyDir == "",
		Hint: "ComfyUI rechnet die Bilder; ohne Dienst auf 127.0.0.1:8189 schlaegt jeder Bildauftrag fehl."})

	blenderPath := firstNonEmpty(which("blender"), blenderDir())
	if blenderPath == "" {
		blenderPath = hintFound("blender")
	}
	out = append(out, ToolStatus{Name: "blender", Label: "Blender", Present: blenderPath != "" || fileExists(`C:\Program Files\Blender Foundation`),
		Path: blenderPath, Installable: runtime.GOOS == "windows",
		Hint: "Nur fuer 3D-Auftraege (Szene bauen, GLB exportieren) noetig."})

	out = append(out, ToolStatus{Name: "ffmpeg", Label: "FFmpeg", Present: which("ffmpeg") != "",
		Path: which("ffmpeg"), Installable: true,
		Hint: "Nur fuer Video/Motion-Capture-Auftraege noetig."})

	out = append(out, ToolStatus{Name: "git", Label: "Git", Present: which("git") != "",
		Path: which("git"), Installable: true,
		Hint: "Wird gebraucht, um ComfyUI und Workflow-Beispiele zu holen."})

	return out
}

// comfyDirFromProcess liest den Programmordner aus der laufenden
// Kommandozeile (z. B. "python -s ComfyUI\main.py --port 8189"). Auf Windows
// ist das der einzige Weg, der auch Portable- und Easy-Install-Varianten trifft.
func comfyDirFromProcess() string {
	if runtime.GOOS != "windows" {
		// Auf Unix steht die Kommandozeile in /proc/<pid>/cmdline.
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return ""
		}
		for _, e := range entries {
			if _, err := strconv.Atoi(e.Name()); err != nil {
				continue
			}
			raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
			if err != nil {
				continue
			}
			if dir := comfyDirFromCmdline(strings.ReplaceAll(string(raw), "\x00", " ")); dir != "" {
				return dir
			}
		}
		return ""
	}
	out := runOut("powershell", "-NoProfile", "-Command",
		`Get-CimInstance Win32_Process | Where-Object { $_.CommandLine -like '*main.py*' } | ForEach-Object { $_.CommandLine }`)
	for _, line := range strings.Split(out, "\n") {
		if dir := comfyDirFromCmdline(line); dir != "" {
			return dir
		}
	}
	return ""
}

func comfyDirFromCmdline(line string) string {
	idx := strings.Index(line, "main.py")
	if idx < 0 {
		return ""
	}
	before := strings.Fields(strings.TrimSpace(line[:idx]))
	if len(before) == 0 {
		return ""
	}
	candidate := filepath.Dir(before[len(before)-1])
	if fileExists(filepath.Join(candidate, "main.py")) {
		return candidate
	}
	return ""
}

func comfyCandidates() []string {
	c := []string{
		`C:\ComfyUI`, `C:\AI\ComfyUI`,
		`C:\AI\ComfyUI-Easy\ComfyUI-Easy-Install\ComfyUI`,
		`F:\ComfyUI`,
	}
	if home, err := os.UserHomeDir(); err == nil {
		c = append(c, filepath.Join(home, "ComfyUI"))
	}
	for _, r := range studioRoots() {
		c = append(c, filepath.Join(r, "ComfyUI"), filepath.Join(filepath.Dir(r), "ComfyUI"))
	}
	return append(c, "/opt/ComfyUI")
}

func blenderDir() string {
	if runtime.GOOS == "windows" {
		matches, _ := filepath.Glob(`C:\Program Files\Blender Foundation\Blender*\blender.exe`)
		if len(matches) > 0 {
			return matches[len(matches)-1]
		}
	}
	return ""
}

// comfyLocalURLs sind die Adressen, unter denen eine lokale ComfyUI-Instanz
// laeuft. Beide werden geprueft: viele Installationen nutzen 8188.
var comfyLocalURLs = []string{"http://127.0.0.1:8189", "http://127.0.0.1:8188"}

// detectComfyURL findet die lokale ComfyUI-Instanz: Vorgabe aus COMFY_URL, sonst
// der konfigurierte Port und die ueblichen. Leer, wenn gerade keine laeuft.
func detectComfyURL() string {
	if v := strings.TrimSpace(os.Getenv("COMFY_URL")); v != "" {
		return v
	}
	list := []string{}
	if p := strings.TrimSpace(os.Getenv("SESAME_COMFY_PORT")); p != "" {
		// Wer den Port ausdrücklich setzt, meint ihn auch: dann zählt nur
		// diese Adresse. Sonst greift die Erkennung auf eine fremde Instanz
		// auf dem Standardport — und der Auftrag landet auf dem falschen Rechner.
		list = append(list, "http://127.0.0.1:"+p)
	} else {
		list = append(list, comfyLocalURLs...)
	}
	seen := map[string]bool{}
	for _, u := range list {
		if seen[u] {
			continue
		}
		seen[u] = true
		if _, err := comfyReachable(u); err == nil {
			return u
		}
	}
	return ""
}

// defaultComfyURL ist die Adresse fuer Werkzeuge und Rendern: was hier laeuft
// hat Vorrang vor der Konvention.
func defaultComfyURL() string {
	if u := detectComfyURL(); u != "" {
		return u
	}
	return comfyLocalURLs[0]
}

// isLoopbackURL sagt, ob eine Adresse auf den eigenen Rechner zeigt. Solche
// Angaben kommen aus Auftraegen anderer Rechner und muessen lokal aufgeloest
// werden, statt gegen deren 127.0.0.1 zu starrn.
func isLoopbackURL(u string) bool {
	h := strings.ToLower(u)
	return strings.Contains(h, "127.0.0.1") || strings.Contains(h, "localhost") ||
		strings.Contains(h, "[::1]") || strings.Contains(h, ":1]")
}

// ensureComfy stellt sicher, dass eine lokale ComfyUI erreichbar ist. Laeuft
// nichts, startet der Worker die gefundene Installation selbst und wartet, bis
// sie antwortet: ein Auftrag soll nicht scheitern, nur weil ein Programm zu ist.
func ensureComfy() (string, error) {
	if u := detectComfyURL(); u != "" {
		return u, nil
	}
	main := findComfyUI()
	if main == "" {
		return "", fmt.Errorf("ComfyUI nicht erreichbar und keine Installation gefunden")
	}

	port := strings.TrimSpace(os.Getenv("SESAME_COMFY_PORT"))
	if port == "" {
		port = "8189"
	}
	base := "http://127.0.0.1:" + port

	// Startbefehl nach Layout: Distro mit eingebettetem Python, sonst Checkout.
	root := filepath.Dir(filepath.Dir(main))
	python, args := "python", []string{main}
	if embed := filepath.Join(root, "python_embeded", "python.exe"); fileExists(embed) {
		python = embed
		args = []string{"-s", filepath.Join("ComfyUI", "main.py"), "--windows-standalone-build"}
	} else {
		root = filepath.Dir(main)
		if runtime.GOOS != "windows" {
			python = "python3"
		}
	}
	args = append(args, "--disable-auto-launch", "--listen", "127.0.0.1", "--port", port)

	// Ohne das Asset-System starten: es hält user/comfyui.db gesperrt, und läuft
	// schon eine Instanz (etwa die, die gerade nicht antwortet), stirbt die
	// zweite mit "Another ComfyUI is already using this database". Ältere
	// Fassungen kennen den Schalter nicht — dann ohne ihn noch einmal.
	for _, extra := range [][]string{{"--disable-assets"}, nil} {
		full := append(append([]string{}, args...), extra...)
		cmd := exec.Command(python, full...)
		cmd.Dir = root
		hideConsole(cmd)
		if err := cmd.Start(); err != nil {
			return "", fmt.Errorf("ComfyUI startet nicht: %w", err)
		}
		exited := make(chan struct{})
		go func() { _, _ = cmd.Process.Wait(); close(exited) }()

		started := time.Now()
		gestorben := false
		for time.Since(started) < 60*time.Second {
			if _, err := comfyReachable(base); err == nil {
				return base, nil
			}
			select {
			case <-exited:
				gestorben = true
			case <-time.After(700 * time.Millisecond):
			}
			if gestorben {
				break
			}
		}
		_ = cmd.Process.Kill()
		// Läuft die Instanz noch und antwortet nur nicht, hilft ein zweiter
		// Versuch ohne den Schalter nicht — dann ist der Fehler ein anderer.
		if !gestorben {
			return "", fmt.Errorf("ComfyUI läuft auf %s, antwortet aber nicht auf /system_stats", base)
		}
	}
	return "", fmt.Errorf("ComfyUI startet nicht (Prozess endet sofort); Log der Installation ansehen: %s", filepath.Join(root, "user", "comfyui.log"))
}

func comfyReachable(base string) (string, error) {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(strings.TrimRight(base, "/") + "/system_stats")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var j struct {
		System struct {
			Version string `json:"comfyui_version"`
		} `json:"system"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&j); err != nil {
		return "", err
	}
	return j.System.Version, nil
}

// ---------------------------------------------------------------- CLI

// toolsReport ist die Erkennung in Kurzform: Quelle und Liste. Dient der
// Kommandozeile und der Oberflaeche (/api/tools); der Hub wird genauso
// gewaehlt wie beim Melden (Argument, sonst SESAME_HUB).
func toolsReport(hub string) (string, []ToolStatus) {
	if specs := fetchCatalog(hub); len(specs) > 0 {
		return "hub", scanFromCatalog(specs)
	}
	return "eingebaut", scanTools()
}

func cmdTools(args []string) int {
	if len(args) > 0 && args[0] == "install" {
		return cmdToolsInstall(args[1:])
	}
	if len(args) > 0 && args[0] == "set" {
		return cmdToolsSet(args[1:])
	}
	if len(args) > 0 && args[0] == "hint" {
		return cmdToolsHint(args[1:])
	}
	fs := flag.NewFlagSet("tools", flag.ExitOnError)
	hub := fs.String("hub", "", "Hub-Adresse: Software-Liste von dort lesen")
	asText := fs.Bool("text", false, "Tabelle statt JSON")
	_ = fs.Parse(args)
	if len(fs.Args()) > 0 && fs.Args()[0] == "status" {
		*asText = true
	}

	// Die Liste kommt vom Hub, wenn er antwortet; sonst gilt der eingebaute
	// Stand. So laesst sie sich an einer Stelle pflegen, ohne dass ein Client
	// ohne Hub nichts mehr anzeigt.
	list := scanTools()
	source := "eingebaut"
	if specs := fetchCatalog(*hub); len(specs) > 0 {
		list, source = scanFromCatalog(specs), "hub"
	}

	if *asText {
		for _, t := range list {
			state := "fehlt"
			if t.Present {
				state = "da"
			}
			line := fmt.Sprintf("%-9s %-5s %s", t.Name, state, t.Path)
			if t.Version != "" {
				line += "  (" + t.Version + ")"
			}
			if t.Note != "" {
				line += "  - " + t.Note
			}
			fmt.Println(line)
		}
		return 0
	}
	out, _ := json.MarshalIndent(map[string]any{"ok": true, "source": source, "tools": list,
		"comfy_url": defaultComfyURL()}, "", "  ")
	fmt.Println(string(out))
	return 0
}

// cmdToolsSet legt den Fundort einer Komponente fest (oder auf) - die
// "Pfad festlegen"-Funktion aus der Oberflaeche, fuer die Kommandozeile.
func cmdToolsSet(args []string) int {
	fs := flag.NewFlagSet("tools set", flag.ExitOnError)
	name := fs.String("name", "", "Komponente aus der Software-Liste")
	path := fs.String("path", "", "Ordner, in dem das Programm liegt")
	clear := fs.Bool("clear", false, "Festlegung aufheben")
	_ = fs.Parse(args)
	if *name == "" || (!*clear && *path == "") {
		fmt.Fprintln(os.Stderr, "usage: sesame tools set --name <komponente> --path <ordner> | --clear")
		return 2
	}
	m := loadOverrides()
	if *clear {
		delete(m, *name)
	} else {
		p := filepath.Clean(os.ExpandEnv(strings.TrimSpace(*path)))
		if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
			fmt.Fprintf(os.Stderr, "Ordner nicht vorhanden: %s\n", p)
			return 1
		}
		m[*name] = p
	}
	if err := saveOverrides(m); err != nil {
		fmt.Fprintf(os.Stderr, "nicht speicherbar: %v\n", err)
		return 1
	}
	out, _ := json.MarshalIndent(map[string]any{"ok": true, "name": *name,
		"path": m[*name], "source": "festlegung"}, "", "  ")
	fmt.Println(string(out))
	return 0
}

// cmdToolsHint merkt sich den Zielordner als Suchwurzel fuer die Erkennung.
// Die Installation selbst landet weiterhin unter --path; der Hinweis sorgt
// dafuer, dass eine bestehende, tiefer liegende Installation gefunden wird.
func cmdToolsHint(args []string) int {
	fs := flag.NewFlagSet("tools hint", flag.ExitOnError)
	name := fs.String("name", "", "Komponente aus der Software-Liste")
	path := fs.String("path", "", "Ordner, in dem gesucht werden soll")
	clear := fs.Bool("clear", false, "Hinweis entfernen")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *name == "" {
		fmt.Fprintln(os.Stderr, "usage: sesame tools hint --name <komponente> --path <ordner> [--clear]")
		return 2
	}
	m := loadHints()
	if *clear {
		delete(m, *name)
	} else {
		p := strings.TrimSpace(*path)
		if p == "" {
			fmt.Fprintln(os.Stderr, "error: --path ist erforderlich (oder --clear)")
			return 2
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		m[*name] = p
	}
	if err := saveHints(m); err != nil {
		fmt.Fprintf(os.Stderr, "nicht speicherbar: %v\n", err)
		return 1
	}
	out, _ := json.MarshalIndent(map[string]any{"ok": true, "name": *name, "path": m[*name]}, "", "  ")
	fmt.Println(string(out))
	return 0
}

func cmdToolsInstall(args []string) int {
	fs := flag.NewFlagSet("tools install", flag.ExitOnError)
	name := fs.String("name", "", "Komponente aus der Software-Liste")
	hub := fs.String("hub", "", "Hub-Adresse: Software-Liste von dort lesen")
	path := fs.String("path", "", "Zielordner (leer = eigener Programmbereich dieses Rechners)")
	yes := fs.Bool("yes", false, "ohne Rueckfrage installieren")
	force := fs.Bool("force", false, "auch installieren, wenn schon vorhanden")
	torch := fs.String("torch", "cpu", "PyTorch-Variante: cpu oder cu121")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *name == "" {
		fmt.Fprintln(os.Stderr, "usage: sesame tools install --name <komponente> [--path <ordner>] [--yes] [--force] [--torch cpu|cu121]")
		return 2
	}
	// Ein Installer schreibt Hunderte Megabyte. Ohne ausdrueckliche Zustimmung
	// passiert nichts - die GUI fragt vorher, die Kommandozeile braucht --yes.
	if !*yes {
		fmt.Fprintf(os.Stderr, "Installation von %s nach %s. Wirklich? Dann mit --yes erneut aufrufen.\n", *name, *path)
		return 2
	}
	// Der Zielordner ist ab jetzt auch Suchwurzel — eine spaetere Erkennung
	// findet die Installation dort wieder, auch ohne erneute Angabe.
	if p := strings.TrimSpace(*path); p != "" {
		m := loadHints()
		if abs, err := filepath.Abs(p); err == nil {
			m[*name] = abs
		} else {
			m[*name] = p
		}
		if err := saveHints(m); err != nil {
			fmt.Fprintf(os.Stderr, "Hinweis nicht speicherbar: %v\n", err)
		}
	}
	// Zweitinstallations-Sperre: was gefunden wird, wird benutzt, nicht noch
	// einmal installiert (ComfyUI lag auf F:, es entstand eine zweite Kopie
	// auf C:). Die Auswahl ist IMMER an die Suche gebunden - auch ohne
	// Katalog, inklusive erweitertem Lauf in Unterordner. Hub-Aufloesung wie
	// ueberall: Flag, sonst aktiver Hub, sonst Umgebung.
	if !*force {
		if f := alreadyInstalled(*name, fetchCatalog(firstNonEmpty(*hub, activeHubURL()))); f.Path != "" {
			fmt.Fprintf(os.Stderr, "Abbruch: %s ist schon vorhanden unter %s (%s).\n"+
				"Den Fundort uebernehmen:\n  sesame tools set --name %s --path %s\n"+
				"Wirklich eine zweite Installation? Dann --force mitgeben.\n",
				*name, f.Path, f.Source, *name, f.Path)
			return 2
		}
	}
	if strings.TrimSpace(*path) == "" {
		*path = defaultInstallDir(*name)
	}
	if err := os.MkdirAll(*path, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "Zielordner nicht anlegbar: %v\n", err)
		return 1
	}
	// Erst im Katalog nachsehen (Hub), sonst die eingebauten Rezepte.
	var steps []installStep
	var err error
	specs := fetchCatalog(firstNonEmpty(*hub, activeHubURL()))
	if len(specs) > 0 {
		steps, err = catalogInstallSteps(specs, *name, *path, *torch)
	} else {
		steps, err = installSteps(*name, *path, *torch)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	for _, s := range steps {
		fmt.Println("» " + s.Title)
		if err := s.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "FEHLER bei %q: %v\n", s.Title, err)
			return 1
		}
	}
	// Paketmanager installieren, wo sie wollen: beim Weg "command" sagt der
	// Finder, wo es wirklich liegt (beim zip/git-pip ist der Zielordner das
	// Ergebnis).
	for i := range specs {
		if specs[i].Name == *name && specs[i].Install != nil && specs[i].Install.Kind == "command" {
			if f := findTool(specs[i]); f.Path != "" {
				fmt.Printf("fertig: %s liegt jetzt unter %s\n", *name, f.Path)
			} else {
				fmt.Printf("fertig: %s installiert, aber noch nicht gefunden — Ort mit 'sesame tools set --name %s --path ...' festlegen\n", *name, *name)
			}
			return 0
		}
	}
	fmt.Printf("fertig: %s liegt in %s\n", *name, *path)
	return 0
}

func installableNames() []string {
	return []string{"comfyui", "blender", "ffmpeg"}
}

// catalogInstallSteps baut die Schritte aus dem Rezept im Katalog. Damit kann
// das Dashboard eine Komponente hinzufuegen, ohne dass der Client neu gebaut
// werden muss.
func catalogInstallSteps(specs []catalogTool, name, dir, torch string) ([]installStep, error) {
	var spec *catalogTool
	for i := range specs {
		if specs[i].Name == name {
			spec = &specs[i]
			break
		}
	}
	if spec == nil {
		return nil, fmt.Errorf("unbekannte Komponente %q (nicht in der Software-Liste)", name)
	}
	if spec.Install == nil || spec.Install.Kind == "none" {
		return nil, fmt.Errorf("%s ist laut Software-Liste nicht installierbar", name)
	}
	py := which("python3")
	if py == "" {
		py = which("python")
	}
	switch spec.Install.Kind {
	case "command":
		// Verschiedene Installationswege, in Reihenfolge. Git etwa laesst
		// sich wie auf git-scm.com/install/windows dokumentiert ueber winget
		// (PowerShell) oder Chocolatey setzen - der Client nimmt den ersten
		// Weg, dessen Werkzeug da ist, und faellt sonst weiter.
		var missing []string
		for _, m := range spec.Install.Methods {
			if m.Command == "" {
				continue
			}
			if m.Binary != "" && which(m.Binary) == "" {
				missing = append(missing, m.Name+" ("+m.Binary+" fehlt)")
				continue
			}
			method := m
			return []installStep{{"installieren (" + method.Name + ")", func() error {
				switch method.Shell {
				case "powershell":
					return runStream("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", method.Command)
				case "cmd":
					return runStream("cmd", "/c", method.Command)
				case "sh":
					return runStream("sh", "-c", method.Command)
				default:
					if runtime.GOOS == "windows" {
						return runStream("cmd", "/c", method.Command)
					}
					return runStream("sh", "-c", method.Command)
				}
			}}}, nil
		}
		return nil, fmt.Errorf("keine der Installationsarten passt: %s", strings.Join(missing, ", "))
	case "git-pip":
		venvPy := filepath.Join(dir, ".venv", "Scripts", "python.exe")
		if runtime.GOOS != "windows" {
			venvPy = filepath.Join(dir, ".venv", "bin", "python3")
		}
		steps := []installStep{
			{"holen (git clone)", func() error {
				if fileExists(filepath.Join(dir, "main.py")) {
					fmt.Println("  schon vorhanden, uebersprungen")
					return nil
				}
				if err := runStream("git", "clone", "--depth", "1", spec.Install.Repo, dir); err != nil {
					return err
				}
				return nil
			}},
		}
		if spec.Install.Venv {
			steps = append(steps, installStep{"Python-Umgebung anlegen", func() error {
				if py == "" {
					return fmt.Errorf("python fehlt")
				}
				if fileExists(venvPy) {
					return nil
				}
				return runStream(py, "-m", "venv", filepath.Join(dir, ".venv"))
			}})
		}
		if len(spec.Install.Pip) > 0 {
			steps = append(steps, installStep{"Pakete installieren", func() error {
				args := []string{"-m", "pip", "install"}
				args = append(args, spec.Install.Pip...)
				if torch != "" && torch != "cpu" {
					args = append(args, "--index-url", "https://download.pytorch.org/whl/"+torch)
				}
				return runStream(venvPy, args...)
			}})
		}
		if spec.Install.Requirements != "" {
			steps = append(steps, installStep{"Abhaengigkeiten installieren", func() error {
				return runStream(venvPy, "-m", "pip", "install", "-r", filepath.Join(dir, spec.Install.Requirements))
			}})
		}
		return steps, nil
	case "zip":
		// Aktuellen Stand ermitteln, falls das Rezept "resolve" traegt;
		// die feste Adresse bleibt Notnagel (der Hinweis landet im Titel).
		url, file, note := resolveInstallURL(*spec.Install)
		title := "herunterladen (" + url + ")"
		if note != "" {
			title += " — " + note
		}
		return []installStep{
			{title, func() error { return downloadTo(url, file, dir) }},
			{"entpacken", func() error { return extractArchive(file, dir) }},
		}, nil
	}
	return nil, fmt.Errorf("%s: unbekannte Art %q", name, spec.Install.Kind)
}

type installStep struct {
	Title string
	Run   func() error
}

// installSteps beschreibt je Komponente, was passiert. Die Schritte laufen
// nacheinander, jeder bricht die Installation beim ersten Fehler ab.
func installSteps(name, dir, torch string) ([]installStep, error) {
	py := which("python3")
	if py == "" {
		py = which("python")
	}
	if py == "" {
		for _, root := range studioRoots() {
			if p := filepath.Join(root, "venv", "Scripts", "python.exe"); fileExists(p) {
				py = p
			}
		}
	}
	switch name {
	case "comfyui":
		if py == "" {
			return nil, fmt.Errorf("python fehlt - erst Python installieren")
		}
		venvPy := filepath.Join(dir, ".venv", "Scripts", "python.exe")
		if runtime.GOOS != "windows" {
			venvPy = filepath.Join(dir, ".venv", "bin", "python3")
		}
		return []installStep{
			{"ComfyUI holen (git clone)", func() error {
				if fileExists(filepath.Join(dir, "main.py")) {
					fmt.Println("  schon vorhanden, uebersprungen")
					return nil
				}
				return runStream("git", "clone", "--depth", "1", "https://github.com/comfyanonymous/ComfyUI", dir)
			}},
			{"Python-Umgebung anlegen", func() error {
				if fileExists(venvPy) {
					return nil
				}
				return runStream(py, "-m", "venv", filepath.Join(dir, ".venv"))
			}},
			{"pip aktualisieren", func() error {
				return runStream(venvPy, "-m", "pip", "install", "--upgrade", "pip")
			}},
			{"PyTorch installieren (" + torch + ")", func() error {
				args := []string{"-m", "pip", "install", "torch", "torchvision", "torchaudio"}
				if torch != "cpu" {
					args = append(args, "--index-url", "https://download.pytorch.org/whl/"+torch)
				}
				return runStream(venvPy, args...)
			}},
			{"Abhaengigkeiten installieren", func() error {
				return runStream(venvPy, "-m", "pip", "install", "-r", filepath.Join(dir, "requirements.txt"))
			}},
		}, nil
	case "blender":
		url, file := blenderDownload()
		return []installStep{
			{"Blender herunterladen (" + url + ")", func() error { return downloadTo(url, file, dir) }},
			{"entpacken", func() error { return extractArchive(file, dir) }},
		}, nil
	case "ffmpeg":
		url, file := ffmpegDownload()
		return []installStep{
			{"FFmpeg herunterladen (" + url + ")", func() error { return downloadTo(url, file, dir) }},
			{"entpacken", func() error { return extractArchive(file, dir) }},
		}, nil
	}
	return nil, fmt.Errorf("unbekannte Komponente %q (moeglich: %s)", name, strings.Join(installableNames(), ", "))
}

func blenderDownload() (string, string) {
	if runtime.GOOS == "windows" {
		f := "blender-4.2.3-windows-x64.zip"
		return "https://download.blender.org/release/Blender4.2/" + f, f
	}
	f := "blender-4.2.3-linux-x64.tar.xz"
	return "https://download.blender.org/release/Blender4.2/" + f, f
}

func ffmpegDownload() (string, string) {
	if runtime.GOOS == "windows" {
		return "https://www.gyan.dev/ffmpeg/builds/ffmpeg-release-essentials.zip", "ffmpeg-release-essentials.zip"
	}
	if runtime.GOOS == "darwin" {
		return "https://evermeet.cx/ffmpeg/getrelease/zip", "ffmpeg.zip"
	}
	return "https://johnvansickle.com/ffmpeg/releases/ffmpeg-release-amd64-static.tar.xz", "ffmpeg-release-amd64-static.tar.xz"
}

// runStream fuehrt ein Kommando aus und gibt jede Zeile sofort aus: die GUI
// zeigt sie im Protokoll, solange die Installation laeuft.
func runStream(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		fmt.Println("  " + sc.Text())
	}
	return cmd.Wait()
}

func runOut(name string, args ...string) string {
	out, _ := exec.Command(name, args...).CombinedOutput()
	return string(out)
}

func downloadTo(url, file, dir string) error {
	dst := filepath.Join(dir, file)
	if fileExists(dst) {
		fmt.Println("  schon vorhanden, uebersprungen")
		return nil
	}
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	total := resp.ContentLength
	buf := make([]byte, 256*1024)
	var done int64
	last := time.Now()
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				return werr
			}
			done += int64(n)
			if time.Since(last) > 2*time.Second {
				pct := ""
				if total > 0 {
					pct = fmt.Sprintf(" (%.0f%%)", 100*float64(done)/float64(total))
				}
				fmt.Printf("  %.1f MB%s\n", float64(done)/1024/1024, pct)
				last = time.Now()
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func extractArchive(file, dir string) error {
	switch {
	case strings.HasSuffix(file, ".zip"):
		zr, err := zip.OpenReader(filepath.Join(dir, file))
		if err != nil {
			return err
		}
		defer zr.Close()
		for _, f := range zr.File {
			target := filepath.Join(dir, f.Name)
			if !strings.HasPrefix(target, filepath.Clean(dir)+string(os.PathSeparator)) {
				return fmt.Errorf("unsicherer Pfad im Archiv: %s", f.Name)
			}
			if f.FileInfo().IsDir() {
				if err := os.MkdirAll(target, 0o755); err != nil {
					return err
				}
				continue
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			rc, err := f.Open()
			if err != nil {
				return err
			}
			out, err := os.Create(target)
			if err != nil {
				rc.Close()
				return err
			}
			_, err = io.Copy(out, rc)
			out.Close()
			rc.Close()
			if err != nil {
				return err
			}
		}
		return nil
	case strings.HasSuffix(file, ".tar.xz"):
		// tar.xz braucht einen externen Entpacker; auf Windows ist das nicht
		// vorhanden, dort laden wir ohnehin zip.
		return runStream("tar", "-xf", filepath.Join(dir, file), "-C", dir)
	case strings.HasSuffix(file, ".tar.gz"), strings.HasSuffix(file, ".tgz"):
		f, err := os.Open(filepath.Join(dir, file))
		if err != nil {
			return err
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			target := filepath.Join(dir, h.Name)
			if !strings.HasPrefix(target, filepath.Clean(dir)+string(os.PathSeparator)) {
				return fmt.Errorf("unsicherer Pfad im Archiv: %s", h.Name)
			}
			if h.FileInfo().IsDir() {
				os.MkdirAll(target, 0o755)
				continue
			}
			os.MkdirAll(filepath.Dir(target), 0o755)
			out, err := os.Create(target)
			if err != nil {
				return err
			}
			_, err = io.Copy(out, tr)
			out.Close()
			if err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("unbekanntes Archivformat: %s", file)
}

// ---------------------------------------------------------------- kleine Helfer

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func portOpen(host string, port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), 1500*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
