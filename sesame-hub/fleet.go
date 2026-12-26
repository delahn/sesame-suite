// fleet.go — mehrere Tunnel-Netze in einer Datei.
//
// Bisher war eine hub.json genau ein Netz. Fuer den Betrieb neben der
// FRITZ!Box braucht der Hub mehrere: eines, dessen Tunnel der Router stellt
// (kind "router", heute der Normalfall), und weitere, deren Tunnel der Hub
// selbst terminiert (kind "hub", eigener Port, eigene Schluessel).
//
// Abwaertskompatibel: Eine Datei ohne "networks" ist ein einzelnes Netz und
// wird auch so wieder geschrieben. Erst ab zwei Netzen entsteht die
// networks-Form — die versteht nur ein Hub ab 0.8.16, deshalb erst
// deployen, dann umstellen.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"strings"
)

// Fleet ist die Netz-Ebene ueber den Hubs.
type Fleet struct {
	Version  int    `json:"version"`
	Name     string `json:"name,omitempty"`
	Networks []Hub  `json:"networks"`

	// legacy merkt sich, dass die Datei als Einzel-Hub gelesen wurde.
	legacy bool
}

// normalise fuellt abgeleitete Felder, ohne Bestehendes zu ueberschreiben.
func (h *Hub) normalise() {
	if strings.TrimSpace(h.Kind) == "" {
		if strings.TrimSpace(h.PrivateKey) != "" {
			h.Kind = "hub"
		} else {
			h.Kind = "router"
		}
	}
	if strings.TrimSpace(h.Name) == "" {
		h.Name = "default"
	}
}

// loadFleet liest entweder die alte Einzel-Hub-Datei oder die networks-Form.
func loadFleet(path string) (*Fleet, error) {
	b, err := readFile(path)
	if err != nil {
		return nil, err
	}
	var probe struct {
		Version  int    `json:"version"`
		Name     string `json:"name"`
		Networks []Hub  `json:"networks"`
	}
	if err := json.Unmarshal(b, &probe); err != nil {
		return nil, fmt.Errorf("%s ist kein gueltiges JSON: %w", path, err)
	}
	if len(probe.Networks) > 0 {
		f := &Fleet{Version: probe.Version, Name: probe.Name, Networks: probe.Networks}
		if f.Version < 2 {
			f.Version = 2
		}
		for i := range f.Networks {
			f.Networks[i].normalise()
		}
		return f, nil
	}

	var h Hub
	if err := json.Unmarshal(b, &h); err != nil {
		return nil, fmt.Errorf("%s ist kein gueltiges JSON: %w", path, err)
	}
	h.normalise()
	f := &Fleet{Version: 2, Name: h.Name, Networks: []Hub{h}, legacy: true}
	return f, nil
}

