package main

// ComfyUI-Workflows: Vorlagen mit Platzhaltern, die der Rechner verwaltet und der
// Hub im Heartbeat mitliest. Ein Auftrag nennt dann nur noch den Namen, z. B.
//   workflow run --name foto --prompt "rote Tasse" --out tasse.png
// Der Client rendert die Vorlage, schickt sie an ComfyUI und holt das Bild ab -
// damit braucht der Agent auf dem NAS weder Pfade noch Windows-Quoting.

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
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

const workflowPlaceholders = "prompt, negative, width, height, steps, seed, cfg, prefix"

// workflowsDir liegt beim Benutzer, nicht im Programmordner: Vorlagen gehoeren
// zum Rechner und ueberleben ein Update der exe.
func workflowsDir() string {
	if v := strings.TrimSpace(os.Getenv("SESAME_WORKFLOWS")); v != "" {
		return v
	}
	if runtime := os.Getenv("APPDATA"); runtime != "" {
		return filepath.Join(runtime, "sesame", "workflows")
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "sesame", "workflows")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "sesame", "workflows")
}

type workflowInfo struct {
	Name    string `json:"name"`
	File    string `json:"file"`
	Size    int64  `json:"size"`
	Nodes   int    `json:"nodes"`
	ModTime string `json:"modified,omitempty"`
	Valid   bool   `json:"valid"`
	Problem string `json:"problem,omitempty"`
}

func listWorkflows() []workflowInfo {
	dir := workflowsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []workflowInfo{}
	}
	out := []workflowInfo{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
			continue
		}
		full := filepath.Join(dir, e.Name())
		w := workflowInfo{Name: strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())), File: full}
		if fi, err := e.Info(); err == nil {
			w.Size, w.ModTime = fi.Size(), fi.ModTime().Format(time.RFC3339)
		}
		if data, err := os.ReadFile(full); err == nil {
			var graph map[string]struct {
				ClassType string `json:"class_type"`
			}
			if err := json.Unmarshal(data, &graph); err != nil {
				w.Problem = "kein JSON: " + err.Error()
			} else if len(graph) == 0 {
				w.Problem = "leer"
			} else if _, ok := graph["nodes"]; ok {
				// UI-Format (nodes/links) kann /prompt nicht lesen.
				w.Problem = "UI-Format (nodes/links) - bitte API-Format exportieren"
			} else {
				w.Valid = true
				w.Nodes = len(graph)
			}
		}
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// seedWorkflows legt eine funktionierende Text-zu-Bild-Vorlage an, damit ein
// frischer Rechner sofort etwas kann, ohne dass jemand JSON schreiben muss.
func seedWorkflows() ([]string, error) {
	dir := workflowsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	written := []string{}
	templates := map[string]string{
		"qwen-t2i.json": `{
  "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "qwen_image_2.1_int8_convrot.safetensors", "weight_dtype": "default"}},
  "2": {"class_type": "CLIPLoader", "inputs": {"clip_name": "qwen3vl_8b_int8_convrot.safetensors", "type": "qwen_image"}},
  "3": {"class_type": "VAELoader", "inputs": {"vae_name": "qwen_image_2.1_vae_bf16.safetensors"}},
  "4": {"class_type": "TextEncodeQwenImage21", "inputs": {"clip": ["2", 0], "prompt": "{{prompt}}", "negative_prompt": "{{negative}}", "resolution": 1024}},
  "5": {"class_type": "EmptyLatentImage", "inputs": {"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
  "6": {"class_type": "KSampler", "inputs": {"model": ["1", 0], "positive": ["4", 0], "negative": ["4", 1], "latent_image": ["5", 0], "seed": "{{seed}}", "steps": "{{steps}}", "cfg": 1.0, "sampler_name": "euler", "scheduler": "simple", "denoise": 1.0}},
  "7": {"class_type": "VAEDecode", "inputs": {"samples": ["6", 0], "vae": ["3", 0]}},
  "8": {"class_type": "SaveImage", "inputs": {"images": ["7", 0], "filename_prefix": "{{prefix}}"}}
}
`,
	}
	for name, body := range templates {
		p := filepath.Join(dir, name)
		if fileExists(p) {
			continue
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			return written, err
		}
		written = append(written, p)
	}
	readme := filepath.Join(dir, "README.txt")
	if !fileExists(readme) {
		os.WriteFile(readme, []byte(`Workflow-Vorlagen fuer ComfyUI (API-Format, nicht UI-Format).

Platzhalter, die beim Start ersetzt werden:
  {{prompt}} {{negative}} {{width}} {{height}} {{steps}} {{seed}} {{cfg}} {{prefix}}

Import: Im Export-Dialog von ComfyUI "API" waehlen (Save (API Format)),
sonst entsteht eine Datei mit "nodes"/"links", die /prompt nicht versteht.

Eine Vorlage pro Einsatz: foto.json, produkt.json, 3d-vorlage.json ...
Der Auftrag nennt nur den Namen: workflow run --name foto --prompt "..." --out bild.png
`), 0o644)
	}
	return written, nil
}

