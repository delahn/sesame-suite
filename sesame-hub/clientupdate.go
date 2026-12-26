package main

// Client-Aktualisierung ueber den Hub. GET /client-update sagt, welche
// Client-Version gerade neueste ist (aus den GitHub-Releases, zehn Minuten
// zwischengespeichert); POST {"machine":"…"} reiht fuer genau diesen Rechner
// einen Aktualisierungs-Auftrag ein. Der Auftrag traegt den Rechnernamen als
// Tag - dank Tags landet er nur dort. Der Client kennt seinen eigenen Ort
// (er meldet ihn als Werkzeug "sesame"), buegt die neue Version drueber und
// startet seinen Dienst so neu, wie es seine oertliche update.json beschreibt.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// clientUpdateRepo ist das Projekt mit den Client-Releases.
const clientUpdateRepo = "delahn/sesame-suite"

type clientUpdateInfo struct {
	Latest string            `json:"latest"`
	Assets map[string]string `json:"assets"`
	Source string            `json:"source"`
	// Desktop-Paket: eigene Fassung, eigene Datei (der Desktop bettet den
	// Kern ein, hat aber seinen eigenen Versionsstand).
	Desktop    string `json:"desktop,omitempty"`
	DesktopURL string `json:"desktop_url,omitempty"`
	// Prüfsummen, damit der Client eine halb geladene Datei erkennt, bevor er
	// sie eintauscht ("Diese App kann auf dem PC nicht ausgeführt werden").
	DesktopSHA string            `json:"desktop_sha256,omitempty"`
	AssetsSHA  map[string]string `json:"assets_sha256,omitempty"`
}

var (
	cuMu    sync.Mutex
	cuCache clientUpdateInfo
	cuAt    time.Time
)

// fetchClientUpdate liest die GitHub-Releases und nimmt das neueste sesame-v*
// (hub-v* ist der Hub und fuehrt hier in die Irre).
func fetchClientUpdate() (clientUpdateInfo, error) {
	cuMu.Lock()
	if cuCache.Latest != "" && time.Since(cuAt) < 10*time.Minute {
		defer cuMu.Unlock()
		return cuCache, nil
	}
	cuMu.Unlock()

	hc := &http.Client{Timeout: 10 * time.Second}
	resp, err := hc.Get("https://api.github.com/repos/" + clientUpdateRepo + "/releases?per_page=20")
	if err != nil {
		return clientUpdateInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return clientUpdateInfo{}, fmt.Errorf("GitHub antwortete %d", resp.StatusCode)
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
		return clientUpdateInfo{}, err
	}
	info := clientUpdateInfo{Assets: map[string]string{}, Source: "github"}
	for _, rel := range raw { // GitHub liefert neueste zuerst
		if rel.Draft || rel.Prerelease || !strings.HasPrefix(rel.TagName, "sesame-v") {
			continue
		}
		info.Latest = strings.TrimPrefix(rel.TagName, "sesame-v")
		for _, a := range rel.Assets {
			if key, ok := hubAssetKey(a.Name); ok {
				info.Assets[key] = a.URL
			}
		}
		break
	}
	if info.Latest == "" || len(info.Assets) == 0 {
		return clientUpdateInfo{}, fmt.Errorf("kein sesame-Release mit Paketen gefunden")
	}
	cuMu.Lock()
	cuCache, cuAt = info, time.Now()
	cuMu.Unlock()
	return info, nil
}

// hubAssetKey liest "sesame-windows-amd64.exe" -> "windows-amd64". Beinamen
// (sesame, sesame.exe) und Hub-Pakete zaehlen nicht.
func hubAssetKey(name string) (string, bool) {
	n := strings.TrimSuffix(strings.TrimPrefix(name, "sesame-"), ".exe")
	if n == name || n == "" {
		return "", false
	}
	parts := strings.Split(n, "-")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	return parts[0] + "-" + parts[1], true
}

// verLess vergleicht Versionsnummern als Zahlen: 0.9.9 < 0.10.0.
func verLess(a, b string) bool {
	as := strings.Split(strings.TrimPrefix(a, "v"), ".")
	bs := strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		if as[i] == bs[i] {
			continue
		}
		ai, aErr := strconv.Atoi(as[i])
		bi, bErr := strconv.Atoi(bs[i])
		if aErr == nil && bErr == nil {
			return ai < bi
		}
		return as[i] < bs[i]
	}
	return len(as) < len(bs)
}

