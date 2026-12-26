// paths.go — Pfade gehören dem Gerät, nicht dem Auftrag.
//
// Ein Auftrag entsteht auf dem Hub und nennt Programme an ihrem Ort: auf dem
// Zielrechner
// liegt Blender unter F:\…, auf einem anderen unter C:\Program Files\…. Derselbe
// Befehl darf trotzdem überall laufen. Dafür zwei Wege:
//
//  1. Platzhalter: {blender}, {comfyui}, {python}, {ffmpeg}, {git}, {sesame},
//     {studio}, {home}, {temp}, {projects} — der Worker setzt seinen eigenen
//     Pfad ein. Das ist der saubere Weg für neue Aufträge.
//  2. Übersetzung: absolute Pfade, die es hier nicht gibt, werden anhand ihres
//     Erkennungsmerkmals auf das hiesige Gegenstück umgebogen (…\blender.exe,
//     …\ComfyUI\…, …\python.exe, C:\Users\<wer>\…). So laufen auch ältere
//     Aufträge, die noch einen fremden Pfad tragen.
//
// Was nicht zugeordnet werden kann, bleibt unangetastet und wird gemeldet —
// ein falsch geratener Pfad wäre schlimmer als ein sichtbarer Fehlschlag.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
)

// pathTable liefert die Platzhalter dieses Geräts. Wo ein Werkzeug fehlt,
// fehlt auch der Platzhalter — der Auftrag scheitert dann sichtbar statt
// stillschweigend am falschen Ort zu laufen.
func pathTable() map[string]string {
	c := gatherCapabilities()
	t := map[string]string{}
	for name, p := range c.Tools {
		if strings.TrimSpace(p) != "" {
			t[name] = p
		}
	}
	// Der Kern selbst und der Desktop (falls gemeldet).
	if p := selfPath(); p != "" {
		t["sesame"] = p
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		t["home"] = home
	}
	t["temp"] = os.TempDir()
	// Projektordner: der Studio-Bereich, wenn vorhanden (Projekt-Ablage).
	for _, root := range studioRoots() {
		t["projects"] = root
		break
	}
	return t
}

// markerRules ordnet einem Pfadbestandteil das Platzhalter-Ziel zu. Reihenfolge
// zählt: der erste Treffer gewinnt, deshalb steht ComfyUI vor python (dessen
// Ordner heisst im Easy-Install "python_embeded").
var markerRules = []struct {
	marker string
	token  string
	tail   bool // Rest hinter dem Merkmal anhängen (Ordnerpfade)
}{
	{"comfyui", "comfyui", true},
	{"blender foundation", "blender", false},
	{"freemocap", "freemocap", true},
	{"photocraft", "photocraft", true},
	{"rgbmocap", "rgbmocap", true},
}

// pathToken findet absolute Pfade in einem Befehl: in Anführungszeichen auch
// mit Leerzeichen, sonst bis zum nächsten Leerzeichen.
func pathTokens(cmd string) [][2]int {
	var out [][2]int
	i := 0
	for i < len(cmd) {
		c := cmd[i]
		if c != '\'' && c != '"' {
			i++
			continue
		}
		quote := c
		j := i + 1
		for j < len(cmd) && cmd[j] != quote {
			j++
		}
		inner := cmd[i+1 : min(j, len(cmd))]
		if strings.HasPrefix(inner, "/") || (len(inner) > 2 && inner[1] == ':' && (inner[2] == '\\' || inner[2] == '/')) {
			out = append(out, [2]int{i + 1, min(j, len(cmd))})
		}
		i = j + 1
	}
	// Unquoted: Windows-Laufwerkspfade und POSIX-Pfade mit / am Wortanfang.
	re := regexp.MustCompile(`(?:^|\s)([A-Za-z]:\\[^\s'"|<>]+|/[A-Za-z0-9._\-]+/[^\s'"|<>]*)`)
	for _, m := range re.FindAllStringSubmatchIndex(cmd, -1) {
		start, end := m[2], m[3]
		overlap := false
		for _, r := range out {
			if start < r[1] && end > r[0] {
				overlap = true
				break
			}
		}
		if !overlap {
			out = append(out, [2]int{start, end})
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a][0] < out[b][0] })
	return out
}

