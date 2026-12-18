package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeComfyPy ist eine Mini-ComfyUI: sie antwortet auf /system_stats wie das
// Original und beendet sich nach 30 Sekunden von selbst, damit kein Prozess
// liegen bleibt.
const fakeComfyPy = `
import sys, json, os, threading
from http.server import BaseHTTPRequestHandler, HTTPServer
port = 8189
if "--port" in sys.argv:
    port = int(sys.argv[sys.argv.index("--port") + 1])
threading.Timer(30, os._exit, args=(0,)).start()
class H(BaseHTTPRequestHandler):
    def do_GET(self):
        body = json.dumps({"system": {"comfyui_version": "fake-1"}}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *a):
        pass
HTTPServer(("127.0.0.1", port), H).serve_forever()
`

func TestEnsureComfyStartetGefundeneInstallation(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "ComfyUI", "main.py")
	if err := os.MkdirAll(filepath.Dir(main), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(main, []byte(fakeComfyPy), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SESAME_COMFYUI", main)
	t.Setenv("COMFY_URL", "")
	t.Setenv("SESAME_COMFY_PORT", "18997")

	url, err := ensureComfy()
	if err != nil {
		t.Fatalf("ensureComfy: %v", err)
	}
	if url != "http://127.0.0.1:18997" {
		t.Fatalf("unerwartete Adresse: %q", url)
	}
	// und ein zweiter Lauf findet die gestartete Instanz wieder
	if again := detectComfyURL(); again != url {
		t.Fatalf("Erkennung findet die Instanz nicht wieder: %q", again)
	}
}

func TestIsLoopbackURL(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:8189", "http://localhost:8188", "http://[::1]:9000"} {
		if !isLoopbackURL(u) {
			t.Errorf("%s sollte Loopback sein", u)
		}
	}
	if isLoopbackURL("http://192.0.2.10:8189") { // RFC5737-Testadresse
		t.Error("fremde Adresse darf nicht als Loopback gelten")
	}
	_ = strings.TrimSpace("")
}