// renderWorkflow ersetzt Platzhalter rekursiv. Steht ein Platzhalter allein in
// einem String und ist der Wert eine Zahl, wird daraus eine JSON-Zahl - KSampler
// lehnt "steps": "25" ab.
func renderWorkflow(graph any, values map[string]string) any {
	switch v := graph.(type) {
	case map[string]any:
		for k, val := range v {
			v[k] = renderWorkflow(val, values)
		}
		return v
	case []any:
		for i, val := range v {
			v[i] = renderWorkflow(val, values)
		}
		return v
	case string:
		if strings.HasPrefix(v, "{{") && strings.HasSuffix(v, "}}") && strings.Count(v, "{{") == 1 {
			key := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(v, "{{"), "}}"))
			if raw, ok := values[key]; ok {
				if n, err := strconv.ParseFloat(raw, 64); err == nil && !strings.ContainsAny(raw, "abcdefghijklmnopqrstuvwxyz") {
					return n
				}
				return raw
			}
			return ""
		}
		out := v
		for k, raw := range values {
			out = strings.ReplaceAll(out, "{{"+k+"}}", raw)
		}
		return out
	}
	return graph
}

func cmdWorkflows(args []string) int {
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
	}
	fs := flag.NewFlagSet("workflows", flag.ExitOnError)
	file := fs.String("file", "", "Workflow-Datei (JSON, API-Format)")
	name := fs.String("name", "", "Name der Vorlage")
	rest := []string{}
	if len(args) > 1 {
		rest = args[1:]
	}
	_ = fs.Parse(rest)

	switch sub {
	case "list":
		out, _ := json.MarshalIndent(map[string]any{"ok": true, "dir": workflowsDir(), "workflows": listWorkflows()}, "", "  ")
		fmt.Println(string(out))
		return 0
	case "dir":
		fmt.Println(workflowsDir())
		return 0
	case "seed":
		written, err := seedWorkflows()
		if err != nil {
			fmt.Fprintln(os.Stderr, "FEHLER:", err)
			return 1
		}
		out, _ := json.MarshalIndent(map[string]any{"ok": true, "dir": workflowsDir(), "written": written}, "", "  ")
		fmt.Println(string(out))
		return 0
	case "import":
		if *file == "" {
			fmt.Fprintln(os.Stderr, "usage: sesame workflows import --file <workflow.json> [--name <name>]")
			return 2
		}
		data, err := os.ReadFile(*file)
		if err != nil {
			fmt.Fprintln(os.Stderr, "FEHLER:", err)
			return 1
		}
		var graph map[string]any
		if err := json.Unmarshal(data, &graph); err != nil {
			fmt.Fprintln(os.Stderr, "FEHLER: kein JSON:", err)
			return 1
		}
		if _, ok := graph["nodes"]; ok {
			fmt.Fprintln(os.Stderr, "FEHLER: das ist das UI-Format (nodes/links). In ComfyUI 'Save (API Format)' benutzen.")
			return 1
		}
		if err := os.MkdirAll(workflowsDir(), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, "FEHLER:", err)
			return 1
		}
		target := *name
		if target == "" {
			target = strings.TrimSuffix(filepath.Base(*file), filepath.Ext(*file))
		}
		dst := filepath.Join(workflowsDir(), target+".json")
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "FEHLER:", err)
			return 1
		}
		out, _ := json.MarshalIndent(map[string]any{"ok": true, "file": dst, "name": target}, "", "  ")
		fmt.Println(string(out))
		return 0
	case "remove":
		if *name == "" {
			fmt.Fprintln(os.Stderr, "usage: sesame workflows remove --name <name>")
			return 2
		}
		p := filepath.Join(workflowsDir(), *name+".json")
		if err := os.Remove(p); err != nil {
			fmt.Fprintln(os.Stderr, "FEHLER:", err)
			return 1
		}
		fmt.Println(`{"ok": true}`)
		return 0
	}
	fmt.Fprintln(os.Stderr, "usage: sesame workflows [list|dir|seed|import --file F|remove --name N]")
	return 2
}

