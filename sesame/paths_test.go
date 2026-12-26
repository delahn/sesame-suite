package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testTable(t *testing.T) map[string]string {
	t.Helper()
	root := t.TempDir()
	comfy := filepath.Join(root, "comfy")
	if err := os.MkdirAll(comfy, 0o755); err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"blender": filepath.Join(root, "blender", "blender"),
		"comfyui": comfy,
		"python":  "/usr/bin/python3",
		"ffmpeg":  filepath.Join(root, "bin", "ffmpeg"),
		"home":    filepath.Join(root, "home"),
		"temp":    filepath.Join(root, "tmp"),
	}
}

// Platzhalter werden zu den Pfaden dieses Geräts.
func TestTranslateTokens(t *testing.T) {
	tbl := testTable(t)
	got, notes := translateCommand(`"{blender}" -b "{comfyui}/output/x.png"`, tbl)
	if strings.Contains(got, "{blender}") || strings.Contains(got, "{comfyui}") {
		t.Fatalf("Platzhalter nicht ersetzt: %s", got)
	}
	if !strings.Contains(got, tbl["blender"]) || !strings.Contains(got, tbl["comfyui"]) {
		t.Fatalf("falsche Pfade: %s", got)
	}
	if len(notes) != 2 {
		t.Fatalf("Notizen: %v", notes)
	}
}

// Ein fremder Ordnerpfad wird über sein Merkmal auf den hiesigen umgebogen,
// der Rest hinter dem Merkmal bleibt erhalten.
func TestTranslateForeignComfyPath(t *testing.T) {
	tbl := testTable(t)
	got, notes := translateCommand(`python main.py --input "F:\ComfyUI\ComfyUI-Easy-Install\ComfyUI\input\bild.png"`, tbl)
	want := filepath.Join(tbl["comfyui"], "input", "bild.png")
	if !strings.Contains(got, want) {
		t.Fatalf("erwartet %q in %q (Notizen %v)", want, got, notes)
	}
	if strings.Contains(strings.ToLower(got), "easy-install") {
		t.Fatalf("fremder Pfad steht noch drin: %s", got)
	}
}

// C:\Users\<wer>\… gehört dem Bediener, also dem hiesigen Home.
func TestTranslateForeignUserPath(t *testing.T) {
	tbl := testTable(t)
	got, _ := translateCommand(`copy "C:\Users\beispiel\Desktop\a.txt" .`, tbl)
	want := filepath.Join(tbl["home"], "Desktop", "a.txt")
	if !strings.Contains(got, want) {
		t.Fatalf("erwartet %q in %q", want, got)
	}
}

// Was es hier gibt, bleibt unangetastet — auch wenn es ähnlich heißt.
func TestExistingPathUntouched(t *testing.T) {
	tbl := testTable(t)
	real := filepath.Join(tbl["comfyui"], "input.png")
	if err := os.WriteFile(real, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, notes := translateCommand(`eins "`+real+`"`, tbl)
	if got != `eins "`+real+`"` {
		t.Fatalf("vorhandener Pfad wurde verändert: %s", got)
	}
	if len(notes) != 0 {
		t.Fatalf("unerwartete Notizen: %v", notes)
	}
}

// Unbekannte fremde Pfade bleiben stehen und werden gemeldet — nicht geraten.
func TestUnknownForeignPathReported(t *testing.T) {
	tbl := testTable(t)
	cmd := `run "F:\Irgendwas\Unbekannt\tool.exe" --flag`
	got, notes := translateCommand(cmd, tbl)
	if got != cmd {
		t.Fatalf("unbekannter Pfad wurde verändert: %s", got)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "unbekannt") {
		t.Fatalf("Notizen: %v", notes)
	}
}

// Unbekannter Platzhalter bleibt stehen und wird gemeldet.
func TestUnknownToken(t *testing.T) {
	tbl := testTable(t)
	got, notes := translateCommand(`"{photocraft}" --run`, tbl)
	if !strings.Contains(got, "{photocraft}") {
		t.Fatalf("unbekannter Platzhalter wurde ersetzt: %s", got)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "unbekannt") {
		t.Fatalf("Notizen: %v", notes)
	}
}

// Ein Befehl ohne Pfade bleibt Byte für Byte gleich.
func TestPlainCommandUntouched(t *testing.T) {
	tbl := testTable(t)
	cmd := `echo hallo && ls -la`
	got, notes := translateCommand(cmd, tbl)
	if got != cmd || len(notes) != 0 {
		t.Fatalf("verändert: %q / %v", got, notes)
	}
}

// Der Trenner direkt hinter einem Platzhalter wird mitgedreht, sonst entsteht
// auf Linux ein Dateiname mit Backslash.
func TestTokenSeparatorFollowsSystem(t *testing.T) {
	tbl := testTable(t)
	sep := string(os.PathSeparator)
	other := `\`
	if os.PathSeparator == '\\' {
		other = "/"
	}
	cmd := `x "{temp}` + other + `a"`
	got, _ := translateCommand(cmd, tbl)
	if !strings.Contains(got, tbl["temp"]+sep+"a") {
		t.Fatalf("Trenner hinter dem Platzhalter nicht angepasst: %s", got)
	}
}
