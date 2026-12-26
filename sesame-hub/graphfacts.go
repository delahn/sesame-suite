package main

import (
	"encoding/json"
	"sort"
	"strings"
)

// knownPlaceholders sind die Platzhalter, die der Client in einer Vorlage
// ersetzt. Alles andere ist ein Tippfehler, der sonst erst beim Lauf auffällt.
var knownPlaceholders = map[string]bool{
	"prompt": true, "negative": true, "width": true, "height": true,
	"steps": true, "seed": true, "cfg": true, "prefix": true,
	"image": true, "image_left": true, "image_back": true,
	"image_right": true, "image_top": true, "image_bottom": true,
	"denoise": true, "scale": true,
}

// imagePlaceholders sind die Bild-Eingaben einer Vorlage.
var imagePlaceholders = map[string]bool{
	"image": true, "image_left": true, "image_back": true,
	"image_right": true, "image_top": true, "image_bottom": true,
}

// loaderFields sagt, welches Feld eines Lade-Knotens den Dateinamen traegt.
var loaderFields = map[string]string{
	"UNETLoader":                 "unet_name",
	"CLIPLoader":                 "clip_name",
	"VAELoader":                  "vae_name",
	"CheckpointLoaderSimple":     "ckpt_name",
	"VecShapeModelLoader":        "model",
	"LoadBackgroundRemovalModel": "bg_removal_name",
}

// modelValueFields sind Felder, die in JEDEM Knoten einen Dateinamen tragen
// (LoRAs, ControlNets, IP-Adapter, VecShape). Werte sind Texte — wer als
// Verknuepfung auftaucht (Array wie ["3",0]), ist eine Kante und kein Name.
var modelValueFields = map[string]bool{
	"model": true, "bg_removal_name": true,
	"lora_name": true, "control_net_name": true, "ipadapter_file": true,
}

// isModelField entscheidet, ob ein Eingabefeld einen Modellnamen traegt.
func isModelField(classType, field string) bool {
	if f, ok := loaderFields[classType]; ok && f == field {
		return true
	}
	return modelValueFields[field]
}

// graphFacts sind die Angaben, die sich aus dem Graphen ablesen lassen.
// Sie machen aus einer Vorlage etwas Prüfbares: ob ein Bild nötig ist, welche
// Modelle gebraucht werden und ob ein Platzhalter falsch geschrieben ist.
type graphFacts struct {
	Placeholders []string `json:"placeholders"`
	NeedsImage   bool     `json:"needs_image"`
	Models       []string `json:"models"`
	Unknown      []string `json:"unknown_placeholders,omitempty"`
}

// readGraphFacts liest die Angaben aus einem ComfyUI-Graph im API-Format.
// Bei fremden Formen bleibt alles leer — nie raten.
func readGraphFacts(payload json.RawMessage) graphFacts {
	facts := graphFacts{Placeholders: []string{}, Models: []string{}}
	var graph map[string]json.RawMessage
	if len(payload) == 0 || json.Unmarshal(payload, &graph) != nil {
		return facts
	}

	seen := map[string]bool{}
	models := map[string]bool{}

	for _, rawNode := range graph {
		var node struct {
			ClassType string                     `json:"class_type"`
			Inputs    map[string]json.RawMessage `json:"inputs"`
		}
		if json.Unmarshal(rawNode, &node) != nil || node.ClassType == "" {
			continue
		}
		// Modelldateien: nur aus Feldern, die Dateinamen tragen, und nur als
		// echte Textwerte — Verknuepfungen (["3",0]) sind keine Namen.
		for field, v := range node.Inputs {
			if !isModelField(node.ClassType, field) {
				continue
			}
			var name string
			if json.Unmarshal(v, &name) == nil && strings.TrimSpace(name) != "" {
				models[strings.TrimSpace(name)] = true
			}
		}
		// Platzhalter stehen als Zeichenketten in den Eingaben.
		for _, v := range node.Inputs {
			var s string
			if json.Unmarshal(v, &s) != nil {
				continue
			}
			for _, name := range placeholdersIn(s) {
				seen[name] = true
			}
		}
	}

	for name := range seen {
		facts.Placeholders = append(facts.Placeholders, name)
		if !knownPlaceholders[name] {
			facts.Unknown = append(facts.Unknown, name)
			continue
		}
		if imagePlaceholders[name] {
			facts.NeedsImage = true
		}
	}
	for m := range models {
		facts.Models = append(facts.Models, m)
	}
	sort.Strings(facts.Placeholders)
	sort.Strings(facts.Unknown)
	sort.Strings(facts.Models)
	return facts
}

// placeholdersIn sammelt {{name}} aus einem Text.
func placeholdersIn(s string) []string {
	var out []string
	for i := 0; i+1 < len(s); {
		if s[i] == '{' && s[i+1] == '{' {
			end := strings.Index(s[i+2:], "}}")
			if end < 0 {
				break
			}
			name := strings.TrimSpace(s[i+2 : i+2+end])
			if name != "" {
				out = append(out, name)
			}
			i += 2 + end + 2
			continue
		}
		i++
	}
	return out
}

// warningText nennt die unbekannten Platzhalter in einem Satz.
func warningText(unknown []string) string {
	if len(unknown) == 0 {
		return ""
	}
	return "unbekannte Platzhalter: " + strings.Join(unknown, ", ") +
		" — der Worker lehnt solche Aufträge vor dem Lauf ab"
}
