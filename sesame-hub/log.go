package main

// Protokoll: was im Hub und an den Clients passiert, mit Zeitstempel pro
// Eintrag. Bewusst eine flache JSONL-Datei neben der Warteschlange — ein
// Neustart darf nichts verlieren, und wer die Datei liest, braucht kein
// Werkzeug. Clients melden ihre Zeilen mit POST /logs; der Zeitstempel kommt
// vom Hub, damit alle Einträge auf derselben Uhr laufen.

import (
	"bufio"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type logEntry struct {
	TS     string `json:"ts"` // RFC3339, UTC
	Source string `json:"source"`
	Text   string `json:"text"`
}

const (
	logKeep    = 2000 // so viele Eintraege bleiben im Speicher und in der Datei
	logDefault = 200  // Standardfenster fuer GET /logs
	logMaxText = 500
)

type logStore struct {
	mu      sync.Mutex
	path    string
	entries []logEntry
}

func openLog(path string) *logStore {
	s := &logStore{path: path}
	if path == "" {
		return s
	}
	f, err := os.Open(path)
	if err != nil {
		return s
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e logEntry
		if json.Unmarshal([]byte(line), &e) == nil {
			s.entries = append(s.entries, e)
		}
	}
	f.Close()
	if len(s.entries) > logKeep {
		s.entries = s.entries[len(s.entries)-logKeep:]
		s.saveLocked() // Datei wieder auf die gehaltene Menge kuerzen
	}
	return s
}

// saveLocked schreibt die gehaltenen Eintraege neu; nur beim Kuerzen noetig,
// im Betrieb wird einzelnen angehaengt (add).
func (s *logStore) saveLocked() {
	if s.path == "" {
		return
	}
	var b strings.Builder
	for _, e := range s.entries {
		line, err := json.Marshal(e)
		if err != nil {
			continue
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	_ = os.MkdirAll(filepath.Dir(s.path), 0o700)
	_ = os.WriteFile(s.path, []byte(b.String()), 0o600)
}

func (s *logStore) add(source, text string) logEntry {
	source = strings.TrimSpace(source)
	if source == "" {
		source = "hub"
	}
	if len(source) > 40 {
		source = source[:40]
	}
	text = strings.TrimSpace(text)
	if len(text) > logMaxText {
		text = text[:logMaxText] + " …"
	}
	e := logEntry{TS: time.Now().UTC().Format(time.RFC3339), Source: source, Text: text}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, e)
	if len(s.entries) > logKeep {
		s.entries = s.entries[len(s.entries)-logKeep:]
		s.saveLocked()
		return e
	}
	if s.path != "" && text != "" {
		if line, err := json.Marshal(e); err == nil {
			_ = os.MkdirAll(filepath.Dir(s.path), 0o700)
			if f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				_, _ = f.Write(append(line, '\n'))
				f.Close()
			}
		}
	}
	return e
}

// last liefert die neuesten Eintraege, neuester zuerst.
func (s *logStore) last(n int) []logEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n <= 0 || n > logKeep {
		n = logDefault
	}
	if n > len(s.entries) {
		n = len(s.entries)
	}
	out := make([]logEntry, n)
	for i := 0; i < n; i++ {
		out[i] = s.entries[len(s.entries)-1-i]
	}
	return out
}

// registerLog haengt die Protokoll-Routen an den Hub:
//   GET  /logs?n=200   -> {"ok":true,"logs":[{ts,source,text},…]}  (neueste zuerst)
//   POST /logs {"source":"pc1","text":"…"}  -> schreibt einen Eintrag (Zeit vom Hub)
func registerLog(mux *http.ServeMux, l *logStore, writeJSON func(http.ResponseWriter, any)) {
	mux.HandleFunc("/logs", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			n, _ := strconv.Atoi(r.URL.Query().Get("n"))
			writeJSON(w, map[string]any{"ok": true, "count": len(l.last(n)), "logs": l.last(n)})
		case http.MethodPost:
			var req struct {
				Source string `json:"source"`
				Text   string `json:"text"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": "invalid json: " + err.Error()})
				return
			}
			if strings.TrimSpace(req.Text) == "" {
				writeJSON(w, map[string]any{"ok": false, "error": "text required"})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "entry": l.add(req.Source, req.Text)})
		default:
			http.Error(w, "GET or POST", http.StatusMethodNotAllowed)
		}
	})
}