type workflowRunResult struct {
	OK       bool    `json:"ok"`
	File     string  `json:"file,omitempty"`
	Size     int64   `json:"size_bytes,omitempty"`
	Seed     int64   `json:"seed"`
	Width    int     `json:"width"`
	Height   int     `json:"height"`
	Steps    int     `json:"steps"`
	Elapsed  float64 `json:"elapsed_s"`
	PromptID string  `json:"prompt_id,omitempty"`
	Error    string  `json:"error,omitempty"`
}

func cmdWorkflowRun(args []string) int {
	fs := flag.NewFlagSet("workflow run", flag.ExitOnError)
	name := fs.String("name", "", "Vorlagenname (ohne .json)")
	url := fs.String("url", defaultComfyURL(), "ComfyUI-Adresse")
	prompt := fs.String("prompt", "", "Bildbeschreibung (englisch funktioniert am besten)")
	negative := fs.String("negative", "blurry, low quality, watermark, text", "Negativ-Prompt")
	width := fs.Int("w", 1024, "Breite")
	height := fs.Int("h", 1024, "Hoehe")
	steps := fs.Int("steps", 25, "Schritte")
	seed := fs.Int64("seed", -1, "Seed (-1 = zufaellig)")
	out := fs.String("out", "", "Zieldatei (.png)")
	timeout := fs.Int("timeout", 1800, "Zeitlimit in Sekunden")
	_ = fs.Parse(args)
	if *name == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "usage: sesame workflow run --name <vorlage> --prompt \"...\" --out bild.png [--w 1024 --h 1024 --steps 25 --seed N --url URL]")
		return 2
	}
	res := runWorkflow(*name, *url, *prompt, *negative, *width, *height, *steps, *seed, *out, *timeout)
	b, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(b))
	if res.OK {
		return 0
	}
	return 1
}

