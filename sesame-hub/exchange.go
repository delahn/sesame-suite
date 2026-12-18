package main

// Tauschordner: der einzige Weg, auf dem Daten zwischen NAS und Clients
// wandern. Bewusst flach — ein Name, keine Unterordner — damit kein Auftrag
// aus dem Verzeichnis ausbrechen kann. Große Dateien werden stückweise
// geschrieben (<name>.part) und erst nach Prüfsumme und Längenvergleich
// umbenannt, damit ein Abbruch keine halbe Datei als fertig hinterlässt.
//
// Abschluss (seit 0.8.14) auf zwei Wegen, beide ehrlich:
//   - ?total=M auf dem letzten Stück: sobald offset+len == total wird atomar
//     umbenannt und 201 mit {ok, name, size, sha256, complete: true} geantwortet.
//   - ?done=1&sha256=… wie bisher, dieselbe Antwort.
// Wer kein Chunking will, nimmt POST /files mit multipart — die Datei liegt
// danach wirklich da.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// metaFile trägt die Tags der Dateien (Name -> Tags). Mit führendem Punkt
// unsichtbar für Clients: validName lehnt solche Namen ab.
const metaFile = ".meta.json"

// exchangeError carries the HTTP status the client should see, so the client
// can tell "try again" (409, stale offset) from "this will never work" (413).
type exchangeError struct {
	status int
	msg    string
}

func (e exchangeError) Error() string { return e.msg }

func statusOf(err error) int {
	var ee exchangeError
	if errors.As(err, &ee) {
		return ee.status
	}
	return http.StatusConflict
}

type exchangeFile struct {
	Name     string   `json:"name"`
	Size     int64    `json:"size"`
	SHA256   string   `json:"sha256"`
	Modified string   `json:"modified"`
	Tags     []string `json:"tags"`
	Expires  string   `json:"expires"`
}

type hashEntry struct {
	size   int64
	mtime  int64
	sum    string
}

type exchange struct {
	dir       string
	maxUpload int64
	quota     int64
	retention time.Duration
	mu        sync.Mutex
	hmu       sync.Mutex
	hashes    map[string]hashEntry
}

func newExchange(dir string, maxUpload, quota int64, retention time.Duration) *exchange {
	return &exchange{dir: dir, maxUpload: maxUpload, quota: quota, retention: retention,
		hashes: map[string]hashEntry{}}
}

// validName lässt nur einen Dateinamen zu: kein Pfadtrenner, kein "..", nicht
// leer, nicht zu lang. Alles andere ist ein Versuch, aus dem Ordner zu kommen.
func validName(name string) error {
	if name == "" || len(name) > 180 {
		return errors.New("ungültiger Dateiname")
	}
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return errors.New("nur ein Dateiname, keine Pfade")
	}
	if strings.HasPrefix(name, ".") {
		return errors.New("Dateiname darf nicht mit Punkt beginnen")
	}
	return nil
}

func (x *exchange) path(name string) string { return filepath.Join(x.dir, name) }

// hashOf liefert die SHA-256-Summe einer fertigen Datei, mit Zwischenspeicher
// nach (Name, Größe, mtime) — sonst würde jede /files-Liste den ganzen Ordner
// durchhashen.
func (x *exchange) hashOf(name string, info os.FileInfo) string {
	x.hmu.Lock()
	defer x.hmu.Unlock()
	if e, ok := x.hashes[name]; ok && e.size == info.Size() && e.mtime == info.ModTime().UnixNano() {
		return e.sum
	}
	sum := fileSHA256(x.path(name))
	x.hashes[name] = hashEntry{size: info.Size(), mtime: info.ModTime().UnixNano(), sum: sum}
	return sum
}

