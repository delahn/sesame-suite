package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// testConfig baut eine minimale, gültige Konfiguration mit Zufallsschlüsseln.
func testConfig(t *testing.T) *Config {
	t.Helper()
	k := func() string { return base64.StdEncoding.EncodeToString(make([]byte, 32)) }
	priv := make([]byte, 32)
	for i := range priv {
		priv[i] = byte(i + 1)
	}
	pub := make([]byte, 32)
	for i := range pub {
		pub[i] = byte(i + 40)
	}
	cfg := &Config{Version: 1, Name: "test"}
	cfg.WireGuard.PrivateKey = base64.StdEncoding.EncodeToString(priv)
	cfg.WireGuard.Address = []string{"198.51.100.23/32"}
	cfg.WireGuard.Peers = []Peer{{PublicKey: base64.StdEncoding.EncodeToString(pub),
		Endpoint: "203.0.113.9:51820", AllowedIPs: []string{"203.0.113.10/32"}}}
	cfg.Agent.Name = "test"
	_ = k
	return cfg
}

func writeBundle(t *testing.T, pass string) string {
	t.Helper()
	plain, err := json.Marshal(testConfig(t))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	blob, err := seal(plain, pass)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	path := filepath.Join(t.TempDir(), "test.sesame")
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}

// Ein gemerktes Passwort muss ohne Eingabe wieder entsiegeln.
func TestStoredPassphraseRoundTrip(t *testing.T) {
	t.Setenv("SESAME_PASSPHRASE", "")
	path := writeBundle(t, "testpass123")

	if _, ok := storedPassphrase(path); ok {
		t.Fatal("before storing: nothing should be remembered")
	}
	if _, err := savePassphrase(path, "testpass123"); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, ok := storedPassphrase(path)
	if !ok || got != "testpass123" {
		t.Fatalf("stored = %q, ok = %v", got, ok)
	}
	if _, err := loadSealed(path, ""); err != nil {
		t.Fatalf("loadSealed without input: %v", err)
	}
}

// Eine falsche Passphrase darf nie gespeichert werden.
func TestWrongPassphraseRejected(t *testing.T) {
	t.Setenv("SESAME_PASSPHRASE", "")
	path := writeBundle(t, "testpass123")
	if _, err := savePassphrase(path, "falschfalsch"); err == nil {
		t.Fatal("wrong passphrase was accepted")
	}
	if _, ok := storedPassphrase(path); ok {
		t.Fatal("wrong passphrase ended up in storage")
	}
}

// Explizite Angaben schlagen den gespeicherten Wert - sonst verdeckt eine alte
// Passphrase eine frisch gesetzte.
func TestExplicitBeatsStored(t *testing.T) {
	path := writeBundle(t, "testpass123")
	if _, err := savePassphrase(path, "testpass123"); err != nil {
		t.Fatalf("save: %v", err)
	}
	t.Setenv("SESAME_PASSPHRASE", "aus-der-umgebung")
	pass, src, err := resolvePassphrase(path, "")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if src != "env" || pass != "aus-der-umgebung" {
		t.Fatalf("resolve = %q/%q, want env", pass, src)
	}
}

// Vergessen entfernt den Eintrag.
func TestForgetPassphrase(t *testing.T) {
	path := writeBundle(t, "testpass123")
	if _, err := savePassphrase(path, "testpass123"); err != nil {
		t.Fatalf("save: %v", err)
	}
	if _, err := forgetPassphrase(path); err != nil {
		t.Fatalf("forget: %v", err)
	}
	if _, ok := storedPassphrase(path); ok {
		t.Fatal("still remembered after forget")
	}
}
