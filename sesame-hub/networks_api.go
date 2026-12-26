// networks_api.go — Tunnel-Netze ueber HTTP verwalten.
//
// Dieselben Helfer wie die CLI (Fleet.create/update/remove), damit Oberflaeche
// und Kommandozeile nicht auseinanderlaufen. Die Datei bleibt die Wahrheit:
// jede Anfrage liest sie frisch, ein zweiter Leser sieht Aenderungen sofort.
package main

import (
	"encoding/json"
	"net/http"
	"strings"
)

func registerNetworks(mux *http.ServeMux, cfgPath *string) {
	writeErr := func(w http.ResponseWriter, code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": msg})
	}

	mux.HandleFunc("/networks", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			f, err := loadFleet(*cfgPath)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			out := make([]map[string]any, 0, len(f.Networks))
			for i := range f.Networks {
				out = append(out, f.Networks[i].summary())
			}
			writeJSON(w, map[string]any{"networks": out, "count": len(out)})

		case http.MethodPost:
			var spec struct {
				Name       string `json:"name"`
				Kind       string `json:"kind"`
				Subnet     string `json:"subnet"`
				Endpoint   string `json:"endpoint"`
				HubAddress string `json:"hub_address"`
				Port       int    `json:"port"`
			}
			if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
				writeErr(w, http.StatusBadRequest, "ungueltiges JSON: "+err.Error())
				return
			}
			f, err := loadFleet(*cfgPath)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			n, err := f.create(networkSpec{Name: spec.Name, Kind: spec.Kind, Subnet: spec.Subnet,
				Endpoint: spec.Endpoint, HubAddress: spec.HubAddress, Port: spec.Port})
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			if err := saveFleet(*cfgPath, f); err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(n.summary())

		default:
			writeErr(w, http.StatusMethodNotAllowed, "GET oder POST")
		}
	})

	// /networks/<name> — aendern und entfernen. Ein Portwechsel ist der
	// Normalfall: er zieht den Endpunkt nach und nennt die Router-Freigabe.
	mux.HandleFunc("/networks/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/networks/")
		name = strings.Trim(name, "/")
		if name == "" {
			writeErr(w, http.StatusBadRequest, "Netzname fehlt")
			return
		}
		switch r.Method {
		case http.MethodGet:
			f, err := loadFleet(*cfgPath)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			n, err := f.net(name)
			if err != nil {
				writeErr(w, http.StatusNotFound, err.Error())
				return
			}
			out := n.summary()
			peers := make([]map[string]any, 0, len(n.Peers))
			for _, p := range n.Peers {
				peers = append(peers, map[string]any{"name": p.Name, "address": p.Address,
					"role": p.Role, "revoked": p.Revoked})
			}
			out["peers_detail"] = peers
			writeJSON(w, out)

		case http.MethodPut, http.MethodPatch:
			var spec struct {
				Kind       string `json:"kind"`
				Subnet     string `json:"subnet"`
				Endpoint   string `json:"endpoint"`
				HubAddress string `json:"hub_address"`
				Port       int    `json:"port"`
			}
			if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
				writeErr(w, http.StatusBadRequest, "ungueltiges JSON: "+err.Error())
				return
			}
			f, err := loadFleet(*cfgPath)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			n, changes, err := f.update(name, networkSpec{Kind: spec.Kind, Subnet: spec.Subnet,
				Endpoint: spec.Endpoint, HubAddress: spec.HubAddress, Port: spec.Port})
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			if len(changes) > 0 {
				if err := saveFleet(*cfgPath, f); err != nil {
					writeErr(w, http.StatusInternalServerError, err.Error())
					return
				}
			}
			out := n.summary()
			out["changed"] = changes
			writeJSON(w, out)

		case http.MethodDelete:
			force := r.URL.Query().Get("force") == "1" || r.URL.Query().Get("force") == "true"
			f, err := loadFleet(*cfgPath)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			if err := f.remove(name, force); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			if err := saveFleet(*cfgPath, f); err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			writeJSON(w, map[string]any{"removed": name, "networks": f.names()})

		default:
			writeErr(w, http.StatusMethodNotAllowed, "GET, PUT oder DELETE")
		}
	})
}
