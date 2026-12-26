package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Die Prüfung läuft sofort beim Start und danach im eingestellten Takt.
func TestSelfUpdateDue(t *testing.T) {
	now := time.Now()
	if !selfUpdateDue(time.Time{}, now, 6*time.Hour) {
		t.Fatal("erste Prüfung muss sofort laufen")
	}
	if selfUpdateDue(now.Add(-1*time.Minute), now, 6*time.Hour) {
		t.Fatal("kurz danach darf nichts passieren")
	}
	if !selfUpdateDue(now.Add(-7*time.Hour), now, 6*time.Hour) {
		t.Fatal("nach Ablauf muss wieder geprüft werden")
	}
	if selfUpdateDue(time.Time{}, now, 0) {
		t.Fatal("0 schaltet die Prüfung ab")
	}
}

// Aus der Paketübersicht des Hubs wird das passende Paket für dieses System.
func TestClientPacketFromHub(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
          "ok": true,
          "latest": {"client": "9.9.9", "desktop": "1.1.1"},
          "packets": [
            {"kind":"client","version":"9.9.9","platform":"` + platformTag() + `",
             "file":"sesame","size":1234,"sha256":"x","url":"http://h/client/9.9.9/x"},
            {"kind":"client","version":"9.9.9","platform":"fremd-system",
             "file":"y","size":1,"sha256":"y","url":"http://h/y"}
          ]}`))
	}))
	defer srv.Close()

	pkt, want, err := clientPacketFromHub(srv.URL)
	if err != nil {
		t.Fatalf("unerwarteter Fehler: %v", err)
	}
	if want != "9.9.9" {
		t.Fatalf("Fassung %q, erwartet 9.9.9", want)
	}
	if pkt.Platform != platformTag() {
		t.Fatalf("falsche Plattform: %q", pkt.Platform)
	}
	if pkt.URL != "http://h/client/9.9.9/x" {
		t.Fatalf("falsche Adresse: %q", pkt.URL)
	}
}

// Fehlt das Paket für dieses System, sagt der Fehler das deutlich.
func TestClientPacketMissingPlatform(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"latest":{"client":"9.9.9"},
          "packets":[{"kind":"client","version":"9.9.9","platform":"fremd","file":"y","size":1,"sha256":"y","url":"u"}]}`))
	}))
	defer srv.Close()

	if _, _, err := clientPacketFromHub(srv.URL); err == nil {
		t.Fatal("fehlendes Paket muss einen Fehler geben")
	}
}
