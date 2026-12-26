package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// legacyHub schreibt eine Datei in der alten Form (ein Netz, Router-Tunnel).
func legacyHub(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "hub.json")
	body := `{
  "version": 1,
  "name": "nas1",
  "subnet": "",
  "hub_address": "",
  "listen_port": 0,
  "endpoint": "",
  "private_key": "",
  "peers": [
    {"name": "worker", "public_key": "AAA", "address": "192.0.2.210/32"},
    {"name": "server", "public_key": "BBB", "address": "192.0.2.207/32"}
  ]
}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func rawKeys(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return m
}

// Eine alte Datei ist ein Netz mit Art "router" — und bleibt in alter Form.
func TestLegacyFileIsOneRouterNetwork(t *testing.T) {
	dir := t.TempDir()
	p := legacyHub(t, dir)

	f, err := loadFleet(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Networks) != 1 {
		t.Fatalf("Netze: %d, erwartet 1", len(f.Networks))
	}
	n := f.Networks[0]
	if n.Name != "nas1" || n.Kind != "router" || len(n.Peers) != 2 {
		t.Fatalf("unerwartetes Netz: %+v", n)
	}

	if err := saveFleet(p, f); err != nil {
		t.Fatal(err)
	}
	keys := rawKeys(t, p)
	if _, ok := keys["networks"]; ok {
		t.Fatal("Einzelnetz wurde in die networks-Form geschrieben — alte Hubs koennten die Datei nicht mehr lesen")
	}
	if _, ok := keys["peers"]; !ok {
		t.Fatal("Peers fehlen in der alten Form")
	}
}

// Zwei Netze: eigene Subnetze/Ports, Peers bleiben bei ihrem Netz.
func TestTwoNetworksKeepTheirPeers(t *testing.T) {
	dir := t.TempDir()
	p := legacyHub(t, dir)

	f, err := loadFleet(p)
	if err != nil {
		t.Fatal(err)
	}
	hub := Hub{Name: "buero-vpn", Kind: "hub", Subnet: "198.51.100.0/24", ListenPort: 51821,
		Endpoint: "vpn.example:51821", PrivateKey: "priv"}
	f.Networks = append(f.Networks, hub)
	if err := saveFleet(p, f); err != nil {
		t.Fatal(err)
	}

	keys := rawKeys(t, p)
	if _, ok := keys["networks"]; !ok {
		t.Fatal("ab zwei Netzen muss die networks-Form geschrieben werden")
	}

	again, err := loadFleet(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Networks) != 2 {
		t.Fatalf("Netze nach dem Neuladen: %d", len(again.Networks))
	}
	if got := len(again.Networks[0].Peers); got != 2 {
		t.Fatalf("Router-Netz hat %d Peers, erwartet 2", got)
	}
	if got := again.Networks[1].Kind; got != "hub" {
		t.Fatalf("zweites Netz Art %q", got)
	}
	if got := again.Networks[1].ListenPort; got != 51821 {
		t.Fatalf("zweites Netz Port %d", got)
	}
}

// loadHub/saveHub arbeiten auf genau einem Netz und lassen die anderen in Ruhe.
func TestLoadSaveHubPreservesOtherNetworks(t *testing.T) {
	dir := t.TempDir()
	p := legacyHub(t, dir)

	f, err := loadFleet(p)
	if err != nil {
		t.Fatal(err)
	}
	f.Networks = append(f.Networks, Hub{Name: "vpn2", Kind: "hub", Subnet: "198.51.100.0/24",
		ListenPort: 51900, PrivateKey: "x"})
	if err := saveFleet(p, f); err != nil {
		t.Fatal(err)
	}

	t.Setenv("SESAME_NETWORK", "vpn2")
	h, err := loadHub(p)
	if err != nil {
		t.Fatal(err)
	}
	if h.Name != "vpn2" {
		t.Fatalf("loadHub lieferte %q", h.Name)
	}

	addr, err := h.nextAddress()
	if err != nil {
		t.Fatal(err)
	}
	if addr != "198.51.100.10/32" {
		t.Fatalf("erste Peer-Adresse %q, erwartet 198.51.100.10/32", addr)
	}
	h.Peers = append(h.Peers, Peer{Name: "pc2", PublicKey: "CCC", Address: addr})
	if err := saveHub(p, h); err != nil {
		t.Fatal(err)
	}

	t.Setenv("SESAME_NETWORK", "")
	after, err := loadFleet(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Networks) != 2 {
		t.Fatalf("nach saveHub: %d Netze, erwartet 2", len(after.Networks))
	}
	if got := len(after.Networks[0].Peers); got != 2 {
		t.Fatalf("Router-Netz wurde beschaedigt: %d Peers", got)
	}
	if got := len(after.Networks[1].Peers); got != 1 {
		t.Fatalf("Hub-Netz hat %d Peers, erwartet 1", got)
	}
}

// Unbekannter Netznamen ist ein Fehler mit lesbarer Liste.
func TestUnknownNetworkName(t *testing.T) {
	dir := t.TempDir()
	f, err := loadFleet(legacyHub(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.net("gibtsnicht"); err == nil {
		t.Fatal("unbekanntes Netz wurde akzeptiert")
	}
}

func TestFirstUsable(t *testing.T) {
	got, err := firstUsable("198.51.100.0/24")
	if err != nil {
		t.Fatal(err)
	}
	if got != "198.51.100.1/32" {
		t.Fatalf("firstUsable: %q", got)
	}
}

// Ein Portwechsel zieht den Endpunkt mit, sonst zeigt das naechste Bundle
// auf eine Tuer, die niemand geoeffnet hat.
func TestPortChangeMovesEndpoint(t *testing.T) {
	dir := t.TempDir()
	p := legacyHub(t, dir)
	f, err := loadFleet(p)
	if err != nil {
		t.Fatal(err)
	}
	f.Networks = append(f.Networks, Hub{Name: "vpn", Kind: "hub", Subnet: "198.51.100.0/24",
		ListenPort: 51820, Endpoint: "vpn.example:51820", PrivateKey: "x"})
	n, changes, err := f.update("vpn", networkSpec{Port: 51821})
	if err != nil {
		t.Fatal(err)
	}
	if n.Endpoint != "vpn.example:51821" {
		t.Fatalf("Endpunkt %q, erwartet vpn.example:51821 (Aenderungen: %v)", n.Endpoint, changes)
	}
	if len(changes) != 2 {
		t.Fatalf("Aenderungen: %v", changes)
	}
}

// Schnittstellennamen muessen kurz und eindeutig sein (Linux: 15 Zeichen).
func TestIfaceNames(t *testing.T) {
	cases := map[string]string{
		"buero-vpn": "sesame-buero-vp",
		"Werkstatt": "sesame-werkstat",
		"a b/c":     "sesame-abc",
	}
	for in, want := range cases {
		if got := ifaceName(in, 0); got != want {
			t.Fatalf("ifaceName(%q) = %q, erwartet %q", in, got, want)
		}
		if len(ifaceName(in, 0)) > 15 {
			t.Fatalf("ifaceName(%q) ist zu lang fuer Linux", in)
		}
	}
	if got := ifaceName("///", 3); got != "sesame-3" {
		t.Fatalf("Ersatzname: %q", got)
	}
}

// Die Hub-Adresse bekommt das Prefix des Netzes, nicht das /32 der Peers.
func TestHubIfaceAddressUsesSubnetPrefix(t *testing.T) {
	h := Hub{HubAddress: "198.51.100.1/32", Subnet: "198.51.100.0/24"}
	if got := hubIfaceAddress(&h); got != "198.51.100.1/24" {
		t.Fatalf("hubIfaceAddress = %q", got)
	}
	empty := Hub{}
	if got := hubIfaceAddress(&empty); got != "" {
		t.Fatalf("leere Adresse ergab %q", got)
	}
}
