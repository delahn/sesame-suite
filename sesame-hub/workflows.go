package main

// Workflows liegen im Hub, nicht auf dem Client: die Anweisungen entstehen im
// Chat auf dem NAS, also muessen sie dort auch abgelegt und aktualisiert werden.
// Der Worker holt die Vorlage beim Auftrag ab und rendert sie lokal.
//
// Seit 0.8.14 tragen Workflows einen Typ (kind): comfy bleibt der Graph-Typ fuer
// den Worker, script / recipe / procedure-set / dataset sind Text- und
// Rezept-Ablagen (Mocap-Ketten, Kalibrierung, Auswertungen).
//
// Zwei Formen koennen gespeichert werden:
//   - Dokument: {"kind": ..., "name": ..., "title": ..., "payload": ...} — neu.
//   - Alt-Graph: der nackte ComfyUI-API-Graph ohne Umhuellung — weiter akzeptiert
//     und bytegenau so abgelegt ("foto bleibt unveraendert").
//
// GET /workflows/<name>.json liefert fuer kind=comfy IMMER den nackten Graphen —
// der Worker (sesame/workflows.go: runHubWorkflow) holt genau das und rendert es,
// jede Umhuellung wuerde dort scheitern. Das vollstaendige Dokument liegt unter
// GET /workflows/<name>/doc.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var workflowNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// workflowKinds sind die erlaubten Typen. comfy = ComfyUI-Graph, alles andere
// freier Inhalt (Skripte als Text, Rezepte als Markdown).
var workflowKinds = []string{"comfy", "script", "recipe", "procedure-set", "dataset"}

// maxPayloadFile ist die Grenze fuer Dateien, die als Text im payload liegen.
// Groesseres gehoert nach POST /workflows/<name>/files/<datei>.
const maxPayloadFile = 1 << 20

type workflowFile struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// workflowMeta ist eine Zeile der Liste. Nodes ist bei Nicht-Graphen null
// (Spec 4.2: keine irrefuehrende Knotenzahl) — Clients, die bisher eine Zahl
// gelesen haben, bekommen bei comfy weiter eine Zahl.
type workflowMeta struct {
	Name       string   `json:"name"`
	Kind       string   `json:"kind"`
	Title      string   `json:"title"`
	Tags       []string `json:"tags"`
	Collection string   `json:"collection,omitempty"`
	Size       int64    `json:"size"`
	Revision   int      `json:"revision"`
	Modified   string   `json:"modified"`
	Nodes      *int     `json:"nodes"`
	// Aus dem Graphen abgeleitet (siehe graphfacts.go) — damit man beim
	// Speichern sieht, was die Vorlage braucht, statt es beim Lauf zu merken.
	Placeholders []string `json:"placeholders,omitempty"`
	NeedsImage   bool     `json:"needs_image,omitempty"`
	Models       []string `json:"models,omitempty"`
	UnknownPlace []string `json:"unknown_placeholders,omitempty"`
}

// workflowDoc ist das gespeichende Objekt. Payload bleibt als rohe JSON-Speicher
// (RawMessage), damit der Graph bytegenau erhalten bleibt — "Inhalt unveraendert"
// gilt auch fuer das Leerzeichen-Layout.
type workflowDoc struct {
	Kind        string          `json:"kind"`
	Version     int             `json:"version"`
	Name        string          `json:"name"`
	Title       string          `json:"title"`
	Description string          `json:"description,omitempty"`
	Tags        []string        `json:"tags"`
	Collection  string          `json:"collection,omitempty"`
	Created     string          `json:"created"`
	Modified    string          `json:"modified"`
	Revision    int             `json:"revision"`
	Files       []workflowFile  `json:"files"`
	Payload     json.RawMessage `json:"payload"`
}

// workflowStore haelt die Vorlagen in einem Ordner neben der Warteschlange.
// Ablage: <name>.json (Objekt), <name>.revisions/<n>.json (alte Staende),
// <name>.files/<datei> (Anhaenge).
type workflowStore struct{ dir string }

func (s *workflowStore) path(name string) string { return filepath.Join(s.dir, name+".json") }
func (s *workflowStore) revDir(name string) string {
	return filepath.Join(s.dir, name+".revisions")
}
func (s *workflowStore) fileDir(name string) string { return filepath.Join(s.dir, name+".files") }

