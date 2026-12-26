package main

import (
	"encoding/json"
	"testing"
)

const testGraph = `{
  "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "qwen_image_2.1_int8.safetensors", "weight_dtype": "default"}},
  "2": {"class_type": "CLIPLoader", "inputs": {"clip_name": "qwen3vl_8b.safetensors", "type": "qwen_image"}},
  "3": {"class_type": "VAELoader", "inputs": {"vae_name": "qwen_vae.safetensors"}},
  "4": {"class_type": "TextEncodeQwenImage21", "inputs": {"clip": ["2", 0], "prompt": "{{prompt}}", "negative_prompt": "{{negative}}"}},
  "5": {"class_type": "LoadImage", "inputs": {"image": "{{image}}"}},
  "6": {"class_type": "KSampler", "inputs": {"seed": "{{seed}}", "steps": "{{steps}}", "denoise": "{{denoise}}"}},
  "7": {"class_type": "SaveImage", "inputs": {"images": ["6", 0], "filename_prefix": "{{prefix}}"}}
}`

// TestGraphFactsLiestVorlage: Platzhalter, Bildbedarf und Modelle kommen aus
// dem Graphen — damit sieht man beim Speichern, was die Vorlage braucht.
func TestGraphFactsLiestVorlage(t *testing.T) {
	f := readGraphFacts(json.RawMessage(testGraph))

	want := []string{"denoise", "image", "negative", "prefix", "prompt", "seed", "steps"}
	if len(f.Placeholders) != len(want) {
		t.Fatalf("Platzhalter: %v (erwartet %v)", f.Placeholders, want)
	}
	for i, w := range want {
		if f.Placeholders[i] != w {
			t.Fatalf("Platzhalter %d: %q statt %q (%v)", i, f.Placeholders[i], w, f.Placeholders)
		}
	}
	if !f.NeedsImage {
		t.Fatal("{{image}} vorhanden, needs_image aber false")
	}
	if len(f.Models) != 3 {
		t.Fatalf("Modelle: %v (erwartet 3)", f.Models)
	}
	if len(f.Unknown) != 0 {
		t.Fatalf("unbekannte Platzhalter gemeldet: %v", f.Unknown)
	}
}

// TestGraphFactsMeldetTippfehler: ein falsch geschriebener Platzhalter fällt
// beim Speichern auf, nicht erst beim Auftrag.
func TestGraphFactsMeldetTippfehler(t *testing.T) {
	g := `{"1": {"class_type": "KSampler", "inputs": {"seed": "{{sed}}", "steps": "{{steps}}"}}}`
	f := readGraphFacts(json.RawMessage(g))
	if len(f.Unknown) != 1 || f.Unknown[0] != "sed" {
		t.Fatalf("Tippfehler nicht erkannt: %v", f.Unknown)
	}
	if warningText(f.Unknown) == "" {
		t.Fatal("keine Warnung erzeugt")
	}
}

// TestGraphFactsOhneBild: eine reine Text-Vorlage braucht kein Bild.
func TestGraphFactsOhneBild(t *testing.T) {
	g := `{"1": {"class_type": "KSampler", "inputs": {"seed": "{{seed}}"}}}`
	if f := readGraphFacts(json.RawMessage(g)); f.NeedsImage {
		t.Fatal("needs_image gesetzt, obwohl kein Bildplatzhalter vorkommt")
	}
}

// TestGraphFactsFremdeForm: unbekannte Struktur ergibt leere Angaben, keine Panik.
func TestGraphFactsFremdeForm(t *testing.T) {
	f := readGraphFacts(json.RawMessage(`{"nodes": [], "links": []}`))
	if len(f.Placeholders) != 0 || len(f.Models) != 0 || f.NeedsImage {
		t.Fatalf("aus fremder Form etwas erfunden: %+v", f)
	}
}

// TestGraphFactsModellfelder: auch VecShape-, Hintergrund-, LoRA-, ControlNet-
// und IP-Adapter-Lader tragen Modellnamen. Verknuepfungen (["1",0]) sind keine
// Namen und bleiben draussen.
func TestGraphFactsModellfelder(t *testing.T) {
	g := `{
  "1": {"class_type": "VecShapeModelLoader", "inputs": {"model": "vecshape_2b.safetensors"}},
  "2": {"class_type": "LoadBackgroundRemovalModel", "inputs": {"bg_removal_name": "briarmbg_fp16.onnx"}},
  "3": {"class_type": "LoraLoader", "inputs": {"lora_name": "stil.safetensors", "model": ["1", 0]}},
  "4": {"class_type": "ControlNetLoader", "inputs": {"control_net_name": "depth.safetensors"}},
  "5": {"class_type": "IPAdapterModelLoader", "inputs": {"ipadapter_file": "clip_g.safetensors"}}
}`
	f := readGraphFacts(json.RawMessage(g))
	want := []string{"briarmbg_fp16.onnx", "clip_g.safetensors", "depth.safetensors", "stil.safetensors", "vecshape_2b.safetensors"}
	if len(f.Models) != len(want) {
		t.Fatalf("Modelle: %v (erwartet %v)", f.Models, want)
	}
	for i, w := range want {
		if f.Models[i] != w {
			t.Fatalf("Modell %d: %q statt %q (%v)", i, f.Models[i], w, f.Models)
		}
	}
}
