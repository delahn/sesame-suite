package main

// Die Kette "Pfad kennen, Paket waehlen, Version vergleichen, Startart lesen"
// muss sitzen - der Tausch selbst ist nur Umbenennen und wird am echten
// Rechner bewiesen.

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
	mk("hub-v0.8.12", false, false, "sesame-hub-linux-amd64") // Ablenker: der Hub
	mk("sesame-v0.16.1", false, true, "sesame-linux-amd64")   // Ablenker: Vorab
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

// Der Tausch laeuft in PowerShell: Pfade mit Leerzeichen muessen in einfachen
// Anfuehrungszeichen stehen, sonst zerlegt PowerShell sie in Stuecke.
func TestDesktopSwapCommandQuotesPaths(t *testing.T) {
	exe := `C:\Users\beispiel\Desktop\sesame-desktop.exe`
	fresh := exe + ".new.exe"
	line := strings.Join(desktopSwapCmd(exe, fresh, "").Args, " ")
	for _, want := range []string{
		"Start-Process -FilePath '" + exe + "'",
		"Move-Item -LiteralPath '" + exe + "'",
		"Move-Item -LiteralPath '" + fresh + "'",
		"Start-Sleep",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("Befehl ohne %q:\n%s", want, line)
		}
	}
}

// Nach dem Tausch startet der Desktop mit denselben Argumenten wie vorher.
func TestDesktopSwapKeepsArguments(t *testing.T) {
	exe := `C:\Program Files\sesame\sesame-desktop.exe`
	fresh := exe + ".new.exe"
	line := strings.Join(desktopSwapCmd(exe, fresh, "--silent --profil \"buero\"").Args, " ")
	if !strings.Contains(line, "-ArgumentList") {
		t.Fatalf("Argumente fehlen:\n%s", line)
	}
	if !strings.Contains(line, "--silent") {
		t.Fatalf("Argumente nicht uebernommen:\n%s", line)
	}
	// Ohne Argumente bleibt der einfache Start.
	plain := strings.Join(desktopSwapCmd(exe, fresh, "").Args, " ")
	if strings.Contains(plain, "-ArgumentList") {
		t.Fatalf("ohne Argumente darf keine Liste stehen:\n%s", plain)
	}
}

// Beim Tausch muss die alte Instanz beendet werden — sonst streiten zwei
// Prozesse um Port und Token und die neue kommt nicht durch.
func TestDesktopSwapStopsOldInstance(t *testing.T) {
	exe := `C:\Users\beispiel\sesame\sesame-desktop.exe`
	line := strings.Join(desktopSwapCmd(exe, exe+".new.exe", "").Args, " ")
	if !strings.Contains(line, "Stop-Process") {
		t.Fatalf("die alte Instanz wird nicht beendet:\n%s", line)
	}
	if !strings.Contains(line, exe) {
		t.Fatalf("der Prozess wird nicht ueber seinen Pfad erkannt:\n%s", line)
	}
	// Reihenfolge: beenden, dann tauschen, dann starten.
	kill := strings.Index(line, "Stop-Process")
	move := strings.Index(line, "Move-Item")
	start := strings.Index(line, "Start-Process")
	if !(kill < move && move < start) {
		t.Fatalf("falsche Reihenfolge (kill %d, move %d, start %d)", kill, move, start)
	}
}
