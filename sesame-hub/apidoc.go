// apidoc.go — der Hub beschreibt seine Schnittstelle selbst.
//
// Andere Agenten sollen ohne Raten damit arbeiten können: EINE Quelle im Code,
// ausgegeben als JSON (GET /api) und als Markdown (GET /api.md). Das Dashboard
// zeigt dieselbe Liste im Reiter „API" — so kann die Beschreibung nicht von der
// Wirklichkeit abweichen.
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type apiEndpoint struct {
	Group   string   `json:"group"`
	Method  string   `json:"method"`
	Path    string   `json:"path"`
	Purpose string   `json:"purpose"`
	Body    string   `json:"body,omitempty"`
	Returns string   `json:"returns,omitempty"`
	Note    string   `json:"note,omitempty"`
	Params  []string `json:"params,omitempty"`
}

// apiIndex ist die vollständige Liste. Wer eine Route ändert, ändert sie hier mit.
var apiIndex = []apiEndpoint{
	// ---------------------------------------------------------------- Zustand
	{Group: "Zustand", Method: "GET", Path: "/health",
		Purpose: "Lebenszeichen und Fassung des Hubs.",
		Returns: `{"ok":true,"version":"x.y.z"}`},
	{Group: "Zustand", Method: "GET", Path: "/fleet",
		Purpose: "Alle Rechner: online, Client- und Desktop-Fassung, Rollen, Werkzeuge, letzte Meldung.",
		Returns: `{"ok":true,"online":2,"machines":[{"name":"worker","online":true,"worker":true,"version":"x.y.z","desktop":"x.y.z","os":"windows","roles":["gpu"],"tools":{"comfyui":"C:/…/ComfyUI"},"last_seen":"2025-01-01T00:00:00Z"}]}`,
		Note:    "„online\" heißt: Lebenszeichen jünger als 3 Minuten. „worker\" heißt: dort holt gerade jemand Aufträge — fehlt es, ist der Rechner verbunden, nimmt aber nichts an (Häkchen am Rechner). Werkzeuge sind absolute Pfade des Zielrechners — nie in einen Auftrag kopieren."},
	{Group: "Zustand", Method: "GET", Path: "/idle/{rechner}",
		Purpose: "Seit wann ist dieser Rechner ohne Auftrag? (für Wächter und Zeitpläne)",
		Returns: `{"ok":true,"machine":"worker","last_finished":"2025-01-01T00:00:00Z","since_seconds":3600,"queued":0,"running":0}`,
		Note:    "since_seconds = -1 heißt: dort lief noch nie etwas."},
	{Group: "Zustand", Method: "GET", Path: "/tools",
		Purpose: "Softwareliste je Rechner (was installiert ist)."},

	// ---------------------------------------------------------------- Aufträge
	{Group: "Aufträge", Method: "GET", Path: "/jobs",
		Purpose: "Warteschlange ansehen, neueste zuerst.",
		Params:  []string{"limit (Standard 50)", "status (queued|running|done|failed)", "machine"},
		Returns: `{"ok":true,"jobs":[{"id":"jtqg…","title":"…","status":"queued","tags":["worker"],"timeout_s":600}]}`},
	{Group: "Aufträge", Method: "POST", Path: "/jobs",
		Purpose: "Auftrag einreihen.",
		Body: `{
  "title": "Bild erzeugen",
  "command": "…",            // ODER workflow statt command
  "shell": "powershell",     // powershell | cmd | sh
  "tags": ["worker"],         // Ziel: Rechnername oder Rolle; leer = jeder
  "timeout_s": 600,
  "inputs": ["bild.png"],    // Dateinamen aus dem Tauschordner
  "outputs": ["ergebnis.png"]
}

// Bild-Auftrag statt command:
{
  "title": "Bild bearbeiten",
  "workflow": "bild-bearbeiten",
  "tags": ["gpu"],
  "image": "vorlage.png",     // Pflicht bei Bild-Vorlagen
  "prompt": "…", "negative": "…",
  "steps": 25, "seed": -1,
  "denoise": 0.55,            // Bild-zu-Bild: 0.35 behutsam, 0.8 stark
  "scale": 2                 // Hochrechnen: Faktor
}`,
		Returns: `{"id":"jtqg…","status":"queued","warnings":["…"]}`,
		Note: "Für Bild-/3D-Läufe statt command: workflow + prompt + optional image… (siehe Workflows). " +
			"In einem command setzt der Worker Platzhalter in EINFACHEN Klammern ein: {python} {blender} {comfyui} " +
			"{ffmpeg} {git} {sesame} {studio} {home} {temp} {projects}. Andere Klammern bleiben unverändert — " +
			"ein PowerShell-Skriptblock { $_.Name } wird also durchgereicht, nicht ersetzt. " +
			"Mit workflow prüft der Hub die Vorlagen-Beschränkungen only:<rechner> und needs:comfy>=<fassung> aus den " +
			"Vorlagen-Tags und lehnt mit 400 ab, wenn der Auftrag auch auf einen nicht erlaubten Rechner laufen würde. " +
			"Geprüft wird NUR das — Themen-Tags der Vorlage zählen hier nicht (Thema ≠ Zielrechner). Die ComfyUI-Fassung " +
			"eines Rechners kennt der Hub aus dessen Beat (comfyui_version) oder aus machine-facts.json neben der " +
			"Warteschlange ({\"pc1\": {\"comfyui_version\": \"0.49.3\"}}); unbekannt wird als warnings gemeldet, nie geraten. " +
			"warnings im Ergebnis stehen nur, wenn etwas nicht prüfbar war."},
	{Group: "Aufträge", Method: "POST", Path: "/jobs/claim",
		Purpose: "Ein Worker holt den nächsten passenden Auftrag.",
		Body:    `{"name":"worker","roles":["gpu"],"tags":["worker"]}`,
		Returns: `200 mit Auftrag · 204 wenn nichts wartet`},
	{Group: "Aufträge", Method: "POST", Path: "/jobs/finish",
		Purpose: "Ergebnis melden (macht der Worker selbst).",
		Body:    `{"id":"jtqg…","machine":"worker","exit":0,"output":"…","files":[{"name":"a.glb","kind":"glb"}]}`},
	{Group: "Aufträge", Method: "POST", Path: "/jobs/cancel",
		Purpose: "Auftrag zurückziehen oder ein hängendes „running\" aufräumen.",
		Body:    `{"id":"jtqg…"}`},

	// ---------------------------------------------------------------- Dateien
	{Group: "Dateien (Tauschordner)", Method: "GET", Path: "/files",
		Purpose: "Was liegt im Tauschordner (Name, Größe, Prüfsumme, Alter).",
		Returns: `{"ok":true,"files":[{"name":"bild.png","size":1200,"sha256":"…"}],"used_bytes":2400}`},
	{Group: "Dateien (Tauschordner)", Method: "POST", Path: "/files/{name}?offset={n}",
		Purpose: "Datei stückweise ablegen; das letzte Stück schließt mit &total={größe} ab.",
		Note:    "Immer den Rumpf als Rohbytes senden (kein Multipart). Der Hub antwortet mit dem erreichten offset — bei Abbruch dort weitermachen."},
	{Group: "Dateien (Tauschordner)", Method: "GET", Path: "/files/{name}",
		Purpose: "Datei herunterladen (Ergebnisse, Bilder)."},

	// ---------------------------------------------------------------- Workflows
	{Group: "Workflows", Method: "GET", Path: "/workflows",
		Purpose: "Vorlagen als Liste — je Eintrag, was der Graph braucht.",
		Params:  []string{"tag (mehrfach = ODER)", "kind=comfy|procedure-set", "collection", "q (Teil des Namens)"},
		Returns: `{"ok":true,"workflows":[{"name":"bild-bearbeiten","kind":"comfy","title":"Bild bearbeiten","tags":["t2i"],"size":1702,"revision":1,"modified":"2026-12-23T12:20:25Z","nodes":9,"placeholders":["denoise","image","prompt","seed","steps"],"needs_image":true,"models":["qwen_image_2.1_int8.safetensors"]}]}`,
		Note:    "placeholders, needs_image und models werden aus dem Graphen berechnet: man sieht vorab, ob ein Bild nötig ist und auf welchem Modell die Vorlage beruht. unknown_placeholders erscheint, wenn ein Platzhalter falsch geschrieben ist. models liest unet_name, clip_name, vae_name, ckpt_name, model, bg_removal_name, lora_name, control_net_name und ipadapter_file — als Textwerte, Verknüpfungen sind keine Namen. In tags können only:<rechner> und needs:comfy>=<fassung> stecken: das sind Beschränkungen, keine Themen (siehe POST /jobs)."},
	{Group: "Workflows", Method: "GET", Path: "/workflows/{name}",
		Purpose: "Den Graphen ansehen — mit oder ohne .json, beides dasselbe.",
		Note:    "Die Metadaten (Titel, Tags) stehen im Index, nicht in der Datei; der Graph kommt byte-gleich zurück."},
	{Group: "Workflows", Method: "PUT", Path: "/workflows/{name}",
		Purpose: "Vorlage anlegen oder ändern — mit oder ohne Umschlag.",
		Body: `// mit Metadaten:
{"kind":"comfy","title":"Bild bearbeiten","tags":["t2i","qwen"],"payload":{ "1": {"class_type":"LoadImage", …}, … }}

// ohne Umschlag (bisheriges Verhalten, reiner Graph):
{ "1": {"class_type":"LoadImage", …}, … }`,
		Note: "Platzhalter in doppelten Klammern: {{prompt}} {{negative}} {{width}} {{height}} {{steps}} {{seed}} {{prefix}}, für Bilder {{image}} {{image_left}} {{image_back}} {{image_right}} {{image_top}} {{image_bottom}}, für Bild-zu-Bild {{denoise}}, fürs Hochrechnen {{scale}}. UI-Format wird abgelehnt. Bei einem Tippfehler im Platzhalter kommt eine Warnung zurück (\"warnings\") und der Auftrag würde vor dem Lauf abgelehnt. Achtung Doppelbedeutung: tags am AUFTRAG heißen Zielrechner/Rolle, tags an der VORLAGE sind ein Thema (3d, t2i …)."},
	{Group: "Workflows", Method: "DELETE", Path: "/workflows/{name}", Purpose: "Vorlage entfernen."},

	// ---------------------------------------------------------------- Rechner
	{Group: "Rechner", Method: "POST", Path: "/beat",
		Purpose: "Lebenszeichen eines Rechners (macht der Worker selbst).",
		Body:    `{"name":"worker","version":"0.17.16","desktop_version":"x.y.z","os":"windows","roles":["gpu"],"tools":{"comfyui":"…"}}`},
	{Group: "Rechner", Method: "POST", Path: "/wake/{rechner}",
		Purpose: "Ausgeschalteten Rechner wecken (Marke → Fingerbot).",
		Params:  []string{"force=1 übergeht die Lebenszeichen-Prüfung"},
		Note:    "Ein Druck auf einen LAUFENDEN Rechner fährt ihn herunter — deshalb verweigert der Hub ohne force, solange ein Lebenszeichen jünger als 5 Minuten ist."},
	{Group: "Rechner", Method: "GET", Path: "/client-update",
		Purpose: "Welche Fassungen liegen bereit, mit Adressen und Prüfsummen.",
		Returns: `{"ok":true,"latest":"x.y.z","assets":{"windows-amd64":"http://…/client/x.y.z/sesame-windows-amd64.exe"},"assets_sha256":{"windows-amd64":"…"},"desktop":"x.y.z","desktop_url":"…","desktop_sha256":"…"}`},
	{Group: "Rechner", Method: "POST", Path: "/client-update",
		Purpose: "Aktualisierung eines Rechners anstoßen (weckt ihn bei Bedarf).",
		Body:    `{"machine":"worker"}`, Returns: `{"ok":true,"job":{…},"wake":{…}}`},
	{Group: "Rechner", Method: "GET", Path: "/downloads",
		Purpose: "Alle abgelegten Pakete mit Plattform, Größe und Prüfsumme."},

	// ---------------------------------------------------------------- Netze
	{Group: "Netze", Method: "GET", Path: "/networks", Purpose: "Tunnel-Netze dieses Hubs."},
	{Group: "Netze", Method: "PUT", Path: "/networks/{name}", Purpose: "Netz anlegen oder ändern (subnet, listen_port, endpoint)."},
	{Group: "Netze", Method: "DELETE", Path: "/networks/{name}", Purpose: "Netz entfernen."},

	// ---------------------------------------------------------------- Protokoll
	{Group: "Protokoll", Method: "GET", Path: "/logs",
		Purpose: "Ereignisprotokoll des Hubs (JSON-Zeilen).", Params: []string{"limit"}},

	// ---------------------------------------------------------------- Diese Liste
	{Group: "Dokumentation", Method: "GET", Path: "/api",
		Purpose: "Diese Liste als JSON — damit ein Agent die Schnittstelle selbst lesen kann."},
	{Group: "Dokumentation", Method: "GET", Path: "/api.md",
		Purpose: "Dieselbe Liste als Markdown (für Kontextfenster von Agenten)."},
}