// runHubWorkflow holt die Vorlage aus dem Hub und rendert sie hier. Der
// Unterschied zu runWorkflow ist nur die Herkunft der Vorlage: der Chat auf dem
// NAS schreibt sie, dieser Rechner rechnet sie.
func runHubWorkflow(hub string, j jobView, dir string) (int, string, string, string) {
	name := j.Workflow
	if !workflowNameValidRE.MatchString(name) {
		return 1, "", "ungueltiger Workflow-Name: " + name, ""
	}
	resp, err := http.Get(strings.TrimRight(hub, "/") + "/workflows/" + name + ".json")
	if err != nil {
		return 1, "", "Workflow " + name + " nicht ladbar: " + err.Error(), ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 1, "", fmt.Sprintf("Workflow %s nicht im Hub (HTTP %d)", name, resp.StatusCode), ""
	}
	graph, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 1, "", err.Error(), ""
	}

	width, height, steps := j.Width, j.Height, j.Steps
	if width <= 0 {
		width = 1024
	}
	if height <= 0 {
		height = 1024
	}
	if steps <= 0 {
		steps = 25
	}
	// Die Adresse aus dem Auftrag stammt vom NAS und zeigt auf dessen 127.0.0.1.
	// Lokal zaehlt, was auf diesem Rechner laeuft: Loopback-Angaben werden hier
	// aufgeloest (8189, 8188, notfalls mit Selbststart), fremde Adressen bleiben.
	base := strings.TrimSpace(j.ComfyURL)
	if base == "" || isLoopbackURL(base) {
		ready, err := ensureComfy()
		if err != nil {
			return 1, "", "ComfyUI: " + err.Error(), ""
		}
		base = ready
	}
	out := filepath.Join(dir, fmt.Sprintf("%s-%d.png", name, time.Now().Unix()))

	rendered, err := runWorkflowBytes(graph, base, j.Prompt, j.Negative, width, height, steps, j.Seed, out)
	b, _ := json.Marshal(rendered)
	if !rendered.OK {
		msg := rendered.Error
		if err != nil {
			msg += " (" + err.Error() + ")"
		}
		return 1, string(b), msg, ""
	}
	return 0, string(b), "", out
}

var workflowNameValidRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// runWorkflowBytes ist der gemeinsame Kern: Vorlage rendern, an ComfyUI
// schicken, Bild abholen. Datei- und Hub-Weg teilen ihn.
func runWorkflowBytes(data []byte, baseURL, prompt, negative string, width, height, steps int, seed int64, out string) (workflowRunResult, error) {
	var graph any
	if err := json.Unmarshal(data, &graph); err != nil {
		return workflowRunResult{Error: "Vorlage ist kein JSON: " + err.Error()}, err
	}
	return executeGraph(graph, baseURL, prompt, negative, width, height, steps, seed, out, "job", 1800)
}

func runWorkflow(name, baseURL, prompt, negative string, width, height, steps int, seed int64, out string, timeoutS int) workflowRunResult {
	path := filepath.Join(workflowsDir(), name+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		return workflowRunResult{Width: width, Height: height, Steps: steps, Seed: seed,
			Error: fmt.Sprintf("Vorlage %q nicht gefunden (%s)", name, path)}
	}
	var graph any
	if err := json.Unmarshal(data, &graph); err != nil {
		return workflowRunResult{Width: width, Height: height, Steps: steps, Seed: seed,
			Error: "Vorlage ist kein JSON: " + err.Error()}
	}
	res, _ := executeGraph(graph, baseURL, prompt, negative, width, height, steps, seed, out, name, timeoutS)
	return res
}