func fileSHA256(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// loadMeta liest die Tag-Liste; eine fehlende oder kaputte Datei ist kein
// Fehler, sondern keine Tags.
func (x *exchange) loadMeta() map[string][]string {
	m := map[string][]string{}
	data, err := os.ReadFile(filepath.Join(x.dir, metaFile))
	if err != nil {
		return m
	}
	if json.Unmarshal(data, &m) != nil {
		return map[string][]string{}
	}
	return m
}

func (x *exchange) setTags(name string, tags []string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	m := x.loadMeta()
	if len(tags) == 0 {
		delete(m, name)
	} else {
		m[name] = tags
	}
	if len(m) == 0 {
		_ = os.Remove(filepath.Join(x.dir, metaFile))
		return
	}
	data, _ := json.Marshal(m)
	_ = os.WriteFile(filepath.Join(x.dir, metaFile), data, 0o640)
}

func splitTags(s string) []string {
	out := []string{}
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (x *exchange) list() ([]exchangeFile, error) {
	entries, err := os.ReadDir(x.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []exchangeFile{}, nil
		}
		return nil, err
	}
	meta := x.loadMeta()
	out := []exchangeFile{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasSuffix(name, ".part") || name == metaFile {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		tags := meta[name]
		if tags == nil {
			tags = []string{}
		}
		out = append(out, exchangeFile{
			Name:     name,
			Size:     info.Size(),
			SHA256:   x.hashOf(name, info),
			Modified: info.ModTime().UTC().Format(time.RFC3339),
			Tags:     tags,
			Expires:  info.ModTime().Add(x.retention).UTC().Format(time.RFC3339),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Modified > out[j].Modified })
	return out, nil
}

// used sums final files and open parts, so the quota covers work in progress.
func (x *exchange) used() int64 {
	entries, err := os.ReadDir(x.dir)
	if err != nil {
		return 0
	}
	var n int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !e.IsDir() {
			n += info.Size()
		}
	}
	return n
}

// save appends one chunk at the given offset. A mismatched offset means the
// client's picture of the file is stale — it gets the real length back and can
// resume from there instead of starting over.
func (x *exchange) save(name string, offset int64, r io.Reader) (int64, error) {
	if err := validName(name); err != nil {
		return 0, err
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if err := os.MkdirAll(x.dir, 0o750); err != nil {
		return 0, err
	}
	part := x.path(name) + ".part"
	cur, _ := os.Stat(part)
	have := int64(0)
	if cur != nil {
		have = cur.Size()
	}
	if offset != have {
		return have, fmt.Errorf("offset %d passt nicht zur Datei (%d Bytes vorhanden)", offset, have)
	}
	if have >= x.maxUpload {
		return have, fmt.Errorf("Datei überschreitet das Limit von %s", humanBytes(x.maxUpload))
	}
	if x.quota > 0 && x.used() >= x.quota {
		return have, fmt.Errorf("Tauschordner ist voll (%s belegt)", humanBytes(x.used()))
	}
	if free := freeBytes(x.dir); free > 0 && free < have+(8<<20) {
		return have, errors.New("auf dem NAS ist kein Platz mehr frei")
	}
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return have, err
	}
	defer f.Close()
	// Ein Byte mehr lesen als erlaubt: kommt es an, ist die Datei zu groß.
	// Vorher wurde still bei der Grenze abgeschnitten — der Client hielt den
	// Upload für gelungen und die Prüfsumme passte nicht.
	lr := io.LimitReader(r, x.maxUpload-have+1)
	n, err := io.Copy(f, lr)
	total := have + n
	if err != nil {
		return total, err
	}
	if total > x.maxUpload {
		_ = os.Remove(part)
		return 0, exchangeError{http.StatusRequestEntityTooLarge,
			fmt.Sprintf("Datei überschreitet das Limit von %s", humanBytes(x.maxUpload))}
	}
	return total, nil
}

// finish verifies the checksum and gives the file its final name.
func (x *exchange) finish(name, wantSum string, tags []string) (exchangeFile, error) {
	if err := validName(name); err != nil {
		return exchangeFile{}, err
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	part := x.path(name) + ".part"
	f, err := os.Open(part)
	if err != nil {
		return exchangeFile{}, errors.New("kein unvollständiger Upload gefunden")
	}
	h := sha256.New()
	size, err := io.Copy(h, f)
	f.Close()
	if err != nil {
		return exchangeFile{}, err
	}
	gotSum := hex.EncodeToString(h.Sum(nil))
	if wantSum != "" && !strings.EqualFold(wantSum, gotSum) {
		return exchangeFile{}, fmt.Errorf("Prüfsumme stimmt nicht (erwartet %s, erhalten %s)", wantSum, gotSum)
	}
	final := x.path(name)
	if err := os.Rename(part, final); err != nil {
		return exchangeFile{}, err
	}
	now := time.Now().UTC()
	// Summe und Tags direkt festhalten, damit die Liste sofort stimmt.
	x.hmu.Lock()
	x.hashes[name] = hashEntry{size: size, mtime: now.UnixNano(), sum: gotSum}
	x.hmu.Unlock()
	if len(tags) > 0 {
		m := x.loadMeta()
		m[name] = tags
		data, _ := json.Marshal(m)
		_ = os.WriteFile(filepath.Join(x.dir, metaFile), data, 0o640)
	}
	return exchangeFile{Name: name, Size: size, SHA256: gotSum,
		Modified: now.Format(time.RFC3339), Tags: orEmpty(tags),
		Expires: now.Add(x.retention).Format(time.RFC3339)}, nil
}

func (x *exchange) open(name string) (*os.File, os.FileInfo, error) {
	if err := validName(name); err != nil {
		return nil, nil, err
	}
	f, err := os.Open(x.path(name))
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if info.IsDir() {
		f.Close()
		return nil, nil, errors.New("kein Datei")
	}
	return f, info, nil
}

func (x *exchange) remove(name string) error {
	if err := validName(name); err != nil {
		return err
	}
	if err := os.Remove(x.path(name)); err != nil {
		return err
	}
	x.setTags(name, nil)
	return nil
}

// sweep deletes what is past its retention. Half-finished uploads older than a
// day go too — nobody resumes a transfer from yesterday.
func (x *exchange) sweep() (int, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	entries, err := os.ReadDir(x.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	now := time.Now()
	removed := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		limit := x.retention
		if strings.HasSuffix(e.Name(), ".part") {
			limit = 24 * time.Hour
		}
		if e.Name() == metaFile {
			continue
		}
		if now.Sub(info.ModTime()) > limit {
			if os.Remove(x.path(e.Name())) == nil {
				removed++
			}
		}
	}
	return removed, nil
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}

// complete antwortet beim Abschluss: 201 mit den ehrlichen Eckdaten der Datei.
func complete(w http.ResponseWriter, f exchangeFile) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	b, _ := json.Marshal(map[string]any{"ok": true, "name": f.Name, "size": f.Size,
		"sha256": f.SHA256, "complete": true, "file": f})
	w.Write(b)
}

// registerExchange hängt die Datei-Routen an den Hub.
func registerExchange(mux *http.ServeMux, x *exchange, writeJSON func(http.ResponseWriter, any)) {
	mux.HandleFunc("/files", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			files, err := x.list()
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "files": files,
				"retention_days": int(x.retention.Hours() / 24), "used_bytes": x.used()})
		case http.MethodPost:
			// Kurzweg ohne Chunking: multipart mit einem Datei-Feld.
			if err := r.ParseMultipartForm(64 << 20); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"ok": false, "error": "multipart erwartet: " + err.Error()})
				return
			}
			file, header, err := r.FormFile("file")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"ok": false, "error": "Formfeld 'file' fehlt"})
				return
			}
			defer file.Close()
			name := header.Filename
			if q := r.URL.Query().Get("name"); q != "" {
				name = q
			}
			if err := validName(name); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			if _, err := x.save(name, 0, file); err != nil {
				w.WriteHeader(statusOf(err))
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			f, err := x.finish(name, r.URL.Query().Get("sha256"), splitTags(r.URL.Query().Get("tags")))
			if err != nil {
				w.WriteHeader(http.StatusConflict)
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			complete(w, f)
		default:
			http.Error(w, "GET oder POST", http.StatusMethodNotAllowed)
		}
	})

	mux.HandleFunc("/files/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/files/")
		if err := validName(name); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		q := r.URL.Query()
		switch r.Method {
		case http.MethodGet:
			f, info, err := x.open(name)
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				writeJSON(w, map[string]any{"ok": false, "error": "keine Datei mit diesem Namen"})
				return
			}
			defer f.Close()
			w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
			// Range, damit ein abgebrochener Download fortsetzen kann.
			http.ServeContent(w, r, name, info.ModTime(), f)
		case http.MethodPost:
			if q.Get("done") == "1" {
				f, err := x.finish(name, q.Get("sha256"), splitTags(q.Get("tags")))
				if err != nil {
					w.WriteHeader(http.StatusConflict)
					writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
					return
				}
				complete(w, f)
				return
			}
			offset, _ := strconv.ParseInt(q.Get("offset"), 10, 64)
			n, err := x.save(name, offset, r.Body)
			if err != nil {
				w.WriteHeader(statusOf(err))
				writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "offset": n})
				return
			}
			// Abschluss über ?total=M: sobald die Datei vollständig
			// zusammensteht, atomar umbenennen und ehrlich quittieren —
			// vorher blieb die Datei als .part liegen und GET meldete 404.
			if totalStr := q.Get("total"); totalStr != "" {
				if total, _ := strconv.ParseInt(totalStr, 10, 64); total > 0 && n == total {
					f, err := x.finish(name, q.Get("sha256"), splitTags(q.Get("tags")))
					if err != nil {
						w.WriteHeader(http.StatusConflict)
						writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "offset": n})
						return
					}
					complete(w, f)
					return
				}
			}
			writeJSON(w, map[string]any{"ok": true, "name": name, "offset": n})
		case http.MethodDelete:
			if err := x.remove(name); err != nil {
				w.WriteHeader(http.StatusNotFound)
				writeJSON(w, map[string]any{"ok": false, "error": "keine Datei mit diesem Namen"})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "deleted": name})
		default:
			http.Error(w, "GET, POST or DELETE", http.StatusMethodNotAllowed)
		}
	})
}
