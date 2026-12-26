// sesame-mcp — der Hub als MCP-Schnittstelle für Agenten.
//
// Warum es das gibt: ein Agent, der curl-Zeilen zusammensetzt, vertut sich an
// Quoting, Adressen und Feldnamen. Hier gibt es für jede Aufgabe genau EIN
// Werkzeug mit benannten Feldern — weniger Freiheitsgrade, weniger Fehler.
//
// Der Server redet JSON-RPC 2.0 über stdio (MCP, zeilenweise JSON). Er ist
// bewusst dünn: jede Werkzeugausführung ist ein HTTP-Aufruf an den Hub. Die
// Schnittstelle selbst beschreibt der Hub (GET /api, /api.md) — hier steht
// keine zweite Wahrheit.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const protocolVersion = "2024-11-05"

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callResult struct {
	Content []content `json:"content"`
	IsError bool      `json:"isError,omitempty"`
}

var hubBase string

func main() {
	hub := flag.String("hub", "", "Hub-Adresse, z. B. http://hub:8080 (sonst SESAME_HUB)")
	showTools := flag.Bool("tools", false, "nur die Werkzeugliste ausgeben (zum Prüfen)")
	flag.Parse()

	hubBase = strings.TrimRight(strings.TrimSpace(*hub), "/")
	if hubBase == "" {
		hubBase = strings.TrimRight(strings.TrimSpace(os.Getenv("SESAME_HUB")), "/")
	}
	if hubBase == "" {
		hubBase = "http://hub:8080"
	}
	if *showTools {
		for _, t := range tools() {
			fmt.Println(t.Name, "—", t.Description)
		}
		return
	}

	in := bufio.NewReader(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()

	for {
		line, err := in.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if resp := handle(bytes.TrimSpace(line)); resp != nil {
				raw, _ := json.Marshal(resp)
				out.Write(raw)
				out.WriteByte('\n')
				out.Flush()
			}
		}
		if err != nil {
			return // stdin zu: der Client hat uns beendet
		}
	}
}

// handle verarbeitet eine Anfrage. nil heißt: keine Antwort nötig (Notification).
func handle(raw []byte) *rpcResponse {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return &rpcResponse{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "kein gültiges JSON"}}
	}
	reply := func(result any) *rpcResponse {
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result}
	}

	switch req.Method {
	case "initialize":
		return reply(map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "sesame-hub", "version": "1.0"},
			"instructions": "Werkzeuge für den sesame-Hub. Ziele (Rechner) immer aus fleet lesen, " +
				"Dateien als Namen über files_put/files_get, Bilder über workflow-Aufträge. " +
				"Die vollständige Schnittstelle: Werkzeug api_docs.",
		})
	case "notifications/initialized", "notifications/cancelled":
		return nil
	case "ping":
		return reply(map[string]any{})
	case "tools/list":
		return reply(map[string]any{"tools": tools()})
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return &rpcResponse{JSONRPC: "2.0", ID: req.ID,
				Error: &rpcError{Code: -32602, Message: "Argumente unlesbar"}}
		}
		res := run(p.Name, p.Arguments)
		return reply(res)
	default:
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID,
			Error: &rpcError{Code: -32601, Message: "unbekannte Methode: " + req.Method}}
	}
}

// ---------------------------------------------------------------- Werkzeuge

