package main

// Fundorte: wo ein Programm wirklich liegt, sagt am besten das Geraet selbst.
// Die Quellen dienen der Reihe nach: die Festlegung des Bedieners
// (tool-paths.json), laufende Prozesse, die Registry, dann PATH und
// Katalog-Kandidaten und zuletzt eine begrenzte Suche auf den Platten.
// Das Ergebnis geht mit dem Herzschlag an den Hub - vorbestimmte Pfade aus
// der Software-Liste sind bewusst keine Installationsvorgabe mehr: sie haben
// zweite Installationen neben der echten erzeugt (ComfyUI auf F:).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// activeHub ist die Hub-Adresse des laufenden Herzschlags. Erkennung und
// Melden muessen dieselbe Quelle nutzen, sonst kennt der Hub Fundorte, die
// die Erkennung nicht sieht (oder umgekehrt).
var activeHub atomic.Value // string

func activeHubURL() string {
	if v, ok := activeHub.Load().(string); ok {
		return v
	}
	return ""
}

// toolFound ist ein erkannter Fundort mit seiner Herkunft.
type toolFound struct {
	Path   string `json:"path"`
	Source string `json:"source"` // festlegung | prozess | registry | pfad | suche
}

// overridesPath ist die Datei der handlichen Festlegungen, pro Geraet.
func overridesPath() string {
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		base = "."
	}
	return filepath.Join(base, "sesame", "tool-paths.json")
}

// hintsPath ist die Datei der Suchhinweise: Ordner, die der Bediener als
// Zielordner angegeben hat. Sie sind keine Festlegung (dort wird installiert),
// sondern eine Suchwurzel — die echte Installation darf tiefer liegen.
func hintsPath() string {
	return filepath.Join(filepath.Dir(overridesPath()), "tool-hints.json")
}

func loadHints() map[string]string {
	b, err := os.ReadFile(hintsPath())
	if err != nil {
		return map[string]string{}
	}
	m := map[string]string{}
	if json.Unmarshal(b, &m) != nil {
		return map[string]string{}
	}
	return m
}

func saveHints(m map[string]string) error {
	p := hintsPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o644)
}

// hintFor liefert den Suchhinweis einer Komponente.
func hintFor(name string) string {
	return strings.TrimSpace(loadHints()[name])
}

// walkInDir sucht das Erkennungszeichen innerhalb eines Ordners. Genau dafuer
// ist der Zielordner da: bei ComfyUI-Easy-Install liegt der Programmordner
// mehrere Ebenen unter dem gewaehlten Ordner.
func walkInDir(t catalogTool, dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return ""
	}
	if p := dirLooksRight(dir, t); p != "" {
		return p
	}
	return walkForMarker(t, []string{dir}, 4, 4000, 4*time.Second)
}

// defaultInstallDir ist der Programmbereich dieses Rechners. Installiert wird
// nie mehr in einen im Hub vorgegebenen Pfad.
func defaultInstallDir(name string) string {
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		base = "."
	}
	return filepath.Join(base, "sesame", "apps", name)
}

func loadOverrides() map[string]string {
	b, err := os.ReadFile(overridesPath())
	if err != nil {
		return map[string]string{}
	}
	m := map[string]string{}
	if json.Unmarshal(b, &m) != nil {
		return map[string]string{}
	}
	return m
}

func saveOverrides(m map[string]string) error {
	p := overridesPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o644)
}

// markerName ist die Datei, an der eine Installation erkennbar ist.
func markerName(t catalogTool) string {
	if t.Marker != "" {
		return filepath.Base(filepath.FromSlash(t.Marker))
	}
	if len(t.Which) > 0 {
		n := t.Which[0]
		if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(n), ".exe") {
			return n + ".exe"
		}
		return n
	}
	return ""
}