// localClientUpdate liest die abgelegten Pakete: neueste Version (Zahlen als
// Zahlen), Pakete nach Plattform. Die Adressen zeigen auf die Adresse, mit der
// der Fragende den Hub gerade selbst angerufen hat - so fuer jeden Rechner im
// Netz erreichbar, ohne Umweg und ohne Geheimnisse auf den Arbeitern.
func localClientUpdate(dir, base string) (clientUpdateInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return clientUpdateInfo{}, err
	}
	// Zwei Sorten liegen nebeneinander: Verzeichnisse mit sesame-<os>-<arch>
	// (Kern) und solche mit sesame-desktop.exe (Desktop). Jede Sorte hat ihren
	// eigenen Versionsstand, deshalb getrennt suchen.
	best, bestDesk := "", ""
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if fileExistsIn(filepath.Join(dir, e.Name()), "sesame-desktop.exe") {
			if bestDesk == "" || verLess(bestDesk, e.Name()) {
				bestDesk = e.Name()
			}
			continue
		}
		if best == "" || verLess(best, e.Name()) {
			best = e.Name()
		}
	}
	if best == "" {
		return clientUpdateInfo{}, fmt.Errorf("keine Pakete abgelegt")
	}
	files, err := os.ReadDir(filepath.Join(dir, best))
	if err != nil {
		return clientUpdateInfo{}, err
	}
	info := clientUpdateInfo{Latest: strings.TrimPrefix(best, "v"), Assets: map[string]string{}, Source: "hub"}
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		if key, ok := hubAssetKey(f.Name()); ok {
			info.Assets[key] = strings.TrimRight(base, "/") + "/client/" + best + "/" + f.Name()
			full := filepath.Join(dir, best, f.Name())
			if fi, err := os.Stat(full); err == nil {
				if info.AssetsSHA == nil {
					info.AssetsSHA = map[string]string{}
				}
				// Dieselbe (zwischengespeicherte) Berechnung wie in /downloads.
				info.AssetsSHA[key] = shaCached(full, fi.Size(), fi.ModTime())
			}
		}
	}
	if len(info.Assets) == 0 {
		return clientUpdateInfo{}, fmt.Errorf("Version %s traegt keine Plattform-Pakete", best)
	}
	if bestDesk != "" {
		info.Desktop = strings.TrimPrefix(bestDesk, "v")
		info.DesktopURL = strings.TrimRight(base, "/") + "/client/" + bestDesk + "/sesame-desktop.exe"
		deskPath := filepath.Join(dir, bestDesk, "sesame-desktop.exe")
		if fi, err := os.Stat(deskPath); err == nil {
			info.DesktopSHA = shaCached(deskPath, fi.Size(), fi.ModTime())
		}
	}
	return info, nil
}

// fileExistsIn prueft eine Datei in einem Ordner (klein, ohne Statistik-Abfrage
// ueber den ganzen Baum).
func fileExistsIn(dir, name string) bool {
	fi, err := os.Stat(filepath.Join(dir, name))
	return err == nil && !fi.IsDir()
}

// jobLogger ist das Hub-Protokoll (logf) - als Schnittstelle, damit diese
// Datei seinen genauen Typ nicht kennen muss.
type jobLogger interface{ add(string, string) logEntry }