func tools() []tool {
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	num := func(desc string) map[string]any { return map[string]any{"type": "number", "description": desc} }
	obj := func(props map[string]any, need ...string) map[string]any {
		s := map[string]any{"type": "object", "properties": props}
		if len(need) > 0 {
			s["required"] = need
		}
		return s
	}
	strList := func(desc string) map[string]any {
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
	}

	return []tool{
		{Name: "fleet", Description: "Alle Rechner: online, ob dort ein Worker Aufträge holt (worker), " +
			"Client- und Desktop-Fassung, Rollen, Werkzeuge. Zuerst aufrufen, wenn ein Ziel gebraucht wird.",
			InputSchema: obj(map[string]any{})},
		{Name: "job_submit", Description: "Auftrag einreihen. Entweder command (Rohbefehl der Shell) " +
			"oder workflow (Vorlage aus dem Hub, z. B. foto, bild-bearbeiten, bild-hochrechnen).",
			InputSchema: obj(map[string]any{
				"title":     str("Kurze Beschreibung, erscheint in der Liste"),
				"command":   str("Auszuführender Befehl (statt workflow)"),
				"workflow":  str("Name der Vorlage im Hub (statt command)"),
				"shell":     str("powershell (Standard), cmd oder sh"),
				"tags":      strList("Ziel: Rechnername oder Rolle, z. B. [\"worker\"]. Leer = jeder"),
				"prompt":    str("Bildbeschreibung (englisch) für Vorlagen"),
				"negative":  str("Was nicht ins Bild soll"),
				"image":     str("Dateiname im Tauschordner (Pflicht bei bildbasierten Vorlagen)"),
				"steps":     num("Rechenschritte (Standard 25)"),
				"seed":      num("-1 = zufällig, sonst fester Wert"),
				"denoise":   num("Bild-zu-Bild: 0.35 behutsam, 0.5 deutet um, 0.8 stark"),
				"scale":     num("Hochrechnen: Faktor, 2 = doppelt"),
				"inputs":    strList("Dateinamen, die vor dem Lauf in den Arbeitsordner geholt werden"),
				"outputs":   strList("Dateinamen, die danach in den Tauschordner gelegt werden"),
				"timeout_s": num("Zeitlimit in Sekunden"),
			}, "title")},
		{Name: "job_status", Description: "Aufträge ansehen: mit id einen einzelnen, sonst die neuesten.",
			InputSchema: obj(map[string]any{
				"id":      str("Auftrags-ID"),
				"limit":   num("Wie viele Einträge (Standard 10)"),
				"status":  str("queued, running, done, failed oder canceled"),
				"machine": str("nur Aufträge dieses Rechners"),
			})},
		{Name: "job_cancel", Description: "Auftrag zurückziehen oder ein hängendes running aufräumen.",
			InputSchema: obj(map[string]any{"id": str("Auftrags-ID")}, "id")},
		{Name: "files_list", Description: "Was liegt im Tauschordner (Name, Größe, Prüfsumme).",
			InputSchema: obj(map[string]any{})},
		{Name: "files_put", Description: "Datei in den Tauschordner legen (stückweise, für Bilder und Modelle).",
			InputSchema: obj(map[string]any{
				"path": str("Ort der Datei in diesem Container"),
				"name": str("Name im Tauschordner (Standard: Dateiname)"),
			}, "path")},
		{Name: "files_get", Description: "Datei aus dem Tauschordner holen.",
			InputSchema: obj(map[string]any{
				"name": str("Name im Tauschordner"),
				"path": str("Zielort in diesem Container"),
			}, "name", "path")},
		{Name: "workflows_list", Description: "Vorlagen im Hub auflisten.", InputSchema: obj(map[string]any{})},
		{Name: "workflows_get", Description: "Eine Vorlage ansehen (Graph mit Platzhaltern).",
			InputSchema: obj(map[string]any{"name": str("Vorlagenname")}, "name")},
		{Name: "idle", Description: "Seit wann ist dieser Rechner ohne Auftrag (für Zeitpläne).",
			InputSchema: obj(map[string]any{"machine": str("Rechnername aus fleet")}, "machine")},
		{Name: "machine_update", Description: "Kern und Desktop eines Rechners über den Hub aktualisieren.",
			InputSchema: obj(map[string]any{"machine": str("Rechnername aus fleet")}, "machine")},
		{Name: "machine_wake", Description: "Ausgeschalteten Rechner wecken. Achtung: ein Druck auf einen " +
			"laufenden Rechner schaltet ihn aus — der Hub verweigert das ohne force.",
			InputSchema: obj(map[string]any{
				"machine": str("Rechnername aus fleet"),
				"force":   map[string]any{"type": "boolean", "description": "auch bei frischem Lebenszeichen"},
			}, "machine")},
		{Name: "api_docs", Description: "Die vollständige Schnittstelle des Hubs als Markdown.",
			InputSchema: obj(map[string]any{})},
	}
}

