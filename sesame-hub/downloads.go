// downloads.go — die abgelegten Pakete als Installationsquelle.
//
// Bisher waren die Pakete nur ueber die Versionsfrage (/client-update) und den
// Auslieferer (/client/...) erreichbar. Fuer ein neues Geraet braucht man eine
// Stelle, die zeigt, was es gibt: diese Datei listet alle Pakete mit Groesse
// und Pruefsumme auf - die Dateien selbst liefert der bestehende /client/-Weg,
// damit es nur einen Auslieferpfad gibt.
package main

import (
	"crypto/sha256"
	"encoding/hex"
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

type downloadEntry struct {
	Kind     string `json:"kind"`     // client | desktop
	Version  string `json:"version"`  // 0.17.2
	Platform string `json:"platform"` // windows-amd64, linux-amd64, …
	File     string `json:"file"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256,omitempty"`
	URL      string `json:"url"`
}

// sumCache haelt die Pruefsummen, damit ein 50-MB-Paket nicht bei jedem
// Seitenaufruf erneut gelesen wird. Der Schluessel enthaelt Groesse und
// Aenderungszeit - wird die Datei ersetzt, faellt der Eintrag heraus.
type sumKey struct {
	path  string
	size  int64
	mtime time.Time
}

var (
	sumMu    sync.Mutex
	sumCache = map[sumKey]string{}
)

func shaCached(path string, size int64, mtime time.Time) string {
	key := sumKey{path, size, mtime}
	sumMu.Lock()
	if s, ok := sumCache[key]; ok {
		sumMu.Unlock()
		return s
	}
	sumMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	sum := hex.EncodeToString(h.Sum(nil))

	sumMu.Lock()
	sumCache[key] = sum
	sumMu.Unlock()
	return sum
}

// scanDownloads liest client/<version>/ und ordnet jede Datei ein: der Desktop
// heisst sesame-desktop.exe, der Kern sesame-<os>-<arch>[.exe].
func scanDownloads(dir, base string) ([]downloadEntry, error) {
	versions, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := []downloadEntry{}
	for _, v := range versions {
		if !v.IsDir() {
			continue
		}
		ver := strings.TrimPrefix(v.Name(), "v")
		files, err := os.ReadDir(filepath.Join(dir, v.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			full := filepath.Join(dir, v.Name(), f.Name())
			fi, err := f.Info()
			if err != nil {
				continue
			}
			e := downloadEntry{Version: ver, File: f.Name(), Size: fi.Size(),
				URL: strings.TrimRight(base, "/") + "/client/" + v.Name() + "/" + f.Name()}
			if strings.EqualFold(f.Name(), "sesame-desktop.exe") {
				e.Kind, e.Platform = "desktop", "windows-amd64"
			} else if key, ok := hubAssetKey(f.Name()); ok {
				e.Kind, e.Platform = "client", key
			} else {
				continue // fremde Dateien bleiben aussen vor
			}
			e.SHA256 = shaCached(full, fi.Size(), fi.ModTime())
			out = append(out, e)
		}
	}
	// Neueste Fassung zuerst, darin der Kern vor dem Desktop (wer ein neues
	// Geraet aufsetzt, braucht zuerst den Kern).
	sort.Slice(out, func(i, j int) bool {
		if out[i].Version != out[j].Version {
			return verLess(out[j].Version, out[i].Version)
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind == "client"
		}
		return out[i].Platform < out[j].Platform
	})
	return out, nil
}

// registerDownloads haengt GET /downloads an: die Liste aller Pakete.
func registerDownloads(mux *http.ServeMux, jobsPath, publicURL string, writeJSON func(http.ResponseWriter, any)) {
	clientDir := filepath.Join(filepath.Dir(jobsPath), "client")
	mux.HandleFunc("/downloads", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		base := strings.TrimRight(strings.TrimSpace(publicURL), "/")
		if base == "" {
			base = "http://" + r.Host
		}
		entries, err := scanDownloads(clientDir, base)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": fmt.Sprintf("keine Pakete: %v", err)})
			return
		}
		// Fuer die Anzeige: je Sorte die neueste Fassung - aeltere bleiben
		// erreichbar, stehen aber nicht im Weg.
		newest := map[string]string{}
		for _, e := range entries {
			if cur, ok := newest[e.Kind]; !ok || verLess(cur, e.Version) {
				newest[e.Kind] = e.Version
			}
		}
		writeJSON(w, map[string]any{"ok": true, "latest": newest, "packets": entries})
	})
}