// saveFleet schreibt zurueck. Ein einzelnes Netz bleibt in der alten Form,
// damit ein noch nicht aktualisierter Hub die Datei weiter lesen kann.
func saveFleet(path string, f *Fleet) error {
	for i := range f.Networks {
		f.Networks[i].normalise()
	}
	var payload any
	if len(f.Networks) == 1 {
		payload = f.Networks[0]
	} else {
		if f.Version < 2 {
			f.Version = 2
		}
		payload = f
	}
	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

// net liefert ein Netz per Name; leer = das erste.
func (f *Fleet) net(name string) (*Hub, error) {
	name = strings.TrimSpace(name)
	if len(f.Networks) == 0 {
		return nil, errors.New("kein Netz vorhanden")
	}
	if name == "" {
		return &f.Networks[0], nil
	}
	for i := range f.Networks {
		if strings.EqualFold(f.Networks[i].Name, name) {
			return &f.Networks[i], nil
		}
	}
	names := make([]string, 0, len(f.Networks))
	for _, n := range f.Networks {
		names = append(names, n.Name)
	}
	return nil, fmt.Errorf("unbekanntes Netz %q (vorhanden: %s)", name, strings.Join(names, ", "))
}

// names listet die Netznamen in Dateireihenfolge.
func (f *Fleet) names() []string {
	out := make([]string, 0, len(f.Networks))
	for _, n := range f.Networks {
		out = append(out, n.Name)
	}
	return out
}

// allPeers zaehlt die Peers ueber alle Netze (die Job-Queue bleibt hubweit).
func (f *Fleet) allPeers() int {
	n := 0
	for _, net := range f.Networks {
		n += len(net.Peers)
	}
	return n
}

// cidrOverlap meldet, ob sich zwei Netze ueberschneiden.
func cidrOverlap(a, b string) bool {
	_, na, err1 := net.ParseCIDR(strings.TrimSpace(a))
	_, nb, err2 := net.ParseCIDR(strings.TrimSpace(b))
	if err1 != nil || err2 != nil || na == nil || nb == nil {
		return false
	}
	return na.Contains(nb.IP) || nb.Contains(na.IP)
}

// localOverlap nennt eine lokale Schnittstelle, deren Netz das uebergebene
// ueberschneidet. Ein /24 auf der Hub-Schnittstelle legt dieses Netz auf den
// Tunnel — liegt dort das LAN der Maschine, ist es danach nicht mehr erreichbar.
func localOverlap(subnet string) string {
	subnet = strings.TrimSpace(subnet)
	if subnet == "" {
		return ""
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok || ipnet.IP.To4() == nil {
				continue
			}
			if cidrOverlap(subnet, ipnet.String()) {
				return fmt.Sprintf("%s (%s)", ifc.Name, ipnet.String())
			}
		}
	}
	return ""
}

// ---------------------------------------------------------------- gemeinsame Logik

// networkSpec beschreibt ein neues oder zu aenderndes Netz. Leere Felder
// bedeuten "unveraendert" (update) bzw. "Standard" (create).
type networkSpec struct {
	Name       string
	Kind       string
	Subnet     string
	Endpoint   string
	HubAddress string
	Port       int
}

// create legt ein Netz an. Bei kind=hub entstehen Schluessel und, wenn nicht
// angegeben, die Hub-Adresse aus dem Subnetz.
func (f *Fleet) create(spec networkSpec) (*Hub, error) {
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		return nil, errors.New("Name fehlt")
	}
	if _, err := f.net(name); err == nil {
		return nil, fmt.Errorf("Netz %q gibt es schon", name)
	}
	kind := strings.ToLower(strings.TrimSpace(spec.Kind))
	if kind == "" {
		kind = "hub"
	}
	n := Hub{Name: name, Kind: kind}
	switch kind {
	case "hub":
		if strings.TrimSpace(spec.Subnet) == "" {
			return nil, errors.New("Subnetz fehlt (z. B. 198.51.100.0/24)")
		}
		n.Subnet = strings.TrimSpace(spec.Subnet)
		for _, other := range f.Networks {
			if strings.TrimSpace(other.Subnet) == "" {
				continue
			}
			if cidrOverlap(n.Subnet, other.Subnet) {
				return nil, fmt.Errorf("Subnetz %s ueberschneidet sich mit Netz %q (%s)",
					n.Subnet, other.Name, other.Subnet)
			}
		}
		n.ListenPort = spec.Port
		if n.ListenPort == 0 {
			n.ListenPort = 51820
		}
		n.Endpoint = strings.TrimSpace(spec.Endpoint)
		priv, _, err := newKeyPair()
		if err != nil {
			return nil, fmt.Errorf("Schluessel: %w", err)
		}
		n.PrivateKey = priv
		if strings.TrimSpace(spec.HubAddress) != "" {
			n.HubAddress = strings.TrimSpace(spec.HubAddress)
		} else if addr, err := firstUsable(n.Subnet); err == nil {
			n.HubAddress = addr
		}
	case "router":
		n.Subnet = strings.TrimSpace(spec.Subnet)
		n.Endpoint = strings.TrimSpace(spec.Endpoint)
		n.ListenPort = spec.Port
	default:
		return nil, fmt.Errorf("Art muss hub oder router sein, nicht %q", kind)
	}
	f.Networks = append(f.Networks, n)
	out := &f.Networks[len(f.Networks)-1]
	return out, nil
}