// findTool sucht einen Fundort in klarer Reihenfolge. Die Festlegung des
// Bedieners schlaegt jede Erkennung - er hat recht, auch wenn das
// Erkennungszeichen nicht (mehr) im angegebenen Ordner liegt.
func findTool(t catalogTool) toolFound {
	if p := loadOverrides()[t.Name]; p != "" {
		if dirLooksRight(p, t) != "" {
			return toolFound{Path: p, Source: "festlegung"}
		}
		// Der Ordner kann der Elternordner sein (ComfyUI-Easy-Install legt den
		// Programmordner tiefer ab). Dann zaehlt der gefundene Unterordner,
		// nicht der eingegebene Pfad.
		if nested := walkInDir(t, p); nested != "" {
			return toolFound{Path: nested, Source: "festlegung/unterordner"}
		}
		return toolFound{Path: p, Source: "festlegung"}
	}
	// Zielordner des Bedieners als Suchwurzel — vor Prozess und Platte, weil
	// er den Ort bereits kennt und die Suche dort billig ist.
	if p := hintFor(t.Name); p != "" {
		if nested := walkInDir(t, p); nested != "" {
			return toolFound{Path: nested, Source: "zielordner"}
		}
	}
	if p := toolDirFromProcess(t); p != "" {
		return toolFound{Path: p, Source: "prozess"}
	}
	if p := dirFromRegistry(t); p != "" {
		return toolFound{Path: p, Source: "registry"}
	}
	if ok, p := detectTool(t); ok {
		return toolFound{Path: p, Source: "pfad"}
	}
	if p := searchMarker(t); p != "" {
		return toolFound{Path: p, Source: "suche"}
	}
	return toolFound{}
}

// dirLooksRight prueft nur, ob das Erkennungszeichen im Ordner liegt.
func dirLooksRight(dir string, t catalogTool) string {
	m := markerName(t)
	if m == "" {
		return dir
	}
	if fileExists(filepath.Join(dir, m)) {
		return dir
	}
	return ""
}

// toolDirFromProcess liest den Programmordner aus laufenden Kommandozeilen -
// verallgemeinert aus der ComfyUI-Erkennung, die genau so Portable- und
// Easy-Install-Varianten trifft.
func toolDirFromProcess(t catalogTool) string {
	m := markerName(t)
	if m == "" {
		return ""
	}
	if runtime.GOOS != "windows" {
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
			if dir := dirFromCmdline(strings.ReplaceAll(string(raw), "\x00", " "), m); dir != "" {
				return dir
			}
		}
		return ""
	}
	out := runOut("powershell", "-NoProfile", "-Command",
		`Get-CimInstance Win32_Process | Where-Object { $_.CommandLine -like '*`+m+`*' } | ForEach-Object { $_.CommandLine }`)
	for _, line := range strings.Split(out, "\n") {
		if dir := dirFromCmdline(line, m); dir != "" {
			return dir
		}
	}
	return ""
}

// dirFromCmdline: der Token vor der Erkennungsdatei nennt den Ort.
func dirFromCmdline(line, marker string) string {
	idx := strings.Index(line, marker)
	if idx < 0 {
		return ""
	}
	cand := strings.TrimSpace(line[:idx])
	if fields := strings.Fields(cand); len(fields) > 0 {
		dir := filepath.Dir(fields[len(fields)-1])
		if fileExists(filepath.Join(dir, marker)) {
			return dir
		}
	}
	return ""
}

// dirFromRegistry liest InstallLocation aus den Deinstallationsschluesseln -
// dort stehen MSI-Installationen, die nirgends im PATH liegen.
func dirFromRegistry(t catalogTool) string {
	if runtime.GOOS != "windows" {
		return ""
	}
	needle := t.Label
	if needle == "" {
		needle = t.Name
	}
	for _, root := range []string{
		`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`,
		`HKLM\SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall`,
		`HKCU\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`,
	} {
		out, _ := runTimeout(6*time.Second, "reg", "query", root, "/s")
		if loc := parseInstallLocation(out, needle); loc != "" {
			if dir := dirLooksRight(loc, t); dir != "" {
				return dir
			}
		}
	}
	return ""
}

// parseInstallLocation koppelt DisplayName und InstallLocation je
// Registry-Block (alphabetisch steht der Name vor dem Ort).
func parseInstallLocation(regOut, needle string) string {
	name, loc := "", ""
	flush := func() string {
		if loc != "" && name != "" &&
			strings.Contains(strings.ToLower(name), strings.ToLower(needle)) {
			return strings.Trim(loc, `"'`)
		}
		return ""
	}
	for _, line := range strings.Split(regOut, "\n") {
		line = strings.TrimRight(line, "\r")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if strings.HasPrefix(fields[0], "HKEY_") {
			if hit := flush(); hit != "" {
				return hit
			}
			name, loc = "", ""
			continue
		}
		if len(fields) < 3 {
			continue
		}
		val := strings.Join(fields[2:], " ")
		switch strings.ToLower(fields[0]) {
		case "displayname":
			name = val
		case "installlocation":
			loc = val
		}
	}
	return flush()
}

