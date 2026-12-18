package main

// Die Kette "Pfad kennen, Paket waehlen, Version vergleichen, Startart lesen"
// muss sitzen - der Tausch selbst ist nur Umbenennen und wird am echten
// Rechner bewiesen.

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestAssetKeyOf(t *testing.T) {
	cases := map[string]string{
		"sesame-windows-amd64.exe": "windows-amd64",
		"sesame-linux-amd64":       "linux-amd64",
		"sesame-linux-arm64":       "linux-arm64",
		"sesame-darwin-arm64":      "darwin-arm64",
	}
	for name, want := range cases {
		got, ok := assetKeyOf(name)
		if !ok || got != want {
			t.Fatalf("%s ergab %q (%v), will %q", name, got, ok, want)
		}
	}
	// Beinamen und Fremdes zaehlen nicht.
	for _, name := range []string{"sesame", "sesame.exe", "sesame-hub-linux-amd64", "hub-linux-amd64"} {
		if _, ok := assetKeyOf(name); ok {
			t.Fatalf("%s darf nicht als Paket zaehlen", name)
		}
	}
}

func TestParseClientReleases(t *testing.T) {
	var raw []struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	mk := func(tag string, draft, pre bool, names ...string) {
		e := struct {
			TagName    string `json:"tag_name"`
			Draft      bool   `json:"draft"`
			Prerelease bool   `json:"prerelease"`
			Assets     []struct {
				Name string `json:"name"`
				URL  string `json:"browser_download_url"`
			} `json:"assets"`
		}{TagName: tag, Draft: draft, Prerelease: pre}
		for _, n := range names {
			a := struct {
				Name string `json:"name"`
				URL  string `json:"browser_download_url"`
			}{Name: n, URL: "https://x/" + n}
			e.Assets = append(e.Assets, a)
		}
		raw = append(raw, e)
	}
	mk("hub-v0.8.12", false, false, "sesame-hub-linux-amd64")   // Ablenker: der Hub
	mk("sesame-v0.16.1", false, true, "sesame-linux-amd64")     // Ablenker: Vorab
	mk("sesame-v0.16.0", false, false, "sesame-linux-amd64", "sesame-windows-amd64.exe", "sesame", "sesame.exe")
	mk("sesame-v0.15.4", false, false, "sesame-linux-amd64")

	info, err := parseClientReleases(raw)
	if err != nil {
		t.Fatal(err)
	}
	if info.Latest != "0.16.0" {
		t.Fatalf("Version %q, will 0.16.0 (hub-Release und Vorab muessen durchfallen)", info.Latest)
	}
	want := map[string]string{
		"linux-amd64":   "https://x/sesame-linux-amd64",
		"windows-amd64": "https://x/sesame-windows-amd64.exe",
	}
	if !reflect.DeepEqual(info.Assets, want) {
		t.Fatalf("Pakete %v, will %v (Beinamen duerfen nicht zaehlen)", info.Assets, want)
	}
}

func TestRestartSpec(t *testing.T) {
	p := filepath.Join(t.TempDir(), "update.json")
	if spec := readRestartSpec(p); spec.Kind != "" {
		t.Fatal("ohne Datei darf keine Startart gelten")
	}
	writeFile := func(s string) {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(`{"restart": {"kind": "task", "name": "sesame-app"}}`)
	if spec := readRestartSpec(p); spec.Kind != "task" || spec.Name != "sesame-app" {
		t.Fatalf("Aufgabe falsch gelesen: %+v", spec)
	}
	writeFile(`{"restart": {"kind": "command", "command": "systemctl restart sesame"}}`)
	if spec := readRestartSpec(p); spec.Command != "systemctl restart sesame" {
		t.Fatalf("Befehl falsch gelesen: %+v", spec)
	}
}