// update aendert ein bestehendes Netz und meldet, was sich geaendert hat.
func (f *Fleet) update(name string, spec networkSpec) (*Hub, []string, error) {
	n, err := f.net(name)
	if err != nil {
		return nil, nil, err
	}
	var changes []string
	if spec.Port > 0 && spec.Port != n.ListenPort {
		old := n.ListenPort
		changes = append(changes, fmt.Sprintf("Port %d -> %d", old, spec.Port))
		n.ListenPort = spec.Port
		// Den Endpunkt mitziehen, solange er auf dem alten Port stand —
		// sonst schickt das naechste Bundle die Rechner an die falsche Tuer.
		if ep := strings.TrimSpace(n.Endpoint); ep != "" && old > 0 {
			if host, portStr, err := net.SplitHostPort(ep); err == nil && portStr == fmt.Sprint(old) {
				n.Endpoint = net.JoinHostPort(host, fmt.Sprint(spec.Port))
				changes = append(changes, "Endpunkt "+n.Endpoint)
			}
		}
	}
	if v := strings.TrimSpace(spec.Endpoint); v != "" && v != n.Endpoint {
		changes = append(changes, "Endpunkt "+v)
		n.Endpoint = v
	}
	if v := strings.TrimSpace(spec.Subnet); v != "" && v != n.Subnet {
		changes = append(changes, "Subnetz "+v)
		n.Subnet = v
	}
	if v := strings.ToLower(strings.TrimSpace(spec.Kind)); v != "" && v != n.Kind {
		if v != "hub" && v != "router" {
			return nil, nil, errors.New("Art muss hub oder router sein")
		}
		changes = append(changes, "Art "+v)
		n.Kind = v
	}
	return n, changes, nil
}