// searchMarker sucht begrenzt nach der Erkennungsdatei - in ZWEI Laeufen: der
// flache Lauf (4 Ebenen, 6000 Ordner, 5 s) und, wenn er nichts findet, der
// ERWEITERTE Lauf (8 Ebenen, 20000 Ordner, 10 s). So werden auch
// Installationen in tieferen Unterordnern gefunden (z. B.
// Users/<name>/AppData/Local/Programs/<tool>). Beide Laeufe lesen nur -
// schadlos, nichts wird angefasst - und nutzen dieselbe Skip-Liste.
// searchRootsFunc macht die Suchwurzeln austauschbar (Tests setzen eigene).
var searchRootsFunc = searchRoots

func searchMarker(t catalogTool) string {
	return searchMarkerIn(t, searchRootsFunc())
}

func searchMarkerIn(t catalogTool, roots []string) string {
	if p := walkForMarker(t, roots, 4, 6000, 5*time.Second); p != "" {
		return p
	}
	return walkForMarker(t, roots, 8, 20000, 10*time.Second)
}

func walkForMarker(t catalogTool, roots []string, maxDepth, maxSeen int, budget time.Duration) string {
	m := markerName(t)
	if m == "" {
		return ""
	}
	deadline := time.Now().Add(budget)
	seen := 0
	skip := map[string]bool{
		"windows": true, "$recycle.bin": true, "system volume information": true,
		"node_modules": true, ".git": true, "proc": true, "sys": true, "dev": true,
	}
	found := ""
	var walk func(dir string, depth int) bool
	walk = func(dir string, depth int) bool {
		if found != "" || seen > maxSeen || time.Now().After(deadline) {
			return true
		}
		if depth < 0 {
			return false // Zweig zu tief: ueberspringen, nicht alles abbrechen
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			return false
		}
		for _, e := range ents {
			if found != "" || seen > 6000 || time.Now().After(deadline) {
				return true
			}
			if !e.IsDir() {
				if strings.EqualFold(e.Name(), m) {
					found = dir
					return true
				}
				continue
			}
			low := strings.ToLower(e.Name())
			if skip[low] || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			seen++
			if walk(filepath.Join(dir, e.Name()), depth-1) {
				return true
			}
		}
		return false
	}
	for _, root := range roots {
		if walk(root, maxDepth) {
			break
		}
	}
	return found
}

// searchRoots sind die Plattenanfaenge, nach denen gesucht wird.
func searchRoots() []string {
	if runtime.GOOS == "windows" {
		roots := []string{}
		for _, letter := range "CDEFGHIJK" {
			p := string(letter) + `:\`
			if fi, err := os.Stat(p); err == nil && fi.IsDir() {
				roots = append(roots, p)
			}
		}
		return roots
	}
	return []string{"/opt", "/usr/local", "/home", "/srv"}
}

// builtinSpec kennt die Erkennungszeichen der eingebauten Rezepte. Damit
// greift die Zweitinstallations-Sperre auch ohne Katalog (Hub nicht erreichbar).
func builtinSpec(name string) catalogTool {
	if name == "comfyui" {
		return catalogTool{Name: name, Marker: "main.py"}
	}
	return catalogTool{Name: name, Which: []string{name}}
}

// alreadyInstalled ist die Suche hinter der Auswahl fuer fehlende Software:
// entschieden wird IMMER mit Suche - Katalog-Eintrag, sonst eingebautes
// Erkennungszeichen - inklusive des erweiterten Laufs in Unterordnern.
func alreadyInstalled(name string, specs []catalogTool) toolFound {
	for _, t := range specs {
		if t.Name == name {
			return findTool(t) // der Katalog ist die Autoritaet
		}
	}
	return findTool(builtinSpec(name))
}