func (s *workflowStore) read(name string) ([]byte, error) {
	return os.ReadFile(s.path(name))
}

// parseStored zerlegt eine gespeicherte Datei: Alt-Graph (roh) oder Dokument.
func parseStored(data []byte) (doc *workflowDoc, raw bool) {
	var probe map[string]json.RawMessage
	if json.Unmarshal(data, &probe) != nil {
		return nil, true
	}
	if _, ok := probe["kind"]; !ok {
		return nil, true
	}
	var d workflowDoc
	if json.Unmarshal(data, &d) != nil || d.Kind == "" {
		return nil, true
	}
	if d.Tags == nil {
		d.Tags = []string{}
	}
	if d.Files == nil {
		d.Files = []workflowFile{}
	}
	return &d, false
}

// nodeCount liefert die Knotenzahl eines Graphen oder nil, wenn payload keiner ist.
func nodeCount(payload json.RawMessage) *int {
	var graph map[string]json.RawMessage
	if len(payload) == 0 || json.Unmarshal(payload, &graph) != nil {
		return nil
	}
	for _, v := range graph {
		var node map[string]json.RawMessage
		if json.Unmarshal(v, &node) != nil {
			return nil
		}
		if _, ok := node["class_type"]; !ok {
			return nil
		}
	}
	n := len(graph)
	return &n
}

// validateGraph prueft das API-Format: jeder Knoten braucht class_type.
func validateGraph(payload []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(payload, &m); err != nil {
		return errWorkflow("kein JSON: " + err.Error())
	}
	if len(m) == 0 {
		return errWorkflow("Workflow ist leer")
	}
	for _, v := range m {
		var node map[string]json.RawMessage
		if json.Unmarshal(v, &node) != nil {
			return errWorkflow("Knoten ohne class_type — das ist nicht das API-Format")
		}
		if _, ok := node["class_type"]; !ok {
			return errWorkflow("Knoten ohne class_type — das ist nicht das API-Format")
		}
	}
	return nil
}

