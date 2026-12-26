package main

// Dashboard: eine Seite im Hub, die den Betrieb zeigt und die Verwaltung
// uebernimmt (Tunnel anlegen, Workflows pflegen, Software-Liste). Der Hub ist
// die Stelle, an der alle Fäden zusammenlaufen - hier gehoert die Oberflaeche
// hin, nicht in ein zweites Werkzeug.

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed dashboard.html
var dashboardHTML []byte

type dashConfig struct {
	HubName    string
	JobsPath   string
	ToolsPath  string
	HermesURL  string // Chat-Container, baut Bundles (leer = Tunnel-Tab aus)
	StartedAt  time.Time
	Retention  time.Duration
	ExchangeFn func() (int, int64)
}

// toolSpec beschreibt eine Komponente so, dass Client und Dashboard dieselbe
// Wahrheit benutzen: wonach wird gesucht, und wie wird sie installiert.
type toolSpec struct {
	Name        string     `json:"name"`
	Label       string     `json:"label"`
	Hint        string     `json:"hint,omitempty"`
	Installable bool       `json:"installable"`
	Marker      string     `json:"marker,omitempty"` // Datei, die im Ordner liegen muss
	Paths       []string   `json:"paths,omitempty"`  // Kandidaten, * erlaubt
	Which       []string   `json:"which,omitempty"`  // Programmnamen im PATH
	Version     []string   `json:"version,omitempty"`
	DefaultPath string     `json:"default_path,omitempty"`
	Install     *installer `json:"install,omitempty"`
}

type installer struct {
	Kind         string       `json:"kind"` // git-pip | zip | none
	Repo         string       `json:"repo,omitempty"`
	URL          string       `json:"url,omitempty"`
	File         string       `json:"file,omitempty"`
	Resolve      *toolResolve `json:"resolve,omitempty"` // aktuellen Stand ermitteln
	Methods      []toolMethod `json:"methods,omitempty"` // Art "command": mehrere Installationswege
	Pip          []string     `json:"pip,omitempty"`
	Requirements string       `json:"requirements,omitempty"`
	Venv         bool         `json:"venv,omitempty"`
}

// toolResolve beschreibt, wie der Client den gerade neuesten Stand ermittelt:
// github-release (repo + asset) oder index-newest (url + pattern). Die feste
// Adresse im Rezept bleibt Notnagel.
type toolResolve struct {
	Kind    string `json:"kind"`
	Repo    string `json:"repo,omitempty"`
	Asset   string `json:"asset,omitempty"`
	URL     string `json:"url,omitempty"`
	Pattern string `json:"pattern,omitempty"`
}

// toolMethod ist ein Installationsweg der Art "command" (z. B. winget ueber
// PowerShell wie auf git-scm.com/install/windows). Das Rezept kann mehrere
// listen; der Client nimmt den ersten Weg, dessen Werkzeug vorhanden ist.
type toolMethod struct {
	Name    string `json:"name"`
	Binary  string `json:"binary,omitempty"` // das Programm, das vorhanden sein muss
	Shell   string `json:"shell,omitempty"`  // powershell | cmd | sh
	Command string `json:"command"`
}