// executeGraph schickt den gerenderten Graphen an ComfyUI und holt das Bild.
func executeGraph(graph any, baseURL, prompt, negative string, width, height, steps int, seed int64, out, prefix string, timeoutS int) (workflowRunResult, error) {
	res := workflowRunResult{Width: width, Height: height, Steps: steps, Seed: seed}
	started := time.Now()
	fail := func(format string, a ...any) (workflowRunResult, error) {
		res.Error = fmt.Sprintf(format, a...)
		res.Elapsed = time.Since(started).Seconds()
		return res, fmt.Errorf("%s", res.Error)
	}

	if seed < 0 {
		seed = time.Now().UnixNano() % 2147483647
	}
	res.Seed = seed
	values := map[string]string{
		"prompt": prompt, "negative": negative,
		"width": strconv.Itoa(width), "height": strconv.Itoa(height),
		"steps": strconv.Itoa(steps), "seed": strconv.FormatInt(seed, 10),
		"cfg": "1.0", "prefix": prefix,
	}
	rendered := renderWorkflow(graph, values)

	payload, _ := json.Marshal(map[string]any{"prompt": rendered, "client_id": "sesame-" + strconv.FormatInt(started.UnixNano(), 36)})
	base := strings.TrimRight(baseURL, "/")
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Post(base+"/prompt", "application/json", bytes.NewReader(payload))
	if err != nil {
		return fail("ComfyUI nicht erreichbar unter %s: %v", base, err)
	}
	defer resp.Body.Close()
	var submitted struct {
		PromptID   string `json:"prompt_id"`
		NodeErrors any    `json:"node_errors"`
		Error      any    `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&submitted)
	if resp.StatusCode != 200 || submitted.PromptID == "" {
		detail, _ := json.Marshal(submitted.NodeErrors)
		return fail("ComfyUI lehnte den Workflow ab (HTTP %d): %s %s", resp.StatusCode, submitted.PromptID, string(detail))
	}
	res.PromptID = submitted.PromptID

	deadline := time.Now().Add(time.Duration(timeoutS) * time.Second)
	var image struct {
		Filename  string `json:"filename"`
		Subfolder string `json:"subfolder"`
		Type      string `json:"type"`
	}
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		r, err := client.Get(base + "/history/" + res.PromptID)
		if err != nil {
			continue
		}
		var hist map[string]struct {
			Outputs map[string]struct {
				Images []struct {
					Filename  string `json:"filename"`
					Subfolder string `json:"subfolder"`
					Type      string `json:"type"`
				} `json:"images"`
			} `json:"outputs"`
			Status struct {
				Completed bool   `json:"completed"`
				StatusStr string `json:"status_str"`
			} `json:"status"`
		}
		err = json.NewDecoder(r.Body).Decode(&hist)
		r.Body.Close()
		if err != nil {
			continue
		}
		entry, ok := hist[res.PromptID]
		if !ok {
			continue
		}
		if entry.Status.StatusStr == "error" {
			return fail("ComfyUI meldet einen Fehler im Workflow")
		}
		for _, node := range entry.Outputs {
			if len(node.Images) > 0 {
				image.Filename, image.Subfolder, image.Type = node.Images[0].Filename, node.Images[0].Subfolder, node.Images[0].Type
			}
		}
		if image.Filename != "" {
			break
		}
	}
	if image.Filename == "" {
		return fail("kein Bild nach %ds (Zeitlimit)", timeoutS)
	}

	q := fmt.Sprintf("%s/view?filename=%s&subfolder=%s&type=%s", base, image.Filename, image.Subfolder, image.Type)
	imgResp, err := client.Get(q)
	if err != nil {
		return fail("Bild nicht abholbar: %v", err)
	}
	defer imgResp.Body.Close()
	if imgResp.StatusCode != 200 {
		return fail("Bild nicht abholbar: HTTP %d", imgResp.StatusCode)
	}
	if dir := filepath.Dir(out); dir != "" {
		os.MkdirAll(dir, 0o755)
	}
	f, err := os.Create(out)
	if err != nil {
		return fail("Zieldatei nicht schreibbar: %v", err)
	}
	n, err := io.Copy(f, imgResp.Body)
	f.Close()
	if err != nil {
		return fail("Schreiben fehlgeschlagen: %v", err)
	}
	if n == 0 {
		return fail("Bild ist leer")
	}
	res.OK, res.File, res.Size = true, out, n
	res.Elapsed = time.Since(started).Seconds()
	return res, nil
}

// workflowNames wird im Heartbeat mitgeschickt, damit der Agent weiss, welche
// Vorlagen dieser Rechner kann.
func workflowNames() string {
	names := []string{}
	for _, w := range listWorkflows() {
		if w.Valid {
			names = append(names, w.Name)
		}
	}
	return strings.Join(names, ",")
}
