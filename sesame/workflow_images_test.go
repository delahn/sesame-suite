package main

import (
	"encoding/json"
	"strings"
	"testing"
)

const testTemplate = `{
  "1": {"class_type": "LoadImage", "inputs": {"image": "{{image}}"}},
  "2": {"class_type": "TextEncode", "inputs": {"text": "{{prompt}}", "note": "bild: {{image}}"}},
  "3": {"class_type": "KSampler", "inputs": {"steps": "{{steps}}", "seed": "{{seed}}"}}
}`

// Alle Platzhalter werden gefunden — auch wenn einer mehrfach vorkommt.
func TestTemplatePlaceholders(t *testing.T) {
	got := templatePlaceholders([]byte(testTemplate))
	want := []string{"image", "prompt", "seed", "steps"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Platzhalter %v, erwartet %v", got, want)
	}
}

// Ein Bildplatzhalter ohne Bild im Auftrag ist ein Fehler — kein stiller Lauf.
func TestValidateTemplateMissingImage(t *testing.T) {
	j := jobView{Workflow: "x"}
	err := validateTemplate([]byte(testTemplate), j)
	if err == nil || !strings.Contains(err.Error(), "image") {
		t.Fatalf("erwartet Fehler wegen fehlendem Bild, bekam %v", err)
	}
}

// Mit Bild ist die Vorlage in Ordnung.
func TestValidateTemplateWithImage(t *testing.T) {
	j := jobView{Workflow: "x", Image: "bild.png"}
	if err := validateTemplate([]byte(testTemplate), j); err != nil {
		t.Fatalf("unerwarteter Fehler: %v", err)
	}
}

// Unbekannte Platzhalter werden abgelehnt, mit Nennung der bekannten.
func TestValidateTemplateUnknown(t *testing.T) {
	tmpl := `{"1": {"class_type": "X", "inputs": {"a": "{{wunder}}"}}}`
	err := validateTemplate([]byte(tmpl), jobView{})
	if err == nil || !strings.Contains(err.Error(), "wunder") {
		t.Fatalf("erwartet Fehler wegen unbekanntem Platzhalter, bekam %v", err)
	}
	if !strings.Contains(err.Error(), "image") {
		t.Fatalf("Fehler nennt die bekannten Platzhalter nicht: %v", err)
	}
}

// ComfyUI meldet je nach Knoten "images", "glb" oder eigene Listen — der
// Sammler findet sie alle, ohne die Knotentypen zu kennen.
func TestCollectOutputFiles(t *testing.T) {
	var outputs any
	raw := `{
      "9": {"images": [{"filename": "vorschau.png", "subfolder": "", "type": "output"}]},
      "12": {"glb": [{"filename": "modell.glb", "subfolder": "3d", "type": "output"}]},
      "13": {"text": ["nur text"]}
    }`
	if err := json.Unmarshal([]byte(raw), &outputs); err != nil {
		t.Fatal(err)
	}
	got := collectOutputFiles(outputs)
	if len(got) != 2 {
		t.Fatalf("%d Dateien, erwartet 2: %+v", len(got), got)
	}
	names := got[0].Filename + "," + got[1].Filename
	if !strings.Contains(names, "vorschau.png") || !strings.Contains(names, "modell.glb") {
		t.Fatalf("falsche Dateien: %s", names)
	}
	for _, f := range got {
		if f.Filename == "modell.glb" && f.Subfolder != "3d" {
			t.Fatalf("Unterordner verloren: %+v", f)
		}
	}
}

// Die Sorte entscheidet, welche Datei die Hauptdatei wird.
func TestKindOfFile(t *testing.T) {
	cases := map[string]string{
		"a.png": "image", "b.GLB": "glb", "c.blend": "blend", "d.mp4": "video", "e.xyz": "file",
	}
	for name, want := range cases {
		if got := kindOfFile(name); got != want {
			t.Fatalf("%s: %q, erwartet %q", name, got, want)
		}
	}
}
