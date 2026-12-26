package main

// Die Software-Liste als Teil des Hubs: was ein Client erkennen und installieren
// kann, steht an einer Stelle und laesst sich im Dashboard pflegen. Der Client
// liest sie bei jedem Werkzeug-Scan (GET /tools) und faellt auf seine
// eingebauten Regeln zurueck, wenn der Hub nicht antwortet.

import (
	"encoding/json"
	"io"
	"net/http"
)

func registerTools(mux *http.ServeMux, store *toolStore, writeJSON func(http.ResponseWriter, any)) {
	mux.HandleFunc("/tools", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, map[string]any{"ok": true, "tools": store.list()})
		case http.MethodPut, http.MethodPost:
			if r.URL.Query().Get("reset") == "1" {
				if err := store.reset(); err != nil {
					writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
					return
				}
				writeJSON(w, map[string]any{"ok": true, "tools": store.list()})
				return
			}
			body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			var in struct {
				Tools []toolSpec `json:"tools"`
			}
			if err := json.Unmarshal(body, &in); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": "kein JSON: " + err.Error()})
				return
			}
			if err := store.replace(in.Tools); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "count": len(in.Tools)})
		default:
			http.Error(w, "GET oder PUT", http.StatusMethodNotAllowed)
		}
	})
}