// joinPath hängt einen Rest an eine Basis — mit dem Trenner des Systems und
// ohne doppelte Trenner.
func joinPath(base, tail string) string {
	tail = strings.TrimLeft(strings.ReplaceAll(tail, "/", string(os.PathSeparator)), string(os.PathSeparator))
	if tail == "" {
		return base
	}
	return strings.TrimRight(base, "/\\") + string(os.PathSeparator) + tail
}

// translatePath bildet einen fremden Pfad auf diesen Rechner ab. found=false
// heisst: unbekannt, unverändert lassen und melden.
func translatePath(p string, table map[string]string) (string, bool) {
	if p == "" {
		return p, false
	}
	// Auch auf Linux: Windows-Trenner zuerst vereinheitlichen, sonst findet
	// keine Regel ihren Marker.
	slash := strings.ReplaceAll(p, "\\", "/")
	low := strings.ToLower(slash)

	// Ist das schon ein Pfad dieses Geräts? Dann nicht anfassen.
	for _, base := range table {
		if base == "" {
			continue
		}
		b := strings.ToLower(strings.ReplaceAll(base, "\\", "/"))
		if low == b || strings.HasPrefix(low, strings.TrimRight(b, "/")+"/") {
			return p, false
		}
	}

	// 1) Haus des Bedieners: C:\Users\<wer>\… bzw. /home/<wer>/…
	for _, marker := range []string{"/users/", "/home/"} {
		if i := strings.Index(low, marker); i >= 0 {
			rest := low[i+len(marker):]
			if k := strings.IndexByte(rest, '/'); k >= 0 {
				if home := table["home"]; home != "" {
					return joinPath(home, slash[i+len(marker)+k:]), true
				}
			}
		}
	}
	// 2) Temp-Ordner
	for _, marker := range []string{"/appdata/local/temp/", "/tmp/"} {
		if i := strings.LastIndex(low, marker); i >= 0 {
			if tmp := table["temp"]; tmp != "" {
				return joinPath(tmp, slash[i+len(marker):]), true
			}
		}
	}
	// 3) Programme über ihr Merkmal im Pfad. Der LETZTE Treffer zählt:
	//    "F:\ComfyUI\ComfyUI-Easy-Install\ComfyUI\…" meint den inneren Ordner.
	for _, rule := range markerRules {
		i := strings.LastIndex(low, rule.marker)
		if i < 0 {
			continue
		}
		base := table[rule.token]
		if base == "" {
			continue
		}
		if !rule.tail {
			return base, true
		}
		return joinPath(base, slash[i+len(rule.marker):]), true
	}
	// 4) Nach dem Dateinamen: blender.exe, python.exe, ffmpeg.exe, git.exe …
	base := strings.ToLower(path.Base(slash))
	base = strings.TrimSuffix(base, ".exe")
	if v := table[base]; v != "" {
		return v, true
	}
	for token, v := range table {
		if v != "" && strings.HasPrefix(base, token) {
			return v, true
		}
	}
	return p, false
}