// embeddedFiles sammelt Dateien, die als Text im payload liegen
// (Schluessel = Dateiname, Wert = Inhalt) und prueft die 1-MB-Grenze.
func embeddedFiles(payload json.RawMessage) (map[string]string, error) {
	var m map[string]json.RawMessage
	if len(payload) == 0 || json.Unmarshal(payload, &m) != nil {
		return nil, nil
	}
	out := map[string]string{}
	for k, v := range m {
		var s string
		if json.Unmarshal(v, &s) == nil {
			if len(s) > maxPayloadFile {
				return nil, errWorkflow("Datei " + k + " im payload ist groesser als 1 MB — " +
					"grosse Dateien gehoeren nach POST /workflows/<name>/files/" + k)
			}
			out[k] = s
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// fillFiles fuehrt die files-Liste mit der Wirklichkeit zusammen: eingebettete
// payload-Dateien werden neu berechnet (Groesse, Prüfsumme), Anhaenge auf Platte
// ebenso — was der Absender an Groesse/Summe schrieb, ist nie die Quelle.
func (s *workflowStore) fillFiles(name string, d *workflowDoc, embedded map[string]string) {
	seen := map[string]bool{}
	out := []workflowFile{}
	for fname, content := range embedded {
		out = append(out, workflowFile{Name: fname, Size: int64(len(content)), SHA256: sha256Hex([]byte(content))})
		seen[fname] = true
	}
	for _, f := range d.Files {
		if seen[f.Name] {
			continue
		}
		seen[f.Name] = true
		if data, err := os.ReadFile(filepath.Join(s.fileDir(name), f.Name)); err == nil {
			out = append(out, workflowFile{Name: f.Name, Size: int64(len(data)), SHA256: sha256Hex(data)})
			continue
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	d.Files = out
}

// archive legt den bisherigen Stand unter <name>.revisions/<n>.json ab.
// Alt-Graphen bleiben rohe Bytes, Dokumente ebenso — bytegenau wiederholbar.
func (s *workflowStore) archive(name string, data []byte, rev int) {
	if rev < 1 {
		rev = 1
	}
	if err := os.MkdirAll(s.revDir(name), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(s.revDir(name), strconv.Itoa(rev)+".json"), data, 0o644)
}

// currentRevision zaehlt die alten Staende plus den auf Platte liegenden.
func (s *workflowStore) currentRevision(name string, data []byte) int {
	doc, raw := parseStored(data)
	rev := 1
	if !raw && doc.Revision > 0 {
		rev = doc.Revision
	} else if entries, err := os.ReadDir(s.revDir(name)); err == nil {
		rev = len(entries) + 1
	}
	return rev
}

// saveValidated prueft und speichert. body wird bei Alt-Graphen bytegenau
// abgelegt; Dokumente werden mit gesetzten Zeitstempeln/Revision geschrieben.
// Liefert die gespeicherte Fassung (fuer die Antwort) und den Typ.
func (s *workflowStore) saveValidated(name string, body []byte) (*workflowDoc, string, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		return nil, "", errWorkflow("kein JSON: " + err.Error())
	}
	if _, ok := probe["nodes"]; ok {
		return nil, "", errWorkflow("das ist das UI-Format (nodes/links) — in ComfyUI 'Save (API Format)' benutzen")
	}

	now := time.Now().UTC().Format(time.RFC3339)
	kindRaw, hasKind := probe["kind"]

	// Alt-Graph: kein kind, aber jeder Knoten ein API-Knoten -> bytegenau
	// uebernehmen (Bestandsschutz fuer foto).
	if !hasKind {
		if err := validateGraph(body); err != nil {
			return nil, "", errWorkflow("Pflichtfeld kind fehlt (erlaubt: " + strings.Join(workflowKinds, ", ") +
				") — oder ein ComfyUI-API-Graph ohne Umhuellung")
		}
		if strings.HasSuffix(name, ".files") || strings.HasSuffix(name, ".revisions") {
			return nil, "", errWorkflow("Name endet auf .files/.revisions")
		}
		old, err := s.read(name)
		rev := 1
		if err == nil {
			rev = s.currentRevision(name, old) + 1
			s.archive(name, old, rev-1)
		}
		if err := os.MkdirAll(s.dir, 0o755); err != nil {
			return nil, "", err
		}
		if err := os.WriteFile(s.path(name), body, 0o644); err != nil {
			return nil, "", err
		}
		return &workflowDoc{Kind: "comfy", Version: 1, Name: name, Title: "",
			Tags: []string{}, Created: now, Modified: now, Revision: rev,
			Files: []workflowFile{}, Payload: json.RawMessage(body)}, "comfy", nil
	}

	var kindStr string
	if err := json.Unmarshal(kindRaw, &kindStr); err != nil {
		return nil, "", errWorkflow("kind muss ein Text sein")
	}
	kindStr = strings.TrimSpace(kindStr)
	known := false
	for _, k := range workflowKinds {
		if k == kindStr {
			known = true
		}
	}
	if !known {
		return nil, "", errWorkflow("unbekannter kind '" + kindStr + "' (erlaubt: " + strings.Join(workflowKinds, ", ") + ")")
	}

	var doc workflowDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, "", errWorkflow("Dokument unvollstaendig: " + err.Error())
	}
	if len(doc.Payload) == 0 {
		return nil, "", errWorkflow("Pflichtfeld payload fehlt")
	}
	if kindStr != "comfy" {
		// Lockeres Schema (Spec 3): name, kind, title, payload vorhanden.
		missing := []string{}
		if strings.TrimSpace(doc.Name) == "" {
			missing = append(missing, "name")
		}
		if strings.TrimSpace(doc.Title) == "" {
			missing = append(missing, "title")
		}
		if len(missing) > 0 {
			return nil, "", errWorkflow("Pflichtfeld " + strings.Join(missing, " und ") + " fehlt")
		}
	} else {
		if err := validateGraph(doc.Payload); err != nil {
			return nil, "", err
		}
		if strings.TrimSpace(doc.Title) == "" {
			doc.Title = doc.Name
		}
	}
	if strings.HasSuffix(name, ".files") || strings.HasSuffix(name, ".revisions") {
		return nil, "", errWorkflow("Name endet auf .files/.revisions")
	}

	embedded, err := embeddedFiles(doc.Payload)
	if err != nil {
		return nil, "", err
	}
	doc.Kind = kindStr
	doc.Version = 1
	doc.Name = name // der Pfad gibt den Namen vor
	doc.Tags = orEmpty(doc.Tags)
	old, errRead := s.read(name)
	rev := 1
	if errRead == nil {
		rev = s.currentRevision(name, old) + 1
		s.archive(name, old, rev-1)
		if od, oraw := parseStored(old); !oraw && od.Created != "" {
			doc.Created = od.Created
		}
	}
	if doc.Created == "" {
		doc.Created = now
	}
	doc.Modified = now
	doc.Revision = rev
	s.fillFiles(name, &doc, embedded)

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, "", err
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, "", err
	}
	if err := os.WriteFile(s.path(name), out, 0o644); err != nil {
		return nil, "", err
	}
	return &doc, kindStr, nil
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// metaOf baut die Listenzeile fuer eine gespeicherte Datei.
func (s *workflowStore) metaOf(name string, data []byte, info os.FileInfo) workflowMeta {
	m := workflowMeta{Name: name, Kind: "comfy", Title: "", Tags: []string{},
		Size: info.Size(), Revision: 1, Modified: info.ModTime().UTC().Format(time.RFC3339)}
	if doc, raw := parseStored(data); !raw {
		m.Kind = doc.Kind
		m.Title = doc.Title
		m.Tags = orEmpty(doc.Tags)
		m.Collection = doc.Collection
		m.Revision = doc.Revision
		if m.Revision < 1 {
			m.Revision = 1
		}
		if doc.Modified != "" {
			m.Modified = doc.Modified
		}
		if doc.Kind == "comfy" {
			m.Nodes = nodeCount(doc.Payload)
			facts := readGraphFacts(doc.Payload)
			m.Placeholders, m.NeedsImage = facts.Placeholders, facts.NeedsImage
			m.Models, m.UnknownPlace = facts.Models, facts.Unknown
		}
	} else {
		m.Nodes = nodeCount(data)
		m.Revision = s.currentRevision(name, data)
		facts := readGraphFacts(data)
		m.Placeholders, m.NeedsImage = facts.Placeholders, facts.NeedsImage
		m.Models, m.UnknownPlace = facts.Models, facts.Unknown
	}
	return m
}

func (s *workflowStore) list(kind, tag, collection, q string) []workflowMeta {
	out := []workflowMeta{}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return out
	}
	q = strings.ToLower(strings.TrimSpace(q))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".json")
		full := filepath.Join(s.dir, e.Name())
		info, err := e.Info()
		if err != nil {
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		m := s.metaOf(name, data, info)
		if kind != "" && m.Kind != kind {
			continue
		}
		if collection != "" && m.Collection != collection {
			continue
		}
		if tag != "" {
			hit := false
			for _, t := range m.Tags {
				if strings.EqualFold(t, tag) {
					hit = true
				}
			}
			if !hit {
				continue
			}
		}
		if q != "" {
			hay := strings.ToLower(m.Name + " " + m.Title + " " + strings.Join(m.Tags, " ") + " " + m.Collection)
			if doc, raw := parseStored(data); !raw {
				hay += " " + strings.ToLower(doc.Description)
			}
			if !strings.Contains(hay, q) {
				continue
			}
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// serveValue wendet die Ausgabe-Regel an: comfy (und Alt-Graphen) geben den
// nackten Graphen (Worker-Vertrag!), andere Typen das vollstaendige Objekt.
func serveValue(w http.ResponseWriter, data []byte) {
	if doc, raw := parseStored(data); !raw && doc.Kind == "comfy" {
		w.Header().Set("Content-Type", "application/json")
		w.Write(doc.Payload)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// wrapDoc liefert das vollstaendige Objekt auch fuer Alt-Graphen (als comfy
// umhuellt) — die Form, in der das Dokument immer gleich aussieht.
func wrapDoc(data []byte) []byte {
	if doc, raw := parseStored(data); !raw {
		out, _ := json.MarshalIndent(doc, "", "  ")
		return out
	}
	doc := workflowDoc{Kind: "comfy", Version: 1, Title: "", Tags: []string{},
		Files: []workflowFile{}, Created: "", Modified: "", Revision: 1,
		Payload: json.RawMessage(data)}
	out, _ := json.MarshalIndent(doc, "", "  ")
	return out
}

type workflowError string

func (e workflowError) Error() string { return string(e) }

func errWorkflow(msg string) error { return workflowError(msg) }

func registerWorkflows(mux *http.ServeMux, store *workflowStore, writeJSON func(http.ResponseWriter, any)) {
	mux.HandleFunc("/workflows", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "GET only — anlegen mit PUT /workflows/<name>", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		writeJSON(w, map[string]any{"ok": true, "dir": store.dir,
			"workflows": store.list(q.Get("kind"), q.Get("tag"), q.Get("collection"), q.Get("q"))})
	})

	mux.HandleFunc("/workflows/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/workflows/"), "/")
		parts := strings.Split(rest, "/")
		name := strings.TrimSuffix(parts[0], ".json")
		if !workflowNameRE.MatchString(name) {
			writeJSON(w, map[string]any{"ok": false, "error": "ungueltiger Name (erlaubt: Buchstaben, Ziffern, . _ -)"})
			return
		}

		// Unterrouten: /doc, /revisions, /revisions/<n>, /files/<datei>
		if len(parts) > 1 {
			switch parts[1] {
			case "doc":
				data, err := store.read(name)
				if err != nil {
					http.Error(w, "kein Workflow "+name, http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Write(wrapDoc(data))
				return
			case "revisions":
				store.handleRevisions(w, r, name, parts[2:], writeJSON)
				return
			case "files":
				store.handleFiles(w, r, name, parts[2:], writeJSON)
				return
			default:
				http.Error(w, "unbekannter Unterpfad", http.StatusNotFound)
				return
			}
		}

		switch r.Method {
		case http.MethodGet:
			data, err := store.read(name)
			if err != nil {
				http.Error(w, "kein Workflow "+name, http.StatusNotFound)
				return
			}
			serveValue(w, data)
		case http.MethodPut, http.MethodPost:
			body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
			if err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			doc, kind, err := store.saveValidated(name, body)
			if err != nil {
				w.WriteHeader(http.StatusUnprocessableEntity)
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			resp := map[string]any{"ok": true, "name": name, "kind": kind,
				"revision": doc.Revision, "path": store.path(name)}
			// Warnung schon beim Speichern — sonst fällt ein Tippfehler im
			// Platzhalter erst beim Auftrag auf.
			if facts := readGraphFacts(doc.Payload); len(facts.Unknown) > 0 {
				resp["warnings"] = []string{warningText(facts.Unknown)}
			}
			writeJSON(w, resp)
		case http.MethodDelete:
			_ = os.RemoveAll(store.revDir(name))
			_ = os.RemoveAll(store.fileDir(name))
			if err := os.Remove(store.path(name)); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "deleted": name})
		default:
			http.Error(w, "GET, PUT oder DELETE", http.StatusMethodNotAllowed)
		}
	})
}

// handleRevisions: GET /workflows/<name>/revisions (Liste) und
// GET /workflows/<name>/revisions/<n> (ein alter Stand, vollstaendiges Objekt).
func (s *workflowStore) handleRevisions(w http.ResponseWriter, r *http.Request,
	name string, rest []string, writeJSON func(http.ResponseWriter, any)) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	entries, err := os.ReadDir(s.revDir(name))
	if err != nil {
		writeJSON(w, map[string]any{"ok": true, "name": name, "revisions": []any{}})
		return
	}
	if len(rest) == 0 {
		out := []map[string]any{}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			n, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json"))
			if err != nil {
				continue
			}
			info, _ := e.Info()
			mm := map[string]any{"revision": n}
			if info != nil {
				mm["size"] = info.Size()
				mm["modified"] = info.ModTime().UTC().Format(time.RFC3339)
			}
			out = append(out, mm)
		}
		sort.Slice(out, func(i, j int) bool {
			return out[i]["revision"].(int) > out[j]["revision"].(int)
		})
		writeJSON(w, map[string]any{"ok": true, "name": name, "revisions": out})
		return
	}
	n, err := strconv.Atoi(rest[0])
	if err != nil {
		http.Error(w, "Revision muss eine Zahl sein", http.StatusBadRequest)
		return
	}
	data, err := os.ReadFile(filepath.Join(s.revDir(name), strconv.Itoa(n)+".json"))
	if err != nil {
		http.Error(w, "keine Revision "+strconv.Itoa(n), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(wrapDoc(data))
}

// handleFiles: Anhaenge eines Workflows.
// GET  /workflows/<name>/files/<datei>   — Bytes
// POST /workflows/<name>/files/<datei>   — multipart-Upload (kein Chunking)
// DELETE /workflows/<name>/files/<datei> — entfernen
func (s *workflowStore) handleFiles(w http.ResponseWriter, r *http.Request,
	name string, rest []string, writeJSON func(http.ResponseWriter, any)) {
	if len(rest) == 0 {
		// Uebersicht der Anhaenge
		data, err := s.read(name)
		if err != nil {
			http.Error(w, "kein Workflow "+name, http.StatusNotFound)
			return
		}
		if doc, raw := parseStored(data); !raw {
			writeJSON(w, map[string]any{"ok": true, "name": name, "files": doc.Files})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "name": name, "files": []any{}})
		return
	}
	fname := rest[0]
	if err := validName(fname); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	target := filepath.Join(s.fileDir(name), fname)

	switch r.Method {
	case http.MethodGet:
		// Zuerst eingebettete payload-Datei, dann Anhang auf Platte.
		if data, err := s.read(name); err == nil {
			if doc, raw := parseStored(data); !raw {
				var payload map[string]json.RawMessage
				if json.Unmarshal(doc.Payload, &payload) == nil {
					if v, ok := payload[fname]; ok {
						var content string
						if json.Unmarshal(v, &content) == nil {
							w.Header().Set("Content-Type", "application/octet-stream")
							w.Header().Set("Content-Disposition", `attachment; filename="`+fname+`"`)
							w.Write([]byte(content))
							return
						}
					}
				}
			}
		}
		f, err := os.Open(target)
		if err != nil {
			http.Error(w, "keine Datei "+fname, http.StatusNotFound)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			http.Error(w, "keine Datei "+fname, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="`+fname+`"`)
		http.ServeContent(w, r, fname, info.ModTime(), f)
	case http.MethodPost:
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"ok": false, "error": "multipart erwartet: " + err.Error()})
			return
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"ok": false, "error": "Formfeld 'file' fehlt"})
			return
		}
		defer file.Close()
		body, err := io.ReadAll(io.LimitReader(file, 256<<20))
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := os.MkdirAll(s.fileDir(name), 0o755); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := os.WriteFile(target, body, 0o644); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		// Dokument aktualisieren (files-Liste + modified + Revision).
		data, err := s.read(name)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "kein Workflow " + name})
			return
		}
		doc := &workflowDoc{Kind: "comfy", Version: 1, Name: name, Title: name,
			Tags: []string{}, Files: []workflowFile{}, Payload: json.RawMessage(data)}
		if d, raw := parseStored(data); !raw {
			doc = d
			doc.Payload = d.Payload
		}
		rev := s.currentRevision(name, data)
		s.archive(name, data, rev)
		doc.Name = name
		doc.Revision = rev + 1
		doc.Modified = time.Now().UTC().Format(time.RFC3339)
		if doc.Created == "" {
			doc.Created = doc.Modified
		}
		doc.Tags = orEmpty(doc.Tags)
		// Datei in files[] einsortieren (Neuberechnung der Summe).
		found := false
		for i := range doc.Files {
			if doc.Files[i].Name == fname {
				doc.Files[i] = workflowFile{Name: fname, Size: int64(len(body)), SHA256: sha256Hex(body)}
				found = true
			}
		}
		if !found {
			doc.Files = append(doc.Files, workflowFile{Name: fname, Size: int64(len(body)), SHA256: sha256Hex(body)})
		}
		sort.Slice(doc.Files, func(i, j int) bool { return doc.Files[i].Name < doc.Files[j].Name })
		out, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := os.WriteFile(s.path(name), out, 0o644); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "name": name, "file": fname,
			"size": len(body), "sha256": sha256Hex(body), "revision": doc.Revision})
	case http.MethodDelete:
		if err := os.Remove(target); err != nil {
			http.Error(w, "keine Datei "+fname, http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "deleted": fname})
	default:
		http.Error(w, "GET, POST oder DELETE", http.StatusMethodNotAllowed)
	}
}
