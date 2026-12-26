package main

// Fundort-Festlegungen und -Suche: die Regeln aus dem worker-Fall
// (ComfyUI lag auf F:, eine zweite Installation entstand auf C:).

import (
	"os"
	"path/filepath"
	"testing"
)

// Die Festlegung des Bedieners schlaegt jede Erkennung und ueberlebt Neustarts.
func TestOverrideWinsAndSurvives(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	prog := t.TempDir()
	if err := os.WriteFile(filepath.Join(prog, "main.py"), []byte("#"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveOverrides(map[string]string{"comfyui": prog}); err != nil {
		t.Fatal(err)
	}
	got := loadOverrides()
	if got["comfyui"] != prog {
		t.Fatalf("Festlegung nicht speicherbar: %v", got)
	}
	spec := catalogTool{Name: "comfyui", Marker: "main.py",
		Paths: []string{filepath.Join(t.TempDir(), "nirgends")}}
	f := findTool(spec)
	if f.Path != prog || f.Source != "festlegung" {
		t.Fatalf("Festlegung muss jede Erkennung schlagen: %+v", f)
	}
	// Aufheben: danach greift wieder die Erkennung. Ohne Platten-Suche, damit
	// der Test nicht davon abhaengt, was auf der Maschine sonst so liegt.
	old := searchRootsFunc
	searchRootsFunc = func() []string { return nil }
	defer func() { searchRootsFunc = old }()
	if err := saveOverrides(map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if f := findTool(spec); f.Path != "" {
		t.Fatalf("nach dem Aufheben darf nichts gefunden werden: %+v", f)
	}
}

// Die begrenzte Suche findet Programme, die an keinem vorgegebenen Ort liegen.
func TestSearchMarkerFindsUnlistedDir(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, "portable", "tools", "bundle")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "blender.exe"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	spec := catalogTool{Name: "blender", Marker: "blender.exe"}
	if got := searchMarkerIn(spec, []string{root}); got != deep {
		t.Fatalf("Suche fand %q, erwartet %q", got, deep)
	}
}

// Ein tiefer Ordnerzweig darf die Suche nicht abbrechen - er wird uebersprungen,
// die Geschwister dahinter werden weiter durchsucht.
func TestSearchMarkerContinuesAfterDeepBranch(t *testing.T) {
	root := t.TempDir()
	deep := root
	for _, part := range []string{"aaa", "b", "c", "d", "e", "f", "g"} {
		deep = filepath.Join(deep, part)
	}
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	late := filepath.Join(root, "zzz")
	if err := os.MkdirAll(late, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(late, "blender.exe"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	spec := catalogTool{Name: "blender", Marker: "blender.exe"}
	if got := searchMarkerIn(spec, []string{root}); got != late {
		t.Fatalf("Suche nach tiefem Zweig abgebrochen: fand %q, erwartet %q", got, late)
	}
}

// Der erweiterte Lauf findet auch Installationen, die tiefer in Unterordnern
// liegen (z. B. Users/<name>/AppData/Local/Programs/<tool>).
func TestSearchMarkerFindsInstallInDeepSubfolder(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, "users", "name", "appdata", "local", "programs", "blender-studio")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "blender.exe"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	spec := catalogTool{Name: "blender", Marker: "blender.exe"}
	if got := searchMarkerIn(spec, []string{root}); got != deep {
		t.Fatalf("erweiterter Lauf fand %q, erwartet %q", got, deep)
	}
}

// Die Auswahl fuer fehlende Software ist an die Suche gebunden - auch OHNE
// Katalog (Hub nicht erreichbar): eine vorhandene Installation in einem
// Unterordner muss die Zweitinstallation verhindern.
func TestInstallBlockedByNestedInstallWithoutCatalog(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	restore := searchRootsFunc
	t.Cleanup(func() { searchRootsFunc = restore })
	root := t.TempDir()
	deep := filepath.Join(root, "users", "name", "appdata", "local", "programs", "blender-studio")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, markerName(builtinSpec("blender"))), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	searchRootsFunc = func() []string { return []string{root} }
	if f := alreadyInstalled("blender", nil); f.Path != deep {
		t.Fatalf("Zweitinstallations-Sperre sah die verschachtelte Installation nicht: %+v", f)
	}
}

// Der Token vor der Erkennungsdatei nennt den Ort - portable Varianten inklusive.
func TestDirFromCmdline(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.py"), []byte("#"), 0o644); err != nil {
		t.Fatal(err)
	}
	line := "python -s " + filepath.Join(dir, "main.py") + " --port 8189"
	if got := dirFromCmdline(line, "main.py"); got != dir {
		t.Fatalf("Kommandozeile ergab %q, erwartet %q", got, dir)
	}
	if got := dirFromCmdline("python -s /irgendwo/sonst.py", "main.py"); got != "" {
		t.Fatalf("ohne Erkennungsdatei darf nichts gefunden werden: %q", got)
	}
}

// Der Zielordner ist eine Suchwurzel: liegt die Installation tiefer, wird sie
// dort gefunden und der gefundene Ordner gemeldet - nicht der eingegebene.
func TestHintDirFindsNestedInstall(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := searchRootsFunc
	searchRootsFunc = func() []string { return nil } // keine Platten-Suche im Test
	defer func() { searchRootsFunc = old }()

	root := t.TempDir()
	deep := filepath.Join(root, "ComfyUI-Easy-Install", "ComfyUI")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "main.py"), []byte("print(1)"), 0o644); err != nil {
		t.Fatal(err)
	}

	spec := builtinSpec("comfyui")
	if f := findTool(spec); f.Path != "" {
		t.Fatalf("ohne Hinweis gefunden: %+v", f)
	}

	if err := saveHints(map[string]string{"comfyui": root}); err != nil {
		t.Fatal(err)
	}
	f := findTool(spec)
	if f.Path != deep {
		t.Fatalf("Pfad %q, erwartet %q (Quelle %q)", f.Path, deep, f.Source)
	}
	if f.Source != "zielordner" {
		t.Fatalf("Quelle %q, erwartet zielordner", f.Source)
	}
}

// Zeigt die Festlegung auf einen Elternordner, zaehlt der gefundene Unterordner.
func TestOverrideParentFindsNestedInstall(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	old := searchRootsFunc
	searchRootsFunc = func() []string { return nil }
	defer func() { searchRootsFunc = old }()

	root := t.TempDir()
	deep := filepath.Join(root, "ComfyUI", "python_embeded_like")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "main.py"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveOverrides(map[string]string{"comfyui": root}); err != nil {
		t.Fatal(err)
	}
	f := findTool(builtinSpec("comfyui"))
	if f.Path != deep {
		t.Fatalf("Pfad %q, erwartet %q", f.Path, deep)
	}
	if f.Source != "festlegung/unterordner" {
		t.Fatalf("Quelle %q", f.Source)
	}
}