// translateCommand setzt Platzhalter ein und biegt fremde Pfade um. Die Liste
// der Änderungen geht ins Auftragsprotokoll, damit niemand raten muss, was
// tatsächlich ausgeführt wurde.
//
// Reihenfolge: erst die Pfade (sie stehen so im Auftrag, wie der Hub sie kennt),
// dann die Platzhalter — sonst würde ein eingesetzter lokaler Pfad gleich noch
// einmal geprüft und als "unbekannt" gemeldet.
func translateCommand(cmd string, table map[string]string) (string, []string) {
	var notes []string
	out := cmd

	// Absolute Pfade, die es hier nicht gibt, übersetzen.
	for _, span := range reverse(pathTokens(out)) {
		raw := out[span[0]:span[1]]
		plain := strings.ReplaceAll(raw, `\`, string(os.PathSeparator))
		if _, err := os.Stat(plain); err == nil {
			continue // gibt es hier — nicht anfassen
		}
		if mapped, ok := translatePath(raw, table); ok {
			out = out[:span[0]] + mapped + out[span[1]:]
			notes = append(notes, raw+" → "+mapped)
		} else {
			notes = append(notes, "Pfad unbekannt, unverändert: "+raw)
		}
	}

	// Platzhalter: {blender}, {temp} … Der Trenner direkt danach gehört zum
	// Pfad und wird mit angepasst ({temp}\x auf Linux -> …/x).
	out, tokNotes := expandTokens(out, table)
	notes = append(notes, tokNotes...)
	return out, notes
}

// isPlaceholderName sagt, ob der Inhalt zwischen geschweiften Klammern ein
// Platzhalter sein kann: {blender}, {temp}, {comfyui}. Ein Skriptblock wie
// "{ $_.CommandLine -like '*x*' }" ist keiner und bleibt unangetastet.
func isPlaceholderName(s string) bool {
	if s == "" || len(s) > 24 {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// expandTokens setzt die Platzhalter ein. Steht direkt danach ein Trenner des
// "anderen" Systems, wird er mitgedreht — sonst entsteht auf Linux ein Dateiname
// mit Backslash.
func expandTokens(cmd string, table map[string]string) (string, []string) {
	var notes []string
	var b strings.Builder
	i := 0
	for i < len(cmd) {
		if cmd[i] != '{' {
			b.WriteByte(cmd[i])
			i++
			continue
		}
		j := strings.IndexByte(cmd[i:], '}')
		if j < 0 {
			b.WriteString(cmd[i:])
			break
		}
		j += i
		inner := cmd[i+1 : j]
		// Nur echte Platzhalter anfassen: ein einfacher Name aus Buchstaben,
		// Ziffern und Unterstrichen. Alles andere sind Skriptblöcke — etwa in
		// PowerShell "{ $_.CommandLine }" — und gehört unverändert durchgereicht.
		// Vorher wurde jeder Block als unbekannter Platzhalter gemeldet und der
		// Befehl damit zerlegt.
		if !isPlaceholderName(inner) {
			b.WriteByte(cmd[i])
			i++
			continue
		}
		name := strings.ToLower(inner)
		val, ok := table[name]
		if !ok || val == "" {
			notes = append(notes, "{"+name+"} unbekannt auf diesem Rechner")
			b.WriteString(cmd[i : j+1])
			i = j + 1
			continue
		}
		b.WriteString(val)
		notes = append(notes, "{"+name+"} → "+val)
		i = j + 1
		// Trennner direkt am Platzhalter an das System anpassen.
		if i < len(cmd) {
			c := cmd[i]
			if os.PathSeparator == '/' && c == '\\' {
				b.WriteByte('/')
				i++
			} else if os.PathSeparator == '\\' && c == '/' {
				b.WriteByte('\\')
				i++
			}
		}
	}
	return b.String(), notes
}

// reverse liefert die Spannen von hinten — so verschieben Ersetzungen die noch
// offenen Positionen nicht.
func reverse(spans [][2]int) [][2]int {
	out := make([][2]int, len(spans))
	for i, sp := range spans {
		out[len(spans)-1-i] = sp
	}
	return out
}

// translateJobCommand ist der Einstieg für den Auftragslauf.
func translateJobCommand(cmd string) (string, []string) {
	if strings.TrimSpace(cmd) == "" {
		return cmd, nil
	}
	return translateCommand(cmd, pathTable())
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// cmdPaths zeigt, was der Übersetzer aus einem Befehl machen würde — zum
// Prüfen, bevor ein Auftrag an fremde Rechner geht.
func cmdPaths(args []string) int {
	fs := flag.NewFlagSet("paths", flag.ExitOnError)
	command := fs.String("command", "", "Befehl, der übersetzt werden soll")
	asJSON := fs.Bool("json", false, "maschinenlesbar")
	_ = fs.Parse(args)
	if strings.TrimSpace(*command) == "" {
		fmt.Fprintln(os.Stderr, `usage: sesame paths --command "<befehl>" [--json]`)
		return 2
	}
	table := pathTable()
	translated, notes := translateCommand(*command, table)
	if *asJSON {
		b, _ := json.MarshalIndent(map[string]any{
			"original": *command, "translated": translated,
			"notes": notes, "paths": table,
		}, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Println("hier:")
	names := make([]string, 0, len(table))
	for k := range table {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		fmt.Printf("  %-16s %s\n", k, table[k])
	}
	fmt.Println("\nübersetzt:")
	fmt.Println("  " + translated)
	if len(notes) > 0 {
		fmt.Println("\nhinweise:")
		for _, n := range notes {
			fmt.Println("  " + n)
		}
	}
	return 0
}