// defaultTools ist die Liste, mit der ein frischer Hub startet. Ohne
// vorgegebene Installationspfade: wo Programme liegen, meldet der Worker
// (Festlegung, Prozesse, Registry, Suche) - vorgegebene Pfade hatten zweite
// Installationen neben der echten erzeugt.
func defaultTools() []toolSpec {
	return []toolSpec{
		{Name: "python", Label: "Python", Installable: false,
			Hint:    "Python 3.10+ wird fuer ComfyUI und die Studio-Skripte gebraucht.",
			Which:   []string{"python3", "python"},
			Version: []string{"--version"}},
		{Name: "studio", Label: "Studio-Skripte (comfy.py)", Installable: false,
			Hint:   "Die Skripte kommen aus dem Studio-Ordner; der Installer legt nur die Abhaengigkeiten an.",
			Marker: "tools/comfy.py"},
		{Name: "comfyui", Label: "ComfyUI", Installable: true,
			Hint:   "ComfyUI rechnet die Bilder; ohne Dienst auf 127.0.0.1:8189 schlaegt jeder Bildauftrag fehl.",
			Marker: "main.py",
			Install: &installer{Kind: "git-pip", Venv: true,
				Repo:         "https://github.com/comfyanonymous/ComfyUI",
				Pip:          []string{"torch", "torchvision", "torchaudio"},
				Requirements: "requirements.txt"}},
		{Name: "blender", Label: "Blender", Installable: true,
			Hint:  "Nur fuer 3D-Auftraege (Szene bauen, GLB exportieren) noetig. Installiert IMMER den neuesten 4.5-LTS; 5.x auf Anfrage (Skript-Kompatibilitaet pruefen).",
			Which: []string{"blender"},
			Install: &installer{Kind: "zip",
				URL:  "https://download.blender.org/release/Blender4.5/blender-4.5.18-windows-x64.zip",
				File: "blender-4.5.18-windows-x64.zip",
				Resolve: &toolResolve{Kind: "index-newest",
					URL:     "https://download.blender.org/release/Blender4.5/",
					Pattern: `blender-4\.5\.[0-9]+-windows-x64\.zip`}}},
		{Name: "ffmpeg", Label: "FFmpeg", Installable: true,
			Hint:  "Nur fuer Video/Motion-Capture-Auftraege noetig. Die Adresse zeigt immer den aktuellen Build.",
			Which: []string{"ffmpeg"},
			Install: &installer{Kind: "zip",
				URL:  "https://www.gyan.dev/ffmpeg/builds/ffmpeg-release-essentials.zip",
				File: "ffmpeg-release-essentials.zip"}},
		{Name: "photocraft", Label: "PhotoCraft", Installable: true,
			Hint: "Freier Open-Source-Bildeditor (ArtCraft-Suite). Installiert IMMER das neueste Release (Aufloesung zur Laufzeit ueber GitHub).",
			Install: &installer{Kind: "zip",
				URL:  "https://github.com/storytold/photocraft/releases/download/v0.24.6/photocraft-0.24.6-windows-x64-portable.zip",
				File: "photocraft-0.24.6-windows-x64-portable.zip",
				Resolve: &toolResolve{Kind: "github-release",
					Repo:  "storytold/photocraft",
					Asset: "windows-x64-portable.zip"}}},
		{Name: "git", Label: "Git", Installable: true,
			Hint:  "Wird gebraucht, um ComfyUI und Workflow-Beispiele zu holen. Verschiedene Wege wie auf git-scm.com/install/windows: winget ueber PowerShell (Eingabeaufforderung geht auch), sonst Chocolatey; als Handweg gibt es dort die Setup- und Portable-Pakete. Der Client nimmt den ersten Weg, dessen Werkzeug vorhanden ist.",
			Which: []string{"git"}, Version: []string{"--version"},
			Install: &installer{Kind: "command", Methods: []toolMethod{
				{Name: "winget (PowerShell)", Binary: "winget", Shell: "powershell",
					Command: "winget install --id Git.Git -e --source winget --accept-package-agreements --accept-source-agreements"},
				{Name: "Chocolatey", Binary: "choco", Shell: "cmd",
					Command: "choco install git -y"},
			}}},
	}
}

type toolStore struct {
	mu    sync.Mutex
	path  string
	tools []toolSpec
}

func openTools(path string) *toolStore {
	s := &toolStore{path: path, tools: defaultTools()}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			var f struct {
				Version int        `json:"version"`
				Tools   []toolSpec `json:"tools"`
			}
			if err := json.Unmarshal(b, &f); err == nil && len(f.Tools) > 0 {
				s.tools = f.Tools
			}
		}
	}
	return s
}