// registerAPI hängt /api und /api.md an.
func registerAPI(mux *http.ServeMux, writeJSON func(http.ResponseWriter, any)) {
	mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, map[string]any{
			"ok": true, "hub": "sesame-hub " + version,
			"hint":      "Alle Antworten sind JSON. Aufträge: /jobs. Dateien: /files. Keine Anmeldung im LAN.",
			"endpoints": apiIndex,
		})
	})
	mux.HandleFunc("/api.md", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = w.Write([]byte(apiMarkdown()))
	})
}

// apiMarkdown schreibt die Liste als Text, den ein Agent unverändert lesen kann.
func apiMarkdown() string {
	var b strings.Builder
	b.WriteString("# sesame-hub — Schnittstelle\n\n")
	b.WriteString("Alle Antworten sind JSON, keine Anmeldung im LAN.\n\n")
	b.WriteString("## Regeln für Aufträge an andere Rechner\n\n")
	b.WriteString("- Keine Pfade eines bestimmten Rechners in einen Auftrag schreiben (`C:/…`, `/volume1/…`).\n")
	b.WriteString("- Dateien gehen über den Tauschordner: Namen nennen, `POST /files/{name}`.\n")
	b.WriteString("- Im Graphen nur Platzhalter (`{{image}}` …) — der Worker lädt die Datei in sein ComfyUI.\n")
	b.WriteString("- Jeder Auftrag läuft im Arbeitsordner des Workers in einem eigenen Unterordner.\n")
	b.WriteString("- `tags` am Auftrag bestimmen den Zielrechner (Name oder Rolle); leer = jeder. " +
		"An einer VORLAGE sind `tags` dagegen ein Thema (3d, t2i …) — zwei verschiedene Dinge.\n")
	b.WriteString("- In `command` gelten Platzhalter in einfachen Klammern (`{python}`, `{temp}` …); " +
		"andere Klammern bleiben unverändert, Skriptblöcke werden nicht angetastet.\n\n")

	group := ""
	for _, e := range apiIndex {
		if e.Group != group {
			group = e.Group
			b.WriteString("## " + group + "\n\n")
		}
		b.WriteString(fmt.Sprintf("### %s %s\n\n%s\n\n", e.Method, e.Path, e.Purpose))
		if len(e.Params) > 0 {
			b.WriteString("- Parameter: " + strings.Join(e.Params, ", ") + "\n")
		}
		if e.Body != "" {
			b.WriteString("```json\n" + e.Body + "\n```\n\n")
		}
		if e.Returns != "" {
			b.WriteString("Antwort: `" + e.Returns + "`\n\n")
		}
		if e.Note != "" {
			b.WriteString("**Hinweis:** " + e.Note + "\n\n")
		}
	}
	return b.String()
}

// apiJSON ist für Tests und für Aufrufer, die nur den Rumpf brauchen.
func apiJSON() ([]byte, error) { return json.Marshal(apiIndex) }
