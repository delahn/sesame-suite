// workflow_images.go — Bild-Eingaben und Ausgabedateien für Vorlagen.
//
// Der Hub reicht nur Namen; die Datei selbst holt der Worker aus dem
// Tauschordner und lädt sie in sein EIGENES ComfyUI. Damit steht im Auftrag nie
// ein Pfad eines fremden Rechners — genau die Regel, die auch der
// Pfad-Übersetzer befolgt.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// imageFields sind die Felder, die eine Vorlage über {{…}} ansprechen kann.
var imageFields = []string{"image", "image_left", "image_back", "image_right", "image_top", "image_bottom"}

// jobImages liefert die gesetzten Bildfelder des Auftrags.
func jobImages(j jobView) map[string]string {
	all := map[string]string{
		"image": j.Image, "image_left": j.ImageLeft, "image_back": j.ImageBack,
		"image_right": j.ImageRight, "image_top": j.ImageTop, "image_bottom": j.ImageBottom,
	}
	out := map[string]string{}
	for k, v := range all {
		if strings.TrimSpace(v) != "" {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

// knownPlaceholders sind alle Platzhalter, die der Client ersetzen kann.
var knownPlaceholders = func() map[string]bool {
	m := map[string]bool{
		"prompt": true, "negative": true, "width": true, "height": true,
		"steps": true, "seed": true, "cfg": true, "prefix": true,
		// denoise: Stärke der Änderung beim Bild-zu-Bild (0 = unverändert,
		// 1 = neu). scale: Vergrößerungsfaktor beim Hochrechnen.
		"denoise": true, "scale": true,
	}
	for _, f := range imageFields {
		m[f] = true
	}
	return m
}()

// jobNumbers liefert die Zahlenfelder, die eine Vorlage einsetzen kann.
// Getrennt von jobImages: das sind Dateien, die geholt werden müssen — eine
// Zahl wie scale=2 darf nicht als Bildname im Tauschordner gesucht werden.
func jobNumbers(j jobView) map[string]string {
	out := map[string]string{}
	if j.Denoise > 0 {
		out["denoise"] = strconv.FormatFloat(j.Denoise, 'f', -1, 64)
	}
	if j.Scale > 0 {
		out["scale"] = strconv.FormatFloat(j.Scale, 'f', -1, 64)
	}
	return out
}

// templatePlaceholders sammelt alle {{…}}-Namen einer Vorlage.
func templatePlaceholders(data []byte) []string {
	seen := map[string]bool{}
	out := []string{}
	for i := 0; ; {
		start := bytes.Index(data[i:], []byte("{{"))
		if start < 0 {
			break
		}
		start += i
		end := bytes.Index(data[start:], []byte("}}"))
		if end < 0 {
			break
		}
		name := strings.TrimSpace(string(data[start+2 : start+end]))
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
		i = start + end + 2
	}
	sort.Strings(out)
	return out
}

// validateTemplate prüft eine Vorlage gegen den Auftrag, BEVOR etwas an ComfyUI
// geht: unbekannte Platzhalter und fehlende Bild-Eingaben sind Fehler, keine
// stillen Lücken.
func validateTemplate(data []byte, j jobView) error {
	images := jobImages(j)
	var missing, unknown []string
	for _, name := range templatePlaceholders(data) {
		if !knownPlaceholders[name] {
			unknown = append(unknown, name)
			continue
		}
		if isImageField(name) {
			if _, ok := images[name]; !ok {
				missing = append(missing, name)
			}
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("Vorlage nutzt unbekannte Platzhalter: %s (bekannt: %s)",
			strings.Join(unknown, ", "), strings.Join(placeholderNames(), ", "))
	}
	if len(missing) > 0 {
		return fmt.Errorf("Vorlage braucht Bild-Eingaben, der Auftrag liefert sie nicht: %s",
			strings.Join(missing, ", "))
	}
	return nil
}

func isImageField(name string) bool {
	for _, f := range imageFields {
		if f == name {
			return true
		}
	}
	return false
}

func placeholderNames() []string {
	out := make([]string, 0, len(knownPlaceholders))
	for k := range knownPlaceholders {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// uploadToComfy lädt eine Datei in das ComfyUI dieses Rechners und liefert den
// Namen zurück, unter dem sie dort liegt.
func uploadToComfy(baseURL, path, name string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("image", name)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(part, f); err != nil {
		return "", err
	}
	_ = mw.WriteField("overwrite", "true")
	if err := mw.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(baseURL, "/")+"/upload/image", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 400))
		return "", fmt.Errorf("Upload abgelehnt (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out struct {
		Name      string `json:"name"`
		Subfolder string `json:"subfolder"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.Name == "" {
		return "", fmt.Errorf("ComfyUI nannte keinen Namen für das Bild")
	}
	if out.Subfolder != "" {
		return filepath.ToSlash(filepath.Join(out.Subfolder, out.Name)), nil
	}
	return out.Name, nil
}

// prepareImages holt die im Auftrag genannten Bilder aus dem Tauschordner und
// lädt sie hoch. Ergebnis: Platzhalter → Name im ComfyUI-Input.
func prepareImages(hub, baseURL string, j jobView, dir string) (map[string]string, error) {
	images := jobImages(j)
	if len(images) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	for field, name := range images {
		local := filepath.Join(dir, filepath.Base(name))
		if _, err := os.Stat(local); err != nil {
			// Noch nicht hier — aus dem Tauschordner holen.
			if _, err := pullFile(hub, name, dir, false); err != nil {
				return nil, fmt.Errorf("Bild %s nicht abholbar: %v", name, err)
			}
		}
		remote, err := uploadToComfy(baseURL, local, filepath.Base(name))
		if err != nil {
			return nil, fmt.Errorf("Bild %s: %v", name, err)
		}
		out[field] = remote
	}
	return out, nil
}