func (s *toolStore) list() []toolSpec {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]toolSpec(nil), s.tools...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *toolStore) replace(tools []toolSpec) error {
	seen := map[string]bool{}
	for _, t := range tools {
		if !workflowNameRE.MatchString(t.Name) {
			return fmt.Errorf("ungueltiger Name %q (Buchstaben, Ziffern, . _ -)", t.Name)
		}
		if seen[t.Name] {
			return fmt.Errorf("Name %q kommt doppelt vor", t.Name)
		}
		seen[t.Name] = true
		if t.Installable && t.Install == nil {
			return fmt.Errorf("%s: installierbar, aber kein install-Rezept", t.Name)
		}
		if t.Install != nil && !map[string]bool{"git-pip": true, "zip": true, "none": true, "command": true}[t.Install.Kind] {
			return fmt.Errorf("%s: unbekannte Art %q (git-pip, zip, none, command)", t.Name, t.Install.Kind)
		}
		if t.Install != nil && t.Install.Kind == "command" {
			ok := false
			for _, m := range t.Install.Methods {
				if m.Name != "" && m.Command != "" {
					ok = true
				}
			}
			if !ok {
				return fmt.Errorf("%s: die Art command braucht mindestens einen Weg (name und command)", t.Name)
			}
		}
		if t.Install != nil && t.Install.Resolve != nil {
			r := t.Install.Resolve
			switch r.Kind {
			case "github-release":
				if r.Repo == "" || r.Asset == "" {
					return fmt.Errorf("%s: Aufloesung github-release braucht repo und asset", t.Name)
				}
			case "index-newest":
				if r.URL == "" || r.Pattern == "" {
					return fmt.Errorf("%s: Aufloesung index-newest braucht url und pattern", t.Name)
				}
			default:
				return fmt.Errorf("%s: unbekannte Aufloesungsart %q (github-release, index-newest)", t.Name, r.Kind)
			}
		}
	}
	s.mu.Lock()
	s.tools = tools
	s.mu.Unlock()
	if s.path == "" {
		return nil
	}
	b, _ := json.MarshalIndent(struct {
		Version int        `json:"version"`
		Tools   []toolSpec `json:"tools"`
	}{1, tools}, "", "  ")
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(s.path, b, 0o600)
}

func (s *toolStore) reset() error { return s.replace(defaultTools()) }

func registerDashboard(mux *http.ServeMux, cfg dashConfig) {
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(dashboardHTML)
	})

	// GET /meta — Kennzahlen, die die Seite oben anzeigt.
	mux.HandleFunc("/meta", func(w http.ResponseWriter, r *http.Request) {
		n, size := 0, int64(0)
		if cfg.ExchangeFn != nil {
			n, size = cfg.ExchangeFn()
		}
		writeJSON(w, map[string]any{
			"ok": true, "hub": cfg.HubName, "version": version,
			"uptime_s":       int(time.Since(cfg.StartedAt).Seconds()),
			"retention_days": int(cfg.Retention.Hours() / 24),
			"files":          n, "files_bytes": size,
			"tunnel": cfg.HermesURL != "",
		})
	})

	// Tunnel: das Bundle baut der Chat-Container (er hat Schluessel und
	// sesame-Binary). Der Hub reicht nur durch, damit die Seite auf einem
	// Port bleibt.
	if cfg.HermesURL != "" {
		mux.HandleFunc("/admin/client", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodPost:
				forward(w, r, cfg.HermesURL+"/api/client", true)
			case http.MethodGet:
				// Download des fertigen Bundles
				forward(w, r, cfg.HermesURL+"/api/client/download"+"?"+r.URL.RawQuery, false)
			default:
				http.Error(w, "GET oder POST", http.StatusMethodNotAllowed)
			}
		})
	}
}

// forward leitet eine Anfrage an den Chat-Container weiter. Der Body wird
// unveraendert durchgereicht (multipart bleibt multipart), nur der Bundle-Pfad
// in der Antwort zeigt danach auf den Hub.
func forward(w http.ResponseWriter, r *http.Request, target string, rewrite bool) {
	req, err := http.NewRequest(r.Method, target, r.Body)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	client := &http.Client{Timeout: 180 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		writeJSON(w, map[string]any{"ok": false, "error": "Chat-Container nicht erreichbar: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if rewrite {
		body = []byte(strings.ReplaceAll(string(body), "/api/client/download", "/admin/client"))
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	// Content-Disposition (Dateiname) muss mit durch — sonst nennt der Browser
	// die Datei nach dem Pfad ("client") statt nach ihrem Namen.
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		w.Header().Set("Content-Disposition", cd)
	}
	// Content-Length nur, wenn der Body unveraendert bleibt: beim Umschreiben
	// des Bundle-Pfads wird er kuerzer, und die versprochene Laenge haengt dann
	// den Download auf.
	if !rewrite {
		if cl := resp.Header.Get("Content-Length"); cl != "" {
			w.Header().Set("Content-Length", cl)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}