// remove loescht ein Netz; das letzte bleibt, Peer-Netze nur mit force.
func (f *Fleet) remove(name string, force bool) error {
	if len(f.Networks) < 2 {
		return errors.New("das letzte Netz bleibt — es wird nicht entfernt")
	}
	for i := range f.Networks {
		if strings.EqualFold(f.Networks[i].Name, name) {
			if len(f.Networks[i].Peers) > 0 && !force {
				return fmt.Errorf("Netz %q hat %d Peers — mit force entfernen", f.Networks[i].Name, len(f.Networks[i].Peers))
			}
			f.Networks = append(f.Networks[:i], f.Networks[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("unbekanntes Netz %q", name)
}

// summary liefert die Kurzform eines Netzes fuer API und Anzeige.
func (h *Hub) summary() map[string]any {
	peers := 0
	for _, p := range h.Peers {
		if !p.Revoked {
			peers++
		}
	}
	out := map[string]any{
		"name": h.Name, "kind": h.Kind, "subnet": h.Subnet, "hub_address": h.HubAddress,
		"listen_port": h.ListenPort, "endpoint": h.Endpoint, "peers": peers,
	}
	if h.Kind == "hub" && h.ListenPort > 0 {
		out["router_forward"] = fmt.Sprintf("UDP %d auf die Hub-Adresse", h.ListenPort)
	}
	return out
}

// ---------------------------------------------------------------- Kommando

func cmdNetwork(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, networkUsage)
		return 2
	}
	switch args[0] {
	case "list", "ls":
		return netList(args[1:])
	case "show":
		return netShow(args[1:])
	case "add":
		return netAdd(args[1:])
	case "set":
		return netSet(args[1:])
	case "remove", "rm", "delete":
		return netRemove(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unbekanntes network-Kommando %q\n\n", args[0])
		fmt.Fprint(os.Stderr, networkUsage)
		return 2
	}
}

const networkUsage = `sesame-hub network — Tunnel-Netze verwalten

  sesame-hub network list   [--config hub.json]
  sesame-hub network show   --name <netz> [--config hub.json]
  sesame-hub network add    --name <netz> [--kind hub|router] [--subnet 198.51.100.0/24]
                            [--port 51820] [--endpoint host:port] [--config hub.json]
  sesame-hub network set    --name <netz> [--port 51821] [--endpoint host:port]
                            [--subnet …] [--kind hub|router] [--config hub.json]
  sesame-hub network remove --name <netz> [--config hub.json]

Ein Netz mit kind=router bezieht seinen Tunnel aus dem Router (import einer
.conf); ein Netz mit kind=hub ist ein eigener WireGuard-Server, dessen Port im
Router freigegeben werden muss.
`

func netList(args []string) int {
	fs := flag.NewFlagSet("network list", flag.ExitOnError)
	cfg := fs.String("config", "hub.json", "hub config path")
	_ = fs.Parse(args)

	f, err := loadFleet(*cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	fmt.Printf("%-12s %-7s %-16s %-6s %-28s %s\n", "Netz", "Art", "Subnetz", "Port", "Endpunkt", "Peers")
	for _, n := range f.Networks {
		port := "-"
		if n.ListenPort > 0 {
			port = fmt.Sprint(n.ListenPort)
		}
		endpoint := n.Endpoint
		if endpoint == "" {
			endpoint = "-"
		}
		subnet := n.Subnet
		if subnet == "" {
			subnet = "(Router)"
		}
		fmt.Printf("%-12s %-7s %-16s %-6s %-28s %d\n", n.Name, n.Kind, subnet, port, endpoint, len(n.Peers))
	}
	if len(f.Networks) == 1 {
		fmt.Println("\nHinweis: eine Datei mit einem Netz bleibt in der alten Form; ab zwei Netzen " +
			"schreibt der Hub die networks-Form (braucht Hub >= 0.8.16).")
	}
	return 0
}

func netShow(args []string) int {
	fs := flag.NewFlagSet("network show", flag.ExitOnError)
	cfg := fs.String("config", "hub.json", "hub config path")
	name := fs.String("name", "", "Netzname (leer = erstes)")
	_ = fs.Parse(args)

	f, err := loadFleet(*cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	n, err := f.net(*name)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	fmt.Printf("Netz      : %s (%s)\n", n.Name, n.Kind)
	fmt.Printf("Subnetz   : %s\n", orDash(n.Subnet))
	fmt.Printf("Hub-Adresse: %s\n", orDash(n.HubAddress))
	fmt.Printf("Port      : %d\n", n.ListenPort)
	fmt.Printf("Endpunkt  : %s\n", orDash(n.Endpoint))
	fmt.Printf("MTU       : %d\n", n.mtu())
	fmt.Printf("Peers     : %d\n", len(n.Peers))
	for _, p := range n.Peers {
		state := ""
		if p.Revoked {
			state = " (gesperrt)"
		}
		fmt.Printf("   %-14s %-20s %s%s\n", p.Name, p.Address, p.Role, state)
	}
	if n.Kind == "hub" && n.ListenPort > 0 {
		fmt.Printf("\nRouter-Freigabe: UDP %d auf die Hub-Adresse weiterleiten.\n", n.ListenPort)
	}
	return 0
}

func netAdd(args []string) int {
	fs := flag.NewFlagSet("network add", flag.ExitOnError)
	cfg := fs.String("config", "hub.json", "hub config path")
	name := fs.String("name", "", "Netzname (erforderlich)")
	kind := fs.String("kind", "hub", "hub oder router")
	subnet := fs.String("subnet", "", "Subnetz, z. B. 198.51.100.0/24")
	port := fs.Int("port", 51820, "WireGuard-Port des Hubs (kind=hub)")
	endpoint := fs.String("endpoint", "", "oeffentlicher Endpunkt host:port (kind=hub)")
	hubAddr := fs.String("hub-address", "", "Hub-Adresse im Subnetz (Standard: erste nutzbare)")
	_ = fs.Parse(args)

	f, err := loadFleet(*cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	n, err := f.create(networkSpec{Name: *name, Kind: *kind, Subnet: *subnet,
		Endpoint: *endpoint, HubAddress: *hubAddr, Port: *port})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	if err := saveFleet(*cfg, f); err != nil {
		fmt.Fprintf(os.Stderr, "error: speichern: %v\n", err)
		return 1
	}
	fmt.Printf("Netz %q angelegt (%s).\n", n.Name, n.Kind)
	if n.Kind == "hub" {
		fmt.Printf("Router-Freigabe noetig: UDP %d auf die Hub-Adresse.\n", n.ListenPort)
		if clash := localOverlap(n.Subnet); clash != "" {
			fmt.Fprintf(os.Stderr, "Warnung: %s ueberschneidet hier die lokale Schnittstelle %s — auf der Hub-Maschine waere das LAN danach nicht mehr direkt erreichbar.\n",
				n.Subnet, clash)
		}
	}
	if len(f.Networks) > 1 && f.legacy {
		fmt.Println("Achtung: ab jetzt steht die networks-Form in der Datei — der laufende Hub muss >= 0.8.16 sein.")
	}
	return 0
}

func netSet(args []string) int {
	fs := flag.NewFlagSet("network set", flag.ExitOnError)
	cfg := fs.String("config", "hub.json", "hub config path")
	name := fs.String("name", "", "Netzname (erforderlich)")
	port := fs.Int("port", 0, "neuer WireGuard-Port (0 = unveraendert)")
	endpoint := fs.String("endpoint", "", "neuer Endpunkt host:port")
	subnet := fs.String("subnet", "", "neues Subnetz")
	kind := fs.String("kind", "", "hub oder router")
	_ = fs.Parse(args)

	if strings.TrimSpace(*name) == "" {
		fmt.Fprintln(os.Stderr, "error: --name ist erforderlich")
		return 2
	}
	f, err := loadFleet(*cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	n, changes, err := f.update(*name, networkSpec{Port: *port, Endpoint: *endpoint,
		Subnet: *subnet, Kind: *kind})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	if len(changes) == 0 {
		fmt.Println("nichts zu aendern")
		return 0
	}
	if err := saveFleet(*cfg, f); err != nil {
		fmt.Fprintf(os.Stderr, "error: speichern: %v\n", err)
		return 1
	}
	fmt.Printf("Netz %q geaendert: %s\n", n.Name, strings.Join(changes, ", "))
	if n.Kind == "hub" && n.ListenPort > 0 {
		fmt.Printf("Router-Freigabe anpassen: UDP %d auf die Hub-Adresse.\n", n.ListenPort)
		fmt.Println("Hinweis: Peers bekommen den neuen Endpunkt erst mit einem neu ausgestellten Bundle.")
	}
	return 0
}

func netRemove(args []string) int {
	fs := flag.NewFlagSet("network remove", flag.ExitOnError)
	cfg := fs.String("config", "hub.json", "hub config path")
	name := fs.String("name", "", "Netzname (erforderlich)")
	force := fs.Bool("force", false, "auch mit Peers entfernen")
	_ = fs.Parse(args)

	if strings.TrimSpace(*name) == "" {
		fmt.Fprintln(os.Stderr, "error: --name ist erforderlich")
		return 2
	}
	f, err := loadFleet(*cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	if err := f.remove(*name, *force); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	if err := saveFleet(*cfg, f); err != nil {
		fmt.Fprintf(os.Stderr, "error: speichern: %v\n", err)
		return 1
	}
	fmt.Printf("Netz %q entfernt. Verbleibend: %s\n", *name, strings.Join(f.names(), ", "))
	return 0
}

// ---------------------------------------------------------------- Helfer

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// firstUsable liefert die erste nutzbare Adresse eines Subnetzes als /32.
func firstUsable(subnet string) (string, error) {
	_, network, err := net.ParseCIDR(subnet)
	if err != nil {
		return "", fmt.Errorf("Subnetz %q: %w", subnet, err)
	}
	ones, bits := network.Mask.Size()
	if bits-ones < 2 {
		return "", fmt.Errorf("Subnetz %s ist zu klein", subnet)
	}
	ip := make(net.IP, len(network.IP))
	copy(ip, network.IP)
	ip[len(ip)-1]++
	return ip.String() + "/32", nil
}
