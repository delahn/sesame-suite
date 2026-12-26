// idle_api.go — „seit wann ist dieser Rechner untätig?"
//
// Ein Nebenprozess auf dem Worker (sesame idle-watch) braucht genau eine
// Auskunft, um seine Uhr zu stellen: wann lief dort der letzte Auftrag, und
// wartet gerade etwas. Ohne diese Abfrage müsste der Wächter die ganze
// Auftragsliste ziehen und selbst sortieren.
package main

import (
	"net/http"
	"strings"
	"time"
)

// idleSummary sagt, wann dieser Rechner zuletzt gearbeitet hat und ob gerade
// etwas wartet. since_seconds = -1 heißt: noch nie etwas gelaufen.
func idleSummary(store *jobStore, name string) map[string]any {
	lastFinished := ""
	queued, running := 0, 0
	for _, j := range store.all(200) {
		switch j.Status {
		case jobStatusQueued:
			// Ein wartender Auftrag hat noch keinen Rechner — er nennt sein Ziel
			// in den Tags. Ohne Tags kann ihn jeder holen, also auch dieser.
			if len(j.Tags) == 0 || hasTag(j.Tags, name) {
				queued++
			}
		case jobStatusRunning:
			if strings.EqualFold(j.Machine, name) {
				running++
			}
		default:
			// done|failed|canceled zählen als "gearbeitet"
			if strings.EqualFold(j.Machine, name) && j.Finished > lastFinished {
				lastFinished = j.Finished
			}
		}
	}

	since := -1
	if lastFinished != "" {
		if t, err := time.Parse(time.RFC3339, lastFinished); err == nil {
			since = int(time.Since(t).Seconds())
			if since < 0 {
				since = 0
			}
		}
	}
	return map[string]any{
		"ok": true, "machine": name,
		"last_finished": lastFinished,
		"since_seconds": since,
		"queued":        queued,
		"running":       running,
		"checked_at":    time.Now().UTC().Format(time.RFC3339),
	}
}

// hasTag prüft eine Zielkennzeichnung ohne Rücksicht auf Groß-/Kleinschreibung.
func hasTag(tags []string, name string) bool {
	for _, t := range tags {
		if strings.EqualFold(strings.TrimSpace(t), name) {
			return true
		}
	}
	return false
}

func registerIdle(mux *http.ServeMux, store *jobStore, writeJSON func(http.ResponseWriter, any)) {
	mux.HandleFunc("/idle/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/idle/"), "/")
		if name == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "Rechnername fehlt"})
			return
		}

		writeJSON(w, idleSummary(store, name))
	})
}