// registerClientUpdate haengt GET/POST /client-update an: GET beantwortet die
// Versionsfrage, POST reiht den Aktualisierungs-Auftrag fuer einen Rechner ein.
func registerClientUpdate(mux *http.ServeMux, store *jobStore, logf jobLogger, writeJSON func(http.ResponseWriter, any), jobsPath string, fleet *Fleet, exchangeDir, publicURL string) {
	// Die Pakete liegen neben der Warteschlange: client/<version>/<paket>.
	clientDir := filepath.Join(filepath.Dir(jobsPath), "client")
	_ = os.MkdirAll(clientDir, 0o755)

	// GET /client/<version>/<paket> liefert die Dateien aus (Pfade bleiben
	// innerhalb des Paketordners).
	mux.HandleFunc("/client/", func(w http.ResponseWriter, r *http.Request) {
		rel := path.Clean(strings.TrimPrefix(r.URL.Path, "/client/"))
		full := filepath.Join(clientDir, filepath.FromSlash(rel))
		if rel == "." || !strings.HasPrefix(full, filepath.Clean(clientDir)+string(os.PathSeparator)) {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, full)
	})

	// POST /client-upload?version=X&asset=NAME legt ein Paket ab - der
	// Auslieferungslauf nach dem Bauen schickt es hierher.
	mux.HandleFunc("/client-upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		ver := strings.TrimSpace(q.Get("version"))
		asset := filepath.Base(strings.TrimSpace(q.Get("asset")))
		if ver == "" || asset == "" || strings.ContainsAny(ver, `/\`) {
			writeJSON(w, map[string]any{"ok": false, "error": "version und asset noetig"})
			return
		}
		dir := filepath.Join(clientDir, ver)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		f, err := os.Create(filepath.Join(dir, asset))
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		defer f.Close()
		n, err := io.Copy(f, r.Body)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		logf.add("hub", "Client-Paket abgelegt: "+ver+"/"+asset)
		writeJSON(w, map[string]any{"ok": true, "version": ver, "asset": asset, "bytes": n})
	})

	mux.HandleFunc("/client-update", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			// Die Adressen in der Antwort müssen für die CLIENTS stimmen —
			// aus dem Aufruf abgeleitet sind sie falsch, sobald der Hub aus
			// dem Docker-Netz angesprochen wird.
			base := strings.TrimRight(strings.TrimSpace(publicURL), "/")
			if base == "" {
				base = "http://" + r.Host
			}
			info, err := localClientUpdate(clientDir, base)
			if err != nil {
				info, err = fetchClientUpdate() // nichts abgelegt -> GitHub (braucht ein oeffentliches Repo)
			}
			if err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "latest": info.Latest,
				"assets": info.Assets, "assets_sha256": info.AssetsSHA, "source": info.Source,
				"desktop": info.Desktop, "desktop_url": info.DesktopURL,
				"desktop_sha256": info.DesktopSHA})
		case http.MethodPost:
			var req struct {
				Machine string `json:"machine"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Machine) == "" {
				writeJSON(w, map[string]any{"ok": false, "error": "machine required"})
				return
			}
			// Ausgeschaltet? Dann erst aufwecken — der Auftrag wartet derweil in
			// der Schlange und wird beim Hochfahren geholt.
			woke := map[string]any{}
			if !machineOnline(req.Machine, 5*time.Minute) {
				if info, werr := wakeMachine(fleet, exchangeDir, req.Machine, false); werr == nil {
					woke = info
					logf.add("hub", "weckt "+req.Machine+" ("+fmt.Sprint(info["marker"])+")")
				} else {
					woke = map[string]any{"ok": false, "wake_error": werr.Error()}
					logf.add("hub", "wecken von "+req.Machine+" nicht möglich: "+werr.Error())
				}
			}

			// Den Ort seiner Client-Datei kennt nur der Rechner selbst - er
			// meldet ihn als Werkzeug "sesame". Ohne ihn kein Auftrag.
			beatsMu.Lock()
			b, seen := beats[req.Machine]
			beatsMu.Unlock()
			exe := ""
			if seen && b.Tools != nil {
				exe = b.Tools["sesame"]
			}
			if strings.TrimSpace(exe) == "" {
				msg := req.Machine + " meldet seinen Client-Pfad noch nicht (ab Client 0.16.0)"
				if woke["ok"] == true {
					msg += " — er wird gerade geweckt; sobald er sich meldet, den Auftrag erneut anstoßen"
				}
				writeJSON(w, map[string]any{"ok": false, "error": msg, "wake": woke})
				return
			}
			// cmd /c verschluckt Anfuehrungszeichen am Pfadanfang (und Go
			// doppelt sie beim Uebergaben) - deshalb fuehrt auf Windows die
			// PowerShell den Befehl aus, deren Parser Pfade kennt. Die Shell
			// waehlt das Betriebssystem des ZIEL-Rechners, nicht das hier.
			// --hub bekommt der Aufruf mit: das Kind kennt den Hub sonst
			// nicht und fragt GitHub - das bei privatem Projekt unsichtbar.
			// Die Adresse muss fuer den ZIEL-Rechner stimmen — aus dem Aufruf
			// abgeleitet ist sie falsch, wenn der Aufruf aus dem Docker-Netz kommt.
			hubURL := strings.TrimRight(strings.TrimSpace(publicURL), "/")
			if hubURL == "" {
				hubURL = "http://" + r.Host
			}
			// Kennt der Rechner seinen Desktop, geht er im selben Auftrag mit:
			// erst der Kern, dann der Desktop. Scheitert der Desktop, bleibt
			// der Kern trotzdem neu (der Client meldet das im Ergebnis).
			desk := ""
			if b.Tools != nil {
				desk = strings.TrimSpace(b.Tools["sesame-desktop"])
			}
			args := " update --yes --hub " + hubURL
			if desk != "" && b.OS == "windows" {
				args += " --desktop '" + desk + "'"
			}
			shell, cmdline := "sh", "'"+exe+"'"+args
			if b.OS == "windows" {
				shell, cmdline = "powershell", "& '"+exe+"'"+args
			}
			created, err := store.submit(job{Title: "Client aktualisieren",
				Shell: shell, Command: cmdline, Tags: []string{strings.ToLower(strings.TrimSpace(req.Machine))}})
			if err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			logf.add("hub", "Client-Aktualisierung fuer "+req.Machine+" eingereiht ("+created.ID+")")
			writeJSON(w, map[string]any{"ok": true, "job": created, "wake": woke})
		default:
			http.Error(w, "GET or POST", http.StatusMethodNotAllowed)
		}
	})
}
