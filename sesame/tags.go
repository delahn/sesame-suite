package main

// Rechner-Tags: freie Merkmale pro Rechner (z. B. "gpu", "buero"). Ein Auftrag
// kann Tags verlangen - dann landet er nur bei einem passenden Rechner. Der
// Rechnername gilt IMMER als eigenes Tag: "nur auf worker" ist also ein Auftrag
// mit tags ["worker"], ohne dass jemand den Rechner taggen muss. Gespeichert
// wie die Fundorte im Nutzer-Konfigordner, gesetzt wie diese per Befehl:
//
//	sesame tags set --tags "gpu,buero"
//	sesame tags list
//	sesame tags clear

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func tagsFile() string {
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		return "sesame-tags.json"
	}
	return filepath.Join(cfgDir, "sesame", "tags.json")
}

func readTags(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var raw struct {
		Tags []string `json:"tags"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil
	}
	return raw.Tags
}

func writeTags(path string, tags []string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(struct {
		Tags []string `json:"tags"`
	}{Tags: tags}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func loadTags() []string { return readTags(tagsFile()) }

// normTags raeumt eine Eingabe auf: Kommas/Leerzeichen trennen, Kleinschreibung
// (der Abgleich ist ohnehin ohne Gross/Klein), Leeres und Doppelte raus.
func normTags(in ...string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, part := range in {
		for _, t := range strings.FieldsFunc(part, func(r rune) bool {
			return r == ',' || r == ';' || r == ' '
		}) {
			t = strings.ToLower(strings.TrimSpace(t))
			if t == "" || seen[t] {
				continue
			}
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

func cmdTags(args []string) int {
	sub := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("tags", flag.ExitOnError)
	set := fs.String("tags", "", "Merkmale festlegen (kommagetrennt), z. B. --tags gpu,buero")
	asJSON := fs.Bool("json", false, "maschinenlesbar")
	_ = fs.Parse(args)
	path := tagsFile()

	switch sub {
	case "set":
		if strings.TrimSpace(*set) == "" {
			fmt.Fprintln(os.Stderr, "usage: sesame tags set --tags gpu,buero")
			return 2
		}
		tags := normTags(*set)
		if err := writeTags(path, tags); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
		fmt.Printf("Tags gesetzt: %s\n", strings.Join(tags, ", "))
		return 0
	case "clear":
		if err := writeTags(path, nil); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
		fmt.Println("Tags entfernt")
		return 0
	default: // list
		tags := loadTags()
		if *asJSON {
			b, _ := json.Marshal(map[string]any{"ok": true, "file": path, "tags": tags})
			fmt.Println(string(b))
			return 0
		}
		if len(tags) == 0 {
			fmt.Println("keine Tags gesetzt (der Rechnername gilt trotzdem als Tag)")
		} else {
			fmt.Printf("Tags: %s\n  (der Rechnername gilt zusätzlich als Tag)\n", strings.Join(tags, ", "))
		}
		return 0
	}
}