func run(name string, a map[string]any) callResult {
	s, err := execute(name, a)
	if err != nil {
		return callResult{Content: []content{{Type: "text", Text: "Fehler: " + err.Error()}}, IsError: true}
	}
	return callResult{Content: []content{{Type: "text", Text: s}}}
}

func str(a map[string]any, key string) string {
	v, _ := a[key].(string)
	return strings.TrimSpace(v)
}

func num(a map[string]any, key string) (float64, bool) {
	switch v := a[key].(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	}
	return 0, false
}

func strs(a map[string]any, key string) []string {
	raw, ok := a[key].([]any)
	if !ok {
		return nil
	}
	out := []string{}
	for _, v := range raw {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func execute(name string, a map[string]any) (string, error) {
	switch name {
	case "fleet":
		return httpJSON("GET", "/fleet", nil)
	case "api_docs":
		return httpText("/api.md")
	case "files_list":
		return httpJSON("GET", "/files", nil)
	case "workflows_list":
		return httpJSON("GET", "/workflows", nil)
	case "workflows_get":
		if str(a, "name") == "" {
			return "", errors.New("name fehlt")
		}
		return httpJSON("GET", "/workflows/"+url.PathEscape(str(a, "name"))+".json", nil)

	case "job_status":
		if id := str(a, "id"); id != "" {
			return jobByID(id)
		}
		q := url.Values{}
		if n, ok := num(a, "limit"); ok {
			q.Set("limit", fmt.Sprintf("%d", int(n)))
		}
		if s := str(a, "status"); s != "" {
			q.Set("status", s)
		}
		if s := str(a, "machine"); s != "" {
			q.Set("machine", s)
		}
		if len(q) == 0 {
			q.Set("limit", "10")
		}
		return httpJSON("GET", "/jobs?"+q.Encode(), nil)

	case "job_cancel":
		id := str(a, "id")
		if id == "" {
			return "", errors.New("id fehlt")
		}
		return httpJSON("POST", "/jobs/cancel", map[string]any{"id": id})

	case "idle":
		m := str(a, "machine")
		if m == "" {
			return "", errors.New("machine fehlt")
		}
		return httpJSON("GET", "/idle/"+url.PathEscape(m), nil)

	case "machine_update":
		m := str(a, "machine")
		if m == "" {
			return "", errors.New("machine fehlt")
		}
		return httpJSON("POST", "/client-update", map[string]any{"machine": m})

	case "machine_wake":
		m := str(a, "machine")
		if m == "" {
			return "", errors.New("machine fehlt")
		}
		p := "/wake/" + url.PathEscape(m)
		if f, ok := a["force"].(bool); ok && f {
			p += "?force=1"
		}
		return httpJSON("POST", p, map[string]any{})

	case "files_put":
		src := str(a, "path")
		if src == "" {
			return "", errors.New("path fehlt")
		}
		name := str(a, "name")
		if name == "" {
			name = filepath.Base(src)
		}
		return upload(src, name)

	case "files_get":
		return download(str(a, "name"), str(a, "path"))

	case "job_submit":
		body := map[string]any{}
		for _, k := range []string{"title", "command", "workflow", "shell", "prompt", "negative", "image"} {
			if v := str(a, k); v != "" {
				body[k] = v
			}
		}
		for _, k := range []string{"tags", "inputs", "outputs"} {
			if v := strs(a, k); len(v) > 0 {
				body[k] = v
			}
		}
		for _, k := range []string{"steps", "seed", "denoise", "scale", "timeout_s"} {
			if v, ok := num(a, k); ok {
				if k == "seed" {
					body[k] = int64(v)
				} else if k == "steps" || k == "timeout_s" {
					body[k] = int(v)
				} else {
					body[k] = v
				}
			}
		}
		if _, ok := body["title"]; !ok {
			return "", errors.New("title fehlt")
		}
		if _, ok := body["command"]; !ok {
			if _, ok2 := body["workflow"]; !ok2 {
				return "", errors.New("entweder command oder workflow angeben")
			}
		}
		return httpJSON("POST", "/jobs", body)
	}
	return "", fmt.Errorf("unbekanntes Werkzeug: %s", name)
}

// jobByID sucht einen Auftrag in der Liste. Der Hub hat keinen Einzelabruf,
// deshalb wird die Liste geholt und gefiltert — mit klarer Meldung, wenn die
// ID dort nicht vorkommt (statt still den neuesten Auftrag zu zeigen).
func jobByID(id string) (string, error) {
	raw, err := httpJSON("GET", "/jobs?limit=500", nil)
	if err != nil {
		return "", err
	}
	var list struct {
		Jobs []map[string]any `json:"jobs"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return "", err
	}
	for _, j := range list.Jobs {
		if fmt.Sprint(j["id"]) == id {
			out, _ := json.MarshalIndent(j, "", "  ")
			return string(out), nil
		}
	}
	return "", fmt.Errorf("kein Auftrag mit der ID %s in den letzten 500", id)
}

// ---------------------------------------------------------------- HTTP

var client = &http.Client{Timeout: 60 * time.Second}

func httpDo(method, p string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, hubBase+p, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Hub %s nicht erreichbar: %v", hubBase, err)
	}
	return resp, nil
}

func httpJSON(method, p string, payload any) (string, error) {
	var body io.Reader
	if payload != nil {
		raw, _ := json.Marshal(payload)
		body = bytes.NewReader(raw)
	}
	resp, err := httpDo(method, p, body)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("Hub antwortete %d: %s", resp.StatusCode, shorten(string(raw)))
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, raw, "", "  ") == nil {
		return pretty.String(), nil
	}
	return string(raw), nil
}

func httpText(p string) (string, error) {
	resp, err := httpDo("GET", p, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("Hub antwortete %d", resp.StatusCode)
	}
	return string(raw), nil
}

func shorten(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

// upload legt eine Datei stückweise ab (4 MiB), wie die API es verlangt.
func upload(src, name string) (string, error) {
	f, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	total := fi.Size()
	if total == 0 {
		resp, err := httpDo("POST", fmt.Sprintf("/files/%s?offset=0&total=0", url.PathEscape(name)), bytes.NewReader(nil))
		if err != nil {
			return "", err
		}
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			return "", fmt.Errorf("Hub antwortete %d für eine leere Datei", resp.StatusCode)
		}
		return fmt.Sprintf("abgelegt: %s (0 Bytes)", name), nil
	}
	const chunk = 4 << 20
	buf := make([]byte, chunk)
	var offset int64
	for {
		n, err := io.ReadFull(f, buf)
		if n > 0 {
			end := offset + int64(n)
			p := fmt.Sprintf("/files/%s?offset=%d", url.PathEscape(name), offset)
			if end >= total {
				p += fmt.Sprintf("&total=%d", total)
			}
			resp, err2 := httpDo("POST", p, bytes.NewReader(buf[:n]))
			if err2 != nil {
				return "", err2
			}
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode >= 400 {
				return "", fmt.Errorf("Hub antwortete %d bei Byte %d: %s", resp.StatusCode, offset, shorten(string(body)))
			}
			offset = end
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	// leerer Datei-Rest: auch dann abschließen
	return fmt.Sprintf("abgelegt: %s (%d Bytes)", name, offset), nil
}

func download(name, dst string) (string, error) {
	if name == "" {
		return "", errors.New("name fehlt")
	}
	if dst == "" {
		dst = filepath.Join("/tmp", path.Base(name))
	}
	resp, err := httpDo("GET", "/files/"+url.PathEscape(name), nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("Hub antwortete %d für %s", resp.StatusCode, name)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	f, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	defer f.Close()
	n, err := io.Copy(f, resp.Body)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("geholt: %s → %s (%d Bytes)", name, dst, n), nil
}
