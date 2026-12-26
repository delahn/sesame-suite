// sesame-hub — the server side of sesame.
//
// A hub owns the WireGuard side of a fleet: it keeps the address plan, issues
// per-machine credentials as sealed bundles, and terminates the tunnel. The
// client binary (sesame) only ever reads such a bundle — it never talks to the
// hub's API, which keeps the trust model simple: possession of the bundle is
// the authorisation.
package main

import (
	"bufio"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"
)

const (
	version   = "0.8.38"
	magic     = "SESAME1"
	argonTime = 3
	argonMem  = 64 * 1024
	argonPar  = 4
	keyLen    = 32
)

// ---------------------------------------------------------------- config

type Peer struct {
	Name      string `json:"name"`
	PublicKey string `json:"public_key"`
	Address   string `json:"address"`
	Role      string `json:"role,omitempty"`
	// Wake ist der Name der Weckmarke im Tauschordner (z. B. "weckruf-worker").
	// Fehlt sie, heisst sie weckruf-<name>.
	Wake    string `json:"wake,omitempty"`
	Created string `json:"created,omitempty"`
	Revoked bool   `json:"revoked,omitempty"`
}

type Hub struct {
	Version    int      `json:"version"`
	Name       string   `json:"name"`
	Kind       string   `json:"kind,omitempty"` // "router" oder "hub"
	Subnet     string   `json:"subnet"`
	HubAddress string   `json:"hub_address"`
	ListenPort int      `json:"listen_port"`
	Endpoint   string   `json:"endpoint"`
	PrivateKey string   `json:"private_key"`
	MTU        int      `json:"mtu,omitempty"`
	SSHKeys    []string `json:"ssh_authorized_keys,omitempty"`
	Peers      []Peer   `json:"peers"`
}

func (h *Hub) mtu() int {
	if h.MTU > 0 {
		return h.MTU
	}
	return 1420
}

func (h *Hub) iface() string {
	if runtime.GOOS == "windows" {
		return "SesameHub"
	}
	return "sesame-hub"
}

// nextAddress returns the lowest free host address in the subnet, skipping the
// hub itself and anything already taken.
func (h *Hub) nextAddress() (string, error) {
	_, network, err := net.ParseCIDR(h.Subnet)
	if err != nil {
		return "", fmt.Errorf("bad subnet %q: %w", h.Subnet, err)
	}
	used := map[string]bool{}
	for _, p := range h.Peers {
		if p.Revoked {
			continue
		}
		if a, _, err := net.ParseCIDR(p.Address); err == nil {
			used[a.String()] = true
		}
	}
	hubIP, _, _ := net.ParseCIDR(h.HubAddress)
	used[hubIP.String()] = true

	ones, bits := network.Mask.Size()
	hostBits := bits - ones
	if hostBits < 3 {
		return "", fmt.Errorf("subnet %s is too small for a fleet", h.Subnet)
	}
	start := make(net.IP, len(network.IP))
	copy(start, network.IP)
	for n := 10; n < 1<<hostBits; n++ { // .10 upward: leave .1-.9 for infrastructure
		ip4 := make(net.IP, len(start))
		copy(ip4, start)
		ip4[len(ip4)-2] |= byte(n >> 8)
		ip4[len(ip4)-1] |= byte(n)
		if !network.Contains(ip4) || used[ip4.String()] {
			continue
		}
		if ip4[len(ip4)-1] == 255 {
			continue
		}
		return ip4.String() + "/32", nil
	}
	return "", errors.New("subnet exhausted")
}

func loadHub(path string) (*Hub, error) {
	// Ein Netz lesen: in einer Datei mit mehreren Netzen das per
	// SESAME_NETWORK gewaehlte, sonst das erste. Alle bestehenden Kommandos
	// (peer, import, api, serve) arbeiten damit weiter auf genau einem Netz.
	f, err := loadFleet(path)
	if err != nil {
		return nil, err
	}
	h, err := f.net(os.Getenv("SESAME_NETWORK"))
	if err != nil {
		return nil, err
	}
	out := *h
	return &out, nil
}

func saveHub(path string, h *Hub) error {
	// Zurueckschreiben in die Netz-Ebene: nur das passende Netz ersetzen,
	// die anderen bleiben erhalten.
	f, err := loadFleet(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		f = &Fleet{Version: 2, Networks: []Hub{*h}}
		return saveFleet(path, f)
	}
	replaced := false
	for i := range f.Networks {
		if strings.EqualFold(f.Networks[i].Name, h.Name) {
			f.Networks[i] = *h
			replaced = true
			break
		}
	}
	if !replaced {
		if len(f.Networks) == 0 {
			f.Networks = append(f.Networks, *h)
		} else {
			f.Networks[0] = *h
		}
	}
	return saveFleet(path, f)
}

func readFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	for _, bom := range [][]byte{{0xEF, 0xBB, 0xBF}} { // PowerShell/Notepad
		if len(b) >= len(bom) && string(b[:len(bom)]) == string(bom) {
			b = b[len(bom):]
		}
	}
	return b, nil
}

// ---------------------------------------------------------------- sealing

// The bundle format is byte-for-byte the one sesame reads: magic line,
// argon2id header, XChaCha20-Poly1305 with the header as AAD.
type header struct {
	KDF     string `json:"kdf"`
	Alg     string `json:"alg"`
	Time    int    `json:"time"`
	Memory  int    `json:"memory"`
	Threads int    `json:"threads"`
	Salt    string `json:"salt"`
}

func deriveKey(pass string, h header) []byte {
	salt, _ := base64.StdEncoding.DecodeString(h.Salt)
	return argon2.IDKey([]byte(pass), salt, uint32(h.Time), uint32(h.Memory), uint8(h.Threads), keyLen)
}

func seal(plain []byte, pass string) ([]byte, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	h := header{KDF: "argon2id", Alg: "xchacha20poly1305", Time: argonTime,
		Memory: argonMem, Threads: argonPar, Salt: base64.StdEncoding.EncodeToString(salt)}
	hb, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.NewX(deriveKey(pass, h))
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte(magic+"\n"), hb...)
	out = append(out, '\n')
	out = append(out, nonce...)
	out = append(out, aead.Seal(nil, nonce, plain, hb)...)
	return out, nil
}

// ---------------------------------------------------------------- client bundle

// clientConfig mirrors the schema sesame consumes.
type clientConfig struct {
	Version   int    `json:"version"`
	Name      string `json:"name"`
	WireGuard struct {
		PrivateKey string   `json:"private_key"`
		Address    []string `json:"address"`
		Only       []string `json:"only,omitempty"`
		MTU        int      `json:"mtu,omitempty"`
		Peers      []struct {
			PublicKey           string   `json:"public_key"`
			Endpoint            string   `json:"endpoint"`
			AllowedIPs          []string `json:"allowed_ips"`
			PersistentKeepalive int      `json:"persistent_keepalive,omitempty"`
		} `json:"peers"`
	} `json:"wireguard"`
	SSH struct {
		Enable         bool     `json:"enable"`
		Port           int      `json:"port,omitempty"`
		AuthorizedKeys []string `json:"authorized_keys"`
	} `json:"ssh"`
	Agent struct {
		Name string `json:"name"`
		Hub  string `json:"hub,omitempty"`
	} `json:"agent"`
}

func newKeyPair() (privB64, pubB64 string, err error) {
	curve := ecdh.X25519()
	priv, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(priv.Bytes()),
		base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()), nil
}

// ---------------------------------------------------------------- passphrase

func passphrase(flagFile, env string) (string, error) {
	if p := os.Getenv(env); p != "" {
		return p, nil
	}
	if p := os.Getenv("SESAME_PASSPHRASE"); p != "" {
		return p, nil
	}
	if flagFile != "" {
		b, err := os.ReadFile(flagFile)
		if err != nil {
			return "", err
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		fmt.Fprint(os.Stderr, "passphrase: ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		fmt.Fprintln(os.Stderr)
		return strings.TrimRight(line, "\r\n"), nil
	}
	return "", errors.New("no passphrase (--passphrase-file, $SESAME_SEAL_PASSPHRASE or a terminal)")
}

// ---------------------------------------------------------------- commands

// keyList collects a repeatable string flag.
type keyList []string

func (k *keyList) String() string { return strings.Join(*k, ", ") }
func (k *keyList) Set(v string) error {
	v = strings.TrimSpace(v)
	if v != "" {
		*k = append(*k, v)
	}
	return nil
}

func cmdInit(args []string) int {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	name := fs.String("name", "fleet", "hub name")
	subnet := fs.String("subnet", "10.88.0.0/24", "fleet subnet")
	listen := fs.Int("port", 51820, "WireGuard listen port")
	endpoint := fs.String("endpoint", "", "public host:port clients dial (required)")
	hubAddr := fs.String("hub-address", "", "hub address inside the subnet (default: first usable)")
	out := fs.String("out", "hub.json", "hub config path")
	keyFile := fs.String("ssh-key-file", "", "file with the operator public key(s) to authorise")
	var keys keyList
	fs.Var(&keys, "ssh-key", "operator public key to authorise (repeatable)")
	_ = fs.Parse(args)

	if *endpoint == "" {
		fmt.Fprintln(os.Stderr, "error: --endpoint is required, e.g. --endpoint vpn.example.com:51820")
		return 2
	}
	_, network, err := net.ParseCIDR(*subnet)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error: bad --subnet:", err)
		return 2
	}
	if *hubAddr == "" {
		h := make(net.IP, len(network.IP))
		copy(h, network.IP)
		h[len(h)-1] |= 1
		*hubAddr = fmt.Sprintf("%s/%d", h.String(), maskOnes(network))
	}
	priv, pub, err := newKeyPair()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	allKeys := []string(keys)
	if *keyFile != "" {
		b, err := os.ReadFile(*keyFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 2
		}
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			allKeys = append(allKeys, line)
		}
	}
	h := Hub{Version: 1, Name: *name, Subnet: *subnet, HubAddress: *hubAddr,
		ListenPort: *listen, Endpoint: *endpoint, PrivateKey: priv, MTU: 1420,
		SSHKeys: allKeys}
	if err := saveHub(*out, &h); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	fmt.Printf("hub written: %s\n", *out)
	fmt.Printf("  name       : %s\n", h.Name)
	fmt.Printf("  subnet     : %s   hub %s\n", h.Subnet, h.HubAddress)
	fmt.Printf("  endpoint   : %s\n", h.Endpoint)
	fmt.Printf("  public key : %s   (give this to nobody, it is in every bundle)\n", pub)
	if len(h.SSHKeys) == 0 {
		fmt.Printf("  warning    : no SSH keys — bundles will not enable SSH access (\n")
		fmt.Printf("               add them with: sesame-hub init … --ssh-key \"ssh-ed25519 …\"\n")
	} else {
		fmt.Printf("  ssh keys   : %d\n", len(h.SSHKeys))
	}
	fmt.Printf("  next step  : sesame-hub peer add --name <machine>\n")
	return 0
}

func maskOnes(n *net.IPNet) int {
	ones, _ := n.Mask.Size()
	return ones
}

func cmdPeer(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: sesame-hub peer add|list|revoke …")
		return 2
	}
	switch args[0] {
	case "add":
		return peerAdd(args[1:])
	case "list":
		return peerList(args[1:])
	case "revoke":
		return peerRevoke(args[1:])
	}
	fmt.Fprintln(os.Stderr, "unknown peer subcommand:", args[0])
	return 2
}

func peerAdd(args []string) int {
	fs := flag.NewFlagSet("peer add", flag.ExitOnError)
	cfg := fs.String("config", "hub.json", "hub config")
	name := fs.String("name", "", "machine name (required)")
	role := fs.String("role", "", "free-form label, e.g. windows/macos/nas")
	address := fs.String("address", "", "fixed address, default: next free")
	out := fs.String("out", "", "sealed bundle path (default <name>.sesame)")
	pf := fs.String("passphrase-file", "", "passphrase for the bundle")
	sshPort := fs.Int("ssh-port", 22, "ssh port the client should expose")
	noSSH := fs.Bool("no-ssh", false, "do not enable the SSH server on the client")
	_ = fs.Parse(args)

	if *name == "" {
		fmt.Fprintln(os.Stderr, "error: --name is required")
		return 2
	}
	h, err := loadHub(*cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	for _, p := range h.Peers {
		if p.Name == *name && !p.Revoked {
			fmt.Fprintf(os.Stderr, "error: peer %q already exists (revoke it first)\n", *name)
			return 2
		}
	}
	addr := *address
	if addr == "" {
		if strings.TrimSpace(h.Subnet) == "" {
			fmt.Fprintf(os.Stderr, "error: Netz %q bezieht seine Adressen vom Router — bitte --address angeben\n", h.Name)
			fmt.Fprintln(os.Stderr, "       oder den Peer mit 'sesame-hub import --wg ….conf' anlegen.")
			return 2
		}
		if addr, err = h.nextAddress(); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
	}
	priv, pub, err := newKeyPair()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	if !*noSSH && len(h.SSHKeys) == 0 {
		fmt.Fprintln(os.Stderr, "error: hub has no SSH keys configured, so the bundle would enable SSH without a login.")
		fmt.Fprintln(os.Stderr, "       fix: sesame-hub init … --ssh-key \"ssh-ed25519 AAAA… operator@hub\"")
		fmt.Fprintln(os.Stderr, "       or:  sesame-hub peer add --name", *name, "--no-ssh")
		return 2
	}
	pass, err := passphrase(*pf, "SESAME_SEAL_PASSPHRASE")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	if len(pass) < 8 {
		fmt.Fprintln(os.Stderr, "error: passphrase needs at least 8 characters")
		return 2
	}

	var c clientConfig
	c.Version = 1
	c.Name = *name
	c.WireGuard.PrivateKey = priv
	c.WireGuard.Address = []string{addr}
	c.WireGuard.MTU = h.mtu()
	c.WireGuard.Peers = append(c.WireGuard.Peers, struct {
		PublicKey           string   `json:"public_key"`
		Endpoint            string   `json:"endpoint"`
		AllowedIPs          []string `json:"allowed_ips"`
		PersistentKeepalive int      `json:"persistent_keepalive,omitempty"`
	}{PublicKey: publicOfHexOrB64(h.PrivateKey), Endpoint: h.Endpoint,
		AllowedIPs: []string{h.Subnet}, PersistentKeepalive: 25})
	c.SSH.Enable = !*noSSH
	c.SSH.Port = *sshPort
	c.SSH.AuthorizedKeys = append([]string{}, h.SSHKeys...)
	c.Agent.Name = *name

	plain, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	blob, err := seal(plain, pass)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	path := *out
	if path == "" {
		path = *name + ".sesame"
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}

	h.Peers = append(h.Peers, Peer{Name: *name, PublicKey: pub, Address: addr,
		Role: *role, Created: time.Now().Format(time.RFC3339)})
	if err := saveHub(*cfg, h); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}

	fmt.Printf("peer %s\n", *name)
	fmt.Printf("  address : %s\n", addr)
	fmt.Printf("  public  : %s\n", pub)
	fmt.Printf("  bundle  : %s (%d bytes, passphrase required)\n", path, len(blob))
	fmt.Println("\ncopy the bundle to the machine and run:")
	fmt.Printf("  sesame up --config %s --json\n", filepath.Base(path))
	return 0
}

// publicOfHexOrB64 derives the public key from a base64 private key.
func publicOfHexOrB64(privB64 string) string {
	raw, err := base64.StdEncoding.DecodeString(privB64)
	if err != nil || len(raw) != 32 {
		return ""
	}
	priv, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes())
}

func peerList(args []string) int {
	fs := flag.NewFlagSet("peer list", flag.ExitOnError)
	cfg := fs.String("config", "hub.json", "hub config")
	asJSON := fs.Bool("json", false, "machine readable")
	_ = fs.Parse(args)
	h, err := loadHub(*cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	if *asJSON {
		b, _ := json.MarshalIndent(h.Peers, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Printf("%-16s %-18s %-10s %-8s %s\n", "NAME", "ADDRESS", "ROLE", "STATE", "PUBLIC KEY")
	for _, p := range h.Peers {
		state := "active"
		if p.Revoked {
			state = "revoked"
		}
		fmt.Printf("%-16s %-18s %-10s %-8s %s\n", p.Name, p.Address, p.Role, state, p.PublicKey)
	}
	return 0
}

func peerRevoke(args []string) int {
	fs := flag.NewFlagSet("peer revoke", flag.ExitOnError)
	cfg := fs.String("config", "hub.json", "hub config")
	name := fs.String("name", "", "peer name")
	_ = fs.Parse(args)
	h, err := loadHub(*cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	found := false
	for i := range h.Peers {
		if h.Peers[i].Name == *name {
			h.Peers[i].Revoked = true
			found = true
		}
	}
	if !found {
		fmt.Fprintf(os.Stderr, "error: no peer %q\n", *name)
		return 2
	}
	if err := saveHub(*cfg, h); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	fmt.Printf("revoked %s — restart the hub to drop the session\n", *name)
	return 0
}

// cmdImport takes a WireGuard configuration exported by a router (a FRITZ!Box
// writes exactly this INI format), adds a freshly generated SSH identity and
// emits two artefacts: the sealed bundle for the machine and the private key
// for the operator.
func cmdImport(args []string) int {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	wgPath := fs.String("wg", "", "WireGuard .conf exported by the router (required)")
	name := fs.String("name", "", "machine name (default: file name)")
	role := fs.String("role", "", "free-form label")
	out := fs.String("out", "", "sealed bundle path (default <name>.sesame)")
	idOut := fs.String("identity-out", "", "private SSH key path (default <name>_ed25519)")
	sshPort := fs.Int("ssh-port", 22, "ssh port on the machine")
	noSSH := fs.Bool("no-ssh", false, "do not enable the SSH server")
	only := fs.String("only", "", "targets routed through the tunnel, comma separated")
	hubURL := fs.String("hub", "", "hub API base URL the client beats to (e.g. http://<hub>:8080)")
	cfg := fs.String("config", "hub.json", "hub config (used for its peer list)")
	pf := fs.String("passphrase-file", "", "passphrase for the bundle")
	_ = fs.Parse(args)

	if *wgPath == "" {
		fmt.Fprintln(os.Stderr, "usage: sesame-hub import --wg fritzbox.conf [--name pc1]")
		return 2
	}
	wg, err := parseWGConf(*wgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	// Die Router vergibt /24 fuer den Client — auf dem Zielrechner legt das das
	// ganze Netz auf den Tunnel und entfuehrt unterwegs ggf. das Heimnetz.
	// Punkt-zu-Punkt bleibt /32 (bzw. /128); steuern tut AllowedIPs.
	wg.Address = normalizeClientAddrs(wg.Address)
	machine := *name
	if machine == "" {
		base := filepath.Base(*wgPath)
		machine = strings.TrimSuffix(base, filepath.Ext(base))
	}

	// SSH identity for this machine: generated here, public part into the
	// bundle, private part into a file the operator keeps.
	var pubKey string
	keyPath := *idOut
	if keyPath == "" {
		keyPath = machine + "_ed25519"
	}
	if !*noSSH {
		if _, err := exec.LookPath("ssh-keygen"); err != nil {
			fmt.Fprintln(os.Stderr, "error: ssh-keygen is needed to create the identity")
			return 2
		}
		_ = os.Remove(keyPath)
		_ = os.Remove(keyPath + ".pub")
		if out, err := run("ssh-keygen", "-t", "ed25519", "-N", "", "-C", machine+"@sesame-hub", "-f", keyPath); err != nil {
			fmt.Fprintln(os.Stderr, "error: ssh-keygen:", err, firstLine(out))
			return 1
		}
		pubRaw, err := os.ReadFile(keyPath + ".pub")
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
		pubKey = strings.TrimSpace(string(pubRaw))
		_ = os.Chmod(keyPath, 0o600)
	}

	pass, err := passphrase(*pf, "SESAME_SEAL_PASSPHRASE")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	if len(pass) < 8 {
		fmt.Fprintln(os.Stderr, "error: passphrase needs at least 8 characters")
		return 2
	}

	var c clientConfig
	c.Version = 1
	c.Name = machine
	c.WireGuard.PrivateKey = wg.PrivateKey
	c.WireGuard.Address = wg.Address
	c.WireGuard.MTU = wg.MTU
	if c.WireGuard.MTU == 0 {
		c.WireGuard.MTU = 1420
	}
	for _, p := range wg.Peers {
		c.WireGuard.Peers = append(c.WireGuard.Peers, struct {
			PublicKey           string   `json:"public_key"`
			Endpoint            string   `json:"endpoint"`
			AllowedIPs          []string `json:"allowed_ips"`
			PersistentKeepalive int      `json:"persistent_keepalive,omitempty"`
		}{PublicKey: p.PublicKey, Endpoint: p.Endpoint, AllowedIPs: p.AllowedIPs,
			PersistentKeepalive: p.PersistentKeepalive})
	}
	c.SSH.Enable = !*noSSH
	c.SSH.Port = *sshPort
	c.SSH.AuthorizedKeys = []string{}
	if pubKey != "" {
		c.SSH.AuthorizedKeys = []string{pubKey}
	}
	c.Agent.Name = machine
	// Only a URL the client can reach belongs here: the hub's container port
	// is internal to the compose network, so the LAN address goes in.
	if *hubURL != "" {
		u := strings.TrimSpace(*hubURL)
		if !strings.Contains(u, "://") {
			u = "http://" + u
		}
		c.Agent.Hub = strings.TrimRight(u, "/")
	}
	if *only != "" {
		for _, t := range strings.Split(*only, ",") {
			if t = strings.TrimSpace(t); t != "" {
				c.WireGuard.Only = append(c.WireGuard.Only, t)
			}
		}
	}

	plain, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	blob, err := seal(plain, pass)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	path := *out
	if path == "" {
		path = machine + ".sesame"
	}
	if err := os.WriteFile(path, blob, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}

	// Register the peer if a hub config exists, so the inventory stays complete.
	if h, err := loadHub(*cfg); err == nil {
		pub := publicOfHexOrB64(wg.PrivateKey)
		addr := ""
		if len(wg.Address) > 0 {
			addr = wg.Address[0]
		}
		replaced := false
		for i := range h.Peers {
			if h.Peers[i].Name == machine {
				h.Peers[i].PublicKey, h.Peers[i].Address, h.Peers[i].Role = pub, addr, *role
				h.Peers[i].Revoked = false
				replaced = true
			}
		}
		if !replaced {
			h.Peers = append(h.Peers, Peer{Name: machine, PublicKey: pub, Address: addr,
				Role: *role, Created: time.Now().Format(time.RFC3339)})
		}
		if err := saveHub(*cfg, h); err == nil {
			fmt.Printf("registered %s in %s\n", machine, *cfg)
		}
	}

	fmt.Printf("imported %s\n", filepath.Base(*wgPath))
	fmt.Printf("  machine : %s\n", machine)
	fmt.Printf("  address : %s\n", strings.Join(wg.Address, ", "))
	fmt.Printf("  peer    : %s\n", wg.Peers[0].Endpoint)
	fmt.Printf("  bundle  : %s (%d bytes, passphrase required)\n", path, len(blob))
	if pubKey != "" {
		fmt.Printf("  identity: %s  (private key — this is your login, keep it)\n", keyPath)
		fmt.Printf("            public  : %s\n", keyPath+".pub")
	}
	fmt.Println("\non the machine, either of these works:")
	fmt.Printf("  sesame up --config %s\n", filepath.Base(path))
	fmt.Printf("  sesame up --wg %s --ssh-key %s.pub\n", filepath.Base(*wgPath), keyPath)
	return 0
}

// normalizeClientAddrs zieht jede Client-Adresse auf den Host-Praefix (/32 bzw.
// /128) zusammen. IPv6 laeuft ueber seine eigene Bitlen — eine IPv4-Maske ueber
// ein IPv6-Prefix panict.
func normalizeClientAddrs(addrs []string) []string {
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if a = strings.TrimSpace(a); a == "" {
			continue
		}
		if p, err := netip.ParsePrefix(a); err == nil {
			out = append(out, netip.PrefixFrom(p.Addr(), p.Addr().BitLen()).String())
		} else if ip, err := netip.ParseAddr(a); err == nil {
			out = append(out, netip.PrefixFrom(ip, ip.BitLen()).String())
		} else {
			out = append(out, a)
		}
	}
	return out
}

// parseWGConf reads a WireGuard INI file (FRITZ!Box export format).
func parseWGConf(path string) (*wgFile, error) {
	raw, err := readFile(path)
	if err != nil {
		return nil, err
	}
	w := &wgFile{}
	section := ""
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.Trim(line, "[]"))
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		switch section {
		case "interface":
			switch k {
			case "privatekey":
				w.PrivateKey = v
			case "address":
				for _, a := range strings.Split(v, ",") {
					if a = strings.TrimSpace(a); a != "" {
						w.Address = append(w.Address, a)
					}
				}
			case "mtu":
				if n, e := strconv.Atoi(v); e == nil {
					w.MTU = n
				}
			}
		case "peer":
			if w.Peers == nil {
				w.Peers = append(w.Peers, peerFile{})
			}
			p := &w.Peers[len(w.Peers)-1]
			switch k {
			case "publickey":
				if p.PublicKey != "" {
					w.Peers = append(w.Peers, peerFile{})
					p = &w.Peers[len(w.Peers)-1]
				}
				p.PublicKey = v
			case "endpoint":
				p.Endpoint = v
			case "allowedips":
				for _, a := range strings.Split(v, ",") {
					if a = strings.TrimSpace(a); a != "" {
						p.AllowedIPs = append(p.AllowedIPs, a)
					}
				}
			case "persistentkeepalive":
				if n, e := strconv.Atoi(v); e == nil {
					p.PersistentKeepalive = n
				}
			}
		}
	}
	if w.PrivateKey == "" || len(w.Address) == 0 {
		return nil, errors.New("no PrivateKey/Address in [Interface]")
	}
	if len(w.Peers) == 0 || w.Peers[0].PublicKey == "" {
		return nil, errors.New("no [Peer] with a PublicKey")
	}
	return w, nil
}

type peerFile struct {
	PublicKey           string
	Endpoint            string
	AllowedIPs          []string
	PersistentKeepalive int
}

type wgFile struct {
	PrivateKey string
	Address    []string
	MTU        int
	Peers      []peerFile
}

func firstLine(sv string) string {
	if i := strings.IndexByte(sv, '\n'); i >= 0 {
		return sv[:i]
	}
	return sv
}

// ---------------------------------------------------------------- job queue

// A job is one command a worker is asked to run. The hub only stores and hands
// out work — it executes nothing itself, so it needs no TUN and no privileges.
type job struct {
	ID      string   `json:"id"`
	Title   string   `json:"title,omitempty"`
	Command string   `json:"command"`
	Shell   string   `json:"shell,omitempty"` // cmd|sh|powershell; empty = platform default
	Dir     string   `json:"dir,omitempty"`
	Roles   []string `json:"roles,omitempty"` // required roles; empty = any worker
	// Tags sind Rechner-Merkmale, die ein Auftrag verlangen kann. Jeder
	// Rechnername gilt zusaetzlich als eigenes Tag - so erreicht ein Auftrag
	// genau einen bestimmten Rechner ("nur auf worker" = tags ["worker"]).
	Tags []string `json:"tags,omitempty"`
	// Inputs are pulled from the exchange folder into the work dir before the
	// command runs, Outputs are pushed back afterwards.
	Inputs   []string `json:"inputs,omitempty"`
	Outputs  []string `json:"outputs,omitempty"`
	TimeoutS int      `json:"timeout_s,omitempty"`
	// Workflow nennt eine Vorlage im Hub (GET /workflows/<name>.json). Der
	// Worker holt sie ab und rendert sie mit den Parametern darunter — dann muss
	// der Auftrag keine Windows-Pfade und keine Quotes kennen.
	Workflow string `json:"workflow,omitempty"`
	Prompt   string `json:"prompt,omitempty"`
	Negative string `json:"negative,omitempty"`
	// Bild-Eingaben (Dateinamen im Tauschordner): der Worker holt sie, laedt sie
	// in sein ComfyUI und setzt sie als {{image}} usw. in die Vorlage ein.
	Image string `json:"image,omitempty"`
	// Denoise: Stärke der Änderung beim Bild-zu-Bild (0.35 behutsam, 0.8 stark).
	Denoise float64 `json:"denoise,omitempty"`
	// Scale: Vergrößerungsfaktor beim Hochrechnen (2 = doppelt).
	Scale       float64 `json:"scale,omitempty"`
	ImageLeft   string  `json:"image_left,omitempty"`
	ImageBack   string  `json:"image_back,omitempty"`
	ImageRight  string  `json:"image_right,omitempty"`
	ImageTop    string  `json:"image_top,omitempty"`
	ImageBottom string  `json:"image_bottom,omitempty"`
	Width       int     `json:"width,omitempty"`
	Height      int     `json:"height,omitempty"`
	Steps       int     `json:"steps,omitempty"`
	Seed        int64   `json:"seed,omitempty"`
	ComfyURL    string  `json:"comfy_url,omitempty"`
	// Warnings: was bei der Annahme auffiel, aber nicht hart ablehnte — z.B.
	// eine nicht prüfbare needs:-Angabe. Bleibt am Auftrag sichtbar.
	Warnings []string `json:"warnings,omitempty"`
	Status   string   `json:"status"` // queued|running|done|failed|canceled
	Machine  string   `json:"machine,omitempty"`
	Exit     int      `json:"exit"`
	Output   string   `json:"output,omitempty"`
	Error    string   `json:"error,omitempty"`
	Created  string   `json:"created"`
	Started  string   `json:"started,omitempty"`
	Finished string   `json:"finished,omitempty"`
}

const (
	jobStatusQueued   = "queued"
	jobStatusRunning  = "running"
	jobStatusDone     = "done"
	jobStatusFailed   = "failed"
	jobStatusCanceled = "canceled"

	maxJobs        = 500
	maxJobOutput   = 8000
	defaultTimeout = 600
)

// jobStore keeps the queue in one JSON file next to the inventory. Every change
// is written through so a restarted hub hands out the same work again.
type jobStore struct {
	mu   sync.Mutex
	path string
	jobs []job
}

func openJobs(path string) *jobStore {
	s := &jobStore{path: path}
	if path != "" {
		// Gespeichert wird ein Objekt {version, jobs}; genau so muss es auch
		// gelesen werden - ein Unmarshal in die reine Liste scheitert still und
		// die Warteschlange ist nach jedem Neustart leer.
		if b, err := os.ReadFile(path); err == nil {
			var file struct {
				Version int   `json:"version"`
				Jobs    []job `json:"jobs"`
			}
			if err := json.Unmarshal(b, &file); err != nil {
				fmt.Fprintf(os.Stderr, "jobs.json nicht lesbar (%v) - starte mit leerer Warteschlange\n", err)
			} else {
				s.jobs = file.Jobs
			}
		}
	}
	return s
}

func (s *jobStore) saveLocked() error {
	if s.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(struct {
		Version int   `json:"version"`
		Jobs    []job `json:"jobs"`
	}{1, s.jobs}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func newJobID() string {
	buf := make([]byte, 3)
	_, _ = rand.Read(buf)
	return "j" + strconv.FormatInt(time.Now().Unix(), 36) + hex.EncodeToString(buf)
}

func (s *jobStore) submit(j job) (job, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	j.ID, j.Status, j.Created = newJobID(), jobStatusQueued, now
	j.Started, j.Finished, j.Machine, j.Exit, j.Output, j.Error = "", "", "", 0, "", ""
	// Ein Auftrag braucht entweder einen Befehl oder eine Workflow-Vorlage:
	// bei letzterer rendert der Worker im Hub gespeicherte Vorlage mit den
	// Parametern aus dem Auftrag.
	if len(j.Command) == 0 && j.Workflow == "" {
		return j, errors.New("command or workflow required")
	}
	if j.TimeoutS <= 0 {
		j.TimeoutS = defaultTimeout
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs = append(s.jobs, j)
	s.pruneLocked()
	if err := s.saveLocked(); err != nil {
		return j, err
	}
	return j, nil
}

// pruneLocked drops the oldest finished jobs once the queue grows past the cap.
func (s *jobStore) pruneLocked() {
	if len(s.jobs) <= maxJobs {
		return
	}
	keep := make([]job, 0, maxJobs)
	drop := len(s.jobs) - maxJobs
	for _, j := range s.jobs {
		if drop > 0 && j.Status != jobStatusQueued && j.Status != jobStatusRunning {
			drop--
			continue
		}
		keep = append(keep, j)
	}
	s.jobs = keep
}

func (s *jobStore) list(status, machine string, limit int) []job {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]job, 0, len(s.jobs))
	for i := len(s.jobs) - 1; i >= 0; i-- { // newest first
		j := s.jobs[i]
		if status != "" && j.Status != status {
			continue
		}
		if machine != "" && j.Machine != machine {
			continue
		}
		out = append(out, j)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// all liefert die neuesten Aufträge ohne Filter.
func (s *jobStore) all(limit int) []job {
	return s.list("", "", limit)
}

func (s *jobStore) counts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := map[string]int{}
	for _, j := range s.jobs {
		c[j.Status]++
	}
	return c
}

// hasRoles reports whether a worker may take a job: every required role must be
// among the ones the worker announced in its heartbeat.
func hasRoles(required, have []string) bool {
	if len(required) == 0 {
		return true
	}
	set := map[string]bool{}
	for _, r := range have {
		set[strings.ToLower(strings.TrimSpace(r))] = true
	}
	for _, r := range required {
		if !set[strings.ToLower(strings.TrimSpace(r))] {
			return false
		}
	}
	return true
}

// hasTags reports whether a worker may take a tagged job: every required tag
// must be among the worker's tags — and every machine answers to its own name
// as if it carried that tag, so a job can aim at one machine directly.
func hasTags(required []string, machine string, have []string) bool {
	if len(required) == 0 {
		return true
	}
	set := map[string]bool{}
	for _, t := range have {
		set[strings.ToLower(strings.TrimSpace(t))] = true
	}
	set[strings.ToLower(strings.TrimSpace(machine))] = true
	for _, t := range required {
		if !set[strings.ToLower(strings.TrimSpace(t))] {
			return false
		}
	}
	return true
}

// claim hands the oldest matching job to a worker and marks it running, so two
// workers polling at the same moment never get the same job.
func (s *jobStore) claim(machine string, roles, tags []string) (job, bool, error) {
	if machine == "" {
		return job{}, false, errors.New("name required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.jobs {
		j := &s.jobs[i]
		if j.Status != jobStatusQueued || !hasRoles(j.Roles, roles) || !hasTags(j.Tags, machine, tags) {
			continue
		}
		j.Status, j.Machine = jobStatusRunning, machine
		j.Started = time.Now().UTC().Format(time.RFC3339)
		if err := s.saveLocked(); err != nil {
			return job{}, false, err
		}
		return *j, true, nil
	}
	return job{}, false, nil
}

// finish closes a job. Only the worker holding it may report a result, and only
// while it is still running — a late report must not overwrite a cancel.
func (s *jobStore) finish(id, machine string, exit int, output, errText string) (job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.jobs {
		j := &s.jobs[i]
		if j.ID != id {
			continue
		}
		if j.Status != jobStatusRunning {
			return *j, fmt.Errorf("job %s is %s, not running", id, j.Status)
		}
		if machine != "" && j.Machine != machine {
			return *j, fmt.Errorf("job %s belongs to %s", id, j.Machine)
		}
		if len(output) > maxJobOutput {
			output = "…" + output[len(output)-maxJobOutput:]
		}
		j.Exit, j.Output, j.Error = exit, output, errText
		j.Status = jobStatusDone
		if exit != 0 || errText != "" {
			j.Status = jobStatusFailed
		}
		j.Finished = time.Now().UTC().Format(time.RFC3339)
		if err := s.saveLocked(); err != nil {
			return *j, err
		}
		return *j, nil
	}
	return job{}, fmt.Errorf("no job with id %q", id)
}

func (s *jobStore) cancel(id string) (job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.jobs {
		j := &s.jobs[i]
		if j.ID != id {
			continue
		}
		if j.Status != jobStatusQueued && j.Status != jobStatusRunning {
			return *j, fmt.Errorf("job %s is already %s", id, j.Status)
		}
		j.Status = jobStatusCanceled
		j.Finished = time.Now().UTC().Format(time.RFC3339)
		if err := s.saveLocked(); err != nil {
			return *j, err
		}
		return *j, nil
	}
	return job{}, fmt.Errorf("no job with id %q", id)
}

func (s *jobStore) get(id string) (job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.ID == id {
			return j, true
		}
	}
	return job{}, false
}

// ---------------------------------------------------------------- fleet api

// beat is what a client posts so the hub knows it is alive. Clients that cannot
// run sesame keep working too — they are discovered by the TCP probe.
type beat struct {
	Name string `json:"name"`
	// DesktopVersion ist die Fassung der Desktop-EXE (meldet der Desktop beim
	// Start des Kerns mit).
	DesktopVersion string   `json:"desktop_version,omitempty"`
	Roles          []string `json:"roles,omitempty"`
	OS             string   `json:"os,omitempty"`
	Address        string   `json:"address,omitempty"`
	Version        string   `json:"version,omitempty"` // Client-Version
	Desktop        string   `json:"desktop,omitempty"` // Fassung der Desktop-EXE
	// ComfyUIVersion: Fassung der lokalen ComfyUI-Instanz (optional). Gebraucht
	// für needs:comfy>=… aus Vorlagen-Tags; wer nichts meldet, bleibt unbekannt.
	ComfyUIVersion string            `json:"comfyui_version,omitempty"`
	Tags           []string          `json:"tags,omitempty"`
	Tools          map[string]string `json:"tools,omitempty"`
	LastSeen       string            `json:"last_seen,omitempty"`
	// Worker: dieser Prozess holt Auftraege (sesame work). Das UI meldet sich
	// auch, zieht aber nichts.
	Worker bool `json:"worker,omitempty"`
	// WorkerSeen: wann zuletzt ein Worker-Prozess gemeldet hat. Eine Meldung
	// ohne Worker loescht die Marke nicht — sonst wuerde jeder UI-Takt sie
	// ueberschreiben und der Rechner saehe nie "arbeitet".
	WorkerSeen string `json:"worker_seen,omitempty"`
}

// mergeBeat übernimmt eine Meldung in den Bestand.
//
// Zwei Prozesse melden sich je Rechner: die Oberfläche und der Worker. Die
// Oberfläche kennt weder die Desktop-Fassung noch die Tatsache, dass Aufträge
// geholt werden — ihre Meldung darf beides nicht löschen.
func mergeBeat(prev beat, seen bool, b beat) beat {
	if b.DesktopVersion == "" && seen {
		b.DesktopVersion = prev.DesktopVersion
	}
	if b.ComfyUIVersion == "" && seen {
		b.ComfyUIVersion = prev.ComfyUIVersion
	}
	if b.Worker {
		b.WorkerSeen = b.LastSeen
	} else if seen {
		b.WorkerSeen = prev.WorkerSeen
	}
	// Werkzeuge zusammenführen: Oberfläche und Worker melden unterschiedliche
	// Teillisten (die Oberfläche kennt ihren eigenen Pfad, der Worker nicht).
	// Wer seine Meldung zuletzt schickt, darf die andere nicht auslöschen —
	// sonst verliert der Hub den Desktop-Pfad und kann ihn nicht aktualisieren.
	if seen && len(prev.Tools) > 0 {
		merged := make(map[string]string, len(prev.Tools)+len(b.Tools))
		for k, v := range prev.Tools {
			merged[k] = v
		}
		for k, v := range b.Tools {
			if strings.TrimSpace(v) != "" {
				merged[k] = v
			}
		}
		b.Tools = merged
	}
	return b
}

type fleetEntry struct {
	Name    string   `json:"name"`
	Address string   `json:"address"`
	Role    string   `json:"role,omitempty"`
	Roles   []string `json:"roles,omitempty"`
	Version string   `json:"version,omitempty"` // Client-Version
	Desktop string   `json:"desktop,omitempty"` // Fassung der Desktop-EXE
	ComfyUI string   `json:"comfyui_version,omitempty"`
	// Worker sagt, ob dort gerade ein Worker Auftraege holt. Ohne dieses Feld
	// sieht der Hub nur "online" und weiss nicht, ob jemand arbeitet.
	Worker   bool              `json:"worker"`
	Tags     []string          `json:"tags,omitempty"`
	OS       string            `json:"os,omitempty"`
	Online   bool              `json:"online"`
	Source   string            `json:"source"` // "beat" or "probe"
	Tools    map[string]string `json:"tools,omitempty"`
	LastSeen string            `json:"last_seen,omitempty"`
	Error    string            `json:"error,omitempty"`
	Network  string            `json:"network,omitempty"`
}

var (
	beatsMu sync.Mutex
	beats   = map[string]beat{}
)

// probeHost reports whether something accepts TCP on host:port within the timeout.
func probeHost(addr string, port int, timeout time.Duration) (bool, string) {
	host := addr
	if i := strings.IndexByte(host, '/'); i >= 0 {
		host = host[:i]
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false, "keine adresse"
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), timeout)
	if err != nil {
		return false, err.Error()
	}
	_ = conn.Close()
	return true, ""
}

type fleetResponse struct {
	Hub       string           `json:"hub"`
	CheckedAt string           `json:"checked_at"`
	Online    int              `json:"online"`
	Machines  []fleetEntry     `json:"machines"`
	Jobs      map[string]int   `json:"jobs,omitempty"`
	Networks  []map[string]any `json:"networks,omitempty"`
}

var (
	cacheMu sync.RWMutex
	cache   *fleetResponse
)

// buildFleet probes every peer in parallel so a refresh costs one timeout, not N.
func buildFleet(cfgPath, ports string, ttl time.Duration) *fleetResponse {
	f, err := loadFleet(cfgPath)
	if err != nil {
		f = &Fleet{Networks: []Hub{{Name: "hub"}}}
	}
	now := time.Now()

	beatsMu.Lock()
	snapshot := make(map[string]beat, len(beats))
	for k, v := range beats {
		snapshot[k] = v
	}
	beatsMu.Unlock()

	var portList []int
	for _, ps := range strings.Split(ports, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(ps)); err == nil {
			portList = append(portList, n)
		}
	}

	var entries []*fleetEntry
	seen := map[string]bool{}
	var mu sync.Mutex
	var wg sync.WaitGroup

	probe := func(e *fleetEntry, addr string) {
		defer wg.Done()
		var lastErr string
		for _, port := range portList {
			ok, errText := probeHost(addr, port, 1500*time.Millisecond)
			if ok {
				mu.Lock()
				e.Online, e.Error = true, ""
				mu.Unlock()
				return
			}
			lastErr = errText
		}
		mu.Lock()
		e.Error = lastErr
		mu.Unlock()
	}

	netSummaries := make([]map[string]any, 0, len(f.Networks))
	for i := range f.Networks {
		netSummaries = append(netSummaries, f.Networks[i].summary())
	}
	for _, net := range f.Networks {
		for _, p := range net.Peers {
			if p.Revoked {
				continue
			}
			e := &fleetEntry{Name: p.Name, Address: p.Address, Role: p.Role, Source: "probe",
				Network: net.Name}
			if b, ok := snapshot[p.Name]; ok {
				seen[p.Name] = true
				e.Roles, e.OS, e.Source = b.Roles, b.OS, "beat"
				e.Tools = b.Tools
				e.Tags = b.Tags
				e.Version = b.Version
				e.Desktop = b.DesktopVersion
				e.ComfyUI = b.ComfyUIVersion
				if t, err := time.Parse(time.RFC3339, b.WorkerSeen); err == nil && now.Sub(t) < 3*time.Minute {
					e.Worker = true
				}
				if t, err := time.Parse(time.RFC3339, b.LastSeen); err == nil {
					e.LastSeen = b.LastSeen
					if now.Sub(t) < ttl {
						e.Online = true
					}
				}
			}
			if !e.Online {
				wg.Add(1)
				go probe(e, p.Address)
			}
			entries = append(entries, e)
		}
	}
	for name, b := range snapshot {
		if seen[name] {
			continue
		}
		// A name that is not in the inventory is a machine the hub does not know.
		// It stays listed only while its beat is fresh — otherwise a test client
		// or a decommissioned box haunts the list forever.
		t, err := time.Parse(time.RFC3339, b.LastSeen)
		if err != nil || now.Sub(t) >= ttl {
			continue
		}
		entries = append(entries, &fleetEntry{Name: name, Address: b.Address, Roles: b.Roles,
			Tags: b.Tags, Version: b.Version, Desktop: b.DesktopVersion, ComfyUI: b.ComfyUIVersion,
			OS: b.OS, Tools: b.Tools, Source: "beat", LastSeen: b.LastSeen, Online: true})
	}
	wg.Wait()

	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	out := make([]fleetEntry, len(entries))
	for i, e := range entries {
		out[i] = *e
	}
	hubName := f.Name
	if hubName == "" && len(f.Networks) > 0 {
		hubName = f.Networks[0].Name
	}
	return &fleetResponse{Hub: hubName, CheckedAt: now.UTC().Format(time.RFC3339),
		Online: countOnline(out), Machines: out, Networks: netSummaries}
}

func cmdAPI(args []string) int {
	fs := flag.NewFlagSet("api", flag.ExitOnError)
	listen := fs.String("listen", "0.0.0.0:8080", "address to serve on")
	cfgPath := fs.String("config", "hub.json", "hub config with the peer inventory")
	probePorts := fs.String("probe-ports", "22,445", "TCP ports probed to decide whether a peer is up")
	publicURL := fs.String("public-url", "", "Adresse, unter der die Clients den Hub erreichen (sonst aus dem Aufruf abgeleitet)")
	beatTTL := fs.Duration("beat-ttl", 3*time.Minute, "how long a heartbeat counts as online")
	jobsPath := fs.String("jobs", "/var/lib/sesame/jobs.json", "job queue file (empty = memory only)")
	workflowsDir := fs.String("workflows", "", "workflow templates dir (default: next to the jobs file)")
	toolsPath := fs.String("tools", "", "software list file (default: next to the jobs file)")
	exchangeDir := fs.String("exchange", "/var/lib/sesame/exchange", "shared folder for client files")
	maxUpload := fs.Int64("max-upload", 8<<30, "largest single file in the exchange folder (bytes)")
	quota := fs.Int64("exchange-quota", 50<<30, "total size of the exchange folder (bytes)")
	retention := fs.Duration("retention", 14*24*time.Hour, "delete exchange files older than this")
	_ = fs.Parse(args)

	store := openJobs(*jobsPath)
	// Protokoll: Ereignisse mit Zeitstempel, als JSONL neben der Warteschlange.
	// Ein Neustart behaelt die letzten Eintraege, Clients melden sich mit POST /logs.
	logf := openLog(filepath.Join(filepath.Dir(*jobsPath), "log.jsonl"))
	logf.add("hub", "sesame-hub "+version+" gestartet")
	// Workflows liegen neben der Warteschlange: ein Ordner, ein Backup.
	wfDir := *workflowsDir
	if wfDir == "" {
		wfDir = filepath.Join(filepath.Dir(*jobsPath), "workflows")
	}
	wfStore := &workflowStore{dir: wfDir}
	if *toolsPath == "" {
		*toolsPath = filepath.Join(filepath.Dir(*jobsPath), "tools.json")
	}
	// Für den Weckweg: welche Marke gehört zu welchem Rechner.
	// Meldungen vom letzten Lauf zurückholen: ein ausgeschalteter Rechner soll
	// seinen Client-Pfad nicht verlieren, nur weil der Hub neu gestartet wurde.
	if raw, err := os.ReadFile(filepath.Join(filepath.Dir(*jobsPath), "beats.json")); err == nil {
		var saved map[string]beat
		if json.Unmarshal(raw, &saved) == nil {
			beatsMu.Lock()
			for k, v := range saved {
				beats[k] = v
			}
			beatsMu.Unlock()
		}
	}
	wakeFleet, _ := loadFleet(*cfgPath)
	xchg := newExchange(*exchangeDir, *maxUpload, *quota, *retention)
	if err := os.MkdirAll(*exchangeDir, 0o750); err != nil {
		fmt.Fprintln(os.Stderr, "error: exchange folder:", err)
		return 1
	}
	fmt.Printf("exchange %s (max %s, quota %s, retention %s)\n",
		*exchangeDir, humanBytes(*maxUpload), humanBytes(*quota), *retention)

	mux := http.NewServeMux()

	registerWorkflows(mux, wfStore, writeJSON)
	registerLog(mux, logf, writeJSON)

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "version": version})
	})

	// Dashboard: eine Seite fuer den Betrieb. Sie ersetzt die alte
	// API-Startseite - der Hub ist zwar eine API, aber verwalten will man ihn
	// mit Klicks.
	hubName := "sesame-hub"
	if h, err := loadHub(*cfgPath); err == nil && h.Name != "" {
		hubName = h.Name
	}
	toolStore := openTools(*toolsPath)
	registerTools(mux, toolStore, writeJSON)
	// Tunnel-Netze: anlegen, Port aendern, entfernen (dieselbe Logik wie die CLI).
	registerNetworks(mux, cfgPath)
	// Installationsquelle: welche Pakete liegen bereit (Dateien ueber /client/...).
	registerDownloads(mux, *jobsPath, *publicURL, writeJSON)
	// Leerlauf-Auskunft: seit wann ist dieser Rechner ohne Auftrag.
	registerIdle(mux, store, writeJSON)
	// Selbstdarstellung: die Schnittstelle als JSON und Markdown.
	registerAPI(mux, writeJSON)
	registerClientUpdate(mux, store, logf, writeJSON, *jobsPath, wakeFleet, *exchangeDir, *publicURL)

	// POST /wake/<rechner>: einen ausgeschalteten Rechner wecken (Marke für den
	// Weckdienst). ?force=1 übergeht die Lebenszeichen-Prüfung.
	mux.HandleFunc("/wake/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/wake/"), "/")
		if name == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "Rechnername fehlt"})
			return
		}
		force := r.URL.Query().Get("force") == "1"
		info, err := wakeMachine(wakeFleet, *exchangeDir, name, force)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		logf.add("hub", "Weckmarke für "+name+" abgelegt")
		writeJSON(w, info)
	})
	registerDashboard(mux, dashConfig{
		HubName:   hubName,
		JobsPath:  *jobsPath,
		ToolsPath: *toolsPath,
		HermesURL: strings.TrimRight(os.Getenv("SESAME_HERMES_URL"), "/"),
		StartedAt: time.Now(),
		Retention: *retention,
		ExchangeFn: func() (int, int64) {
			list, err := xchg.list()
			if err != nil {
				return 0, 0
			}
			var size int64
			for _, f := range list {
				size += f.Size
			}
			return len(list), size
		},
	})

	// POST /beat {"name":"buero-pc","roles":["gpu","comfyui"],"os":"windows"}
	mux.HandleFunc("/beat", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var b beat
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.Name == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "name required"})
			return
		}
		b.LastSeen = time.Now().UTC().Format(time.RFC3339)
		beatsMu.Lock()
		prev, seen := beats[b.Name]
		// Der Worker kennt die Desktop-Fassung nicht — seine Meldung darf die
		// der Oberflaeche nicht loeschen.
		beats[b.Name] = mergeBeat(prev, seen, b)
		snapshot := make(map[string]beat, len(beats))
		for k, v := range beats {
			snapshot[k] = v
		}
		beatsMu.Unlock()
		// Auch ausgeschaltete Rechner behalten so ihren Client-Pfad: sonst weiss
		// der Hub nach einem Neustart nicht mehr, wie er sie aktualisieren soll.
		if raw, err := json.MarshalIndent(snapshot, "", "  "); err == nil {
			_ = os.WriteFile(filepath.Join(filepath.Dir(*jobsPath), "beats.json"), raw, 0o640)
		}
		// Nur Ankunft protokollieren, nicht jeden Takt — sonst steht das
		// Protokoll voll von Ticken.
		if !seen {
			logf.add(b.Name, "meldet sich ("+strings.Join(b.Roles, ", ")+")")
		} else if t, err := time.Parse(time.RFC3339, prev.LastSeen); err != nil || time.Since(t) > 3*time.Minute {
			logf.add(b.Name, "wieder da")
		}
		writeJSON(w, map[string]any{"ok": true, "name": b.Name})
	})

	registerExchange(mux, xchg, writeJSON)

	// ---- job queue ---------------------------------------------------------
	// POST /jobs {"command":"…","roles":["gpu"],"timeout_s":600}
	// GET  /jobs?status=queued&machine=pc1&limit=20
	mux.HandleFunc("/jobs", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			q := r.URL.Query()
			limit, _ := strconv.Atoi(q.Get("limit"))
			if limit <= 0 || limit > 500 {
				limit = 50
			}
			list := store.list(q.Get("status"), q.Get("machine"), limit)
			writeJSON(w, map[string]any{"ok": true, "count": len(list), "jobs": list})
		case http.MethodPost:
			var j job
			if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": "invalid json: " + err.Error()})
				return
			}
			// Punkt 4: die Vorlage darf only:<rechner> und needs:comfy>=… in
			// ihren Tags vorschreiben. Geprüft wird ausschließlich das —
			// Themen-Tags der Vorlage zählen hier nicht (Thema ≠ Zielrechner).
			if j.Workflow != "" {
				factsPath := filepath.Join(filepath.Dir(*jobsPath), "machine-facts.json")
				warns, cerr := checkWorkflowRouting(wfStore, j, machineInfos(factsPath))
				if cerr != nil {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(w, map[string]any{"ok": false, "error": cerr.Error()})
					return
				}
				j.Warnings = warns
			}
			created, err := store.submit(j)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			msg := "Auftrag " + created.ID + " eingereiht"
			if t := firstLine(created.Title); t != "" {
				msg += ": " + t
			}
			logf.add("hub", msg)
			writeJSON(w, created)
		default:
			http.Error(w, "GET or POST", http.StatusMethodNotAllowed)
		}
	})

	// GET /job?id=…
	mux.HandleFunc("/job", func(w http.ResponseWriter, r *http.Request) {
		j, ok := store.get(r.URL.Query().Get("id"))
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			writeJSON(w, map[string]any{"ok": false, "error": "no such job"})
			return
		}
		writeJSON(w, j)
	})

	// POST /jobs/claim {"name":"pc1","roles":["gpu"]} → the job, or 204 when idle
	mux.HandleFunc("/jobs/claim", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Name  string   `json:"name"`
			Roles []string `json:"roles"`
			Tags  []string `json:"tags"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"ok": false, "error": "name required"})
			return
		}
		j, ok, err := store.claim(req.Name, req.Roles, req.Tags)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if !ok {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		logf.add(req.Name, "Auftrag "+j.ID+" uebernommen")
		writeJSON(w, j)
	})

	// POST /jobs/finish {"id":"…","machine":"pc1","exit":0,"output":"…","error":""}
	mux.HandleFunc("/jobs/finish", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID      string `json:"id"`
			Machine string `json:"machine"`
			Exit    int    `json:"exit"`
			Output  string `json:"output"`
			Error   string `json:"error"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"ok": false, "error": "id required"})
			return
		}
		j, err := store.finish(req.ID, req.Machine, req.Exit, req.Output, req.Error)
		if err != nil {
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		src := req.Machine
		if src == "" {
			src = j.Machine
		}
		if src == "" {
			src = "hub"
		}
		if j.Status == jobStatusDone {
			logf.add(src, "Auftrag "+j.ID+" fertig (exit "+strconv.Itoa(j.Exit)+")")
		} else {
			detail := firstLine(j.Error)
			if detail == "" {
				detail = firstLine(j.Output)
			}
			logf.add(src, "Auftrag "+j.ID+" fehlgeschlagen (exit "+strconv.Itoa(j.Exit)+"): "+detail)
		}
		writeJSON(w, j)
	})

	// POST /jobs/cancel {"id":"…"}
	mux.HandleFunc("/jobs/cancel", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"ok": false, "error": "id required"})
			return
		}
		j, err := store.cancel(req.ID)
		if err != nil {
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		logf.add("hub", "Auftrag "+j.ID+" abgebrochen")
		writeJSON(w, j)
	})

	// GET /fleet → cached view, refreshed in the background
	mux.HandleFunc("/fleet", func(w http.ResponseWriter, r *http.Request) {
		cacheMu.RLock()
		c := cache
		cacheMu.RUnlock()
		if c == nil {
			c = buildFleet(*cfgPath, *probePorts, *beatTTL)
			cacheMu.Lock()
			cache = c
			cacheMu.Unlock()
		}
		// Copy before adding the queue counts: the cached value is shared and
		// the counts change with every claim.
		view := *c
		view.Jobs = store.counts()
		writeJSON(w, &view)
	})

	// Die UI fragt diesen Pfad ab; er ist absichtlich nicht mehr als ein Alias.
	mux.HandleFunc("/fleet.json", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/fleet", http.StatusTemporaryRedirect)
	})

	go func() {
		for {
			c := buildFleet(*cfgPath, *probePorts, *beatTTL)
			cacheMu.Lock()
			cache = c
			cacheMu.Unlock()
			time.Sleep(15 * time.Second)
		}
	}()
	// Aufräumen: einmal beim Start und dann stündlich. Löscht, was älter als die
	// Aufbewahrungsfrist ist, und sagt im Protokoll, wie viel.
	go func() {
		for {
			if n, err := xchg.sweep(); err != nil {
				fmt.Println("sweep:", err)
			} else if n > 0 {
				fmt.Printf("exchange: %d Datei(en) nach %s gelöscht\n", n, *retention)
				logf.add("hub", "Tauschordner: "+strconv.Itoa(n)+" Datei(en) nach "+retention.String()+" geloescht")
			}
			time.Sleep(time.Hour)
		}
	}()

	fmt.Printf("sesame-hub api %s on %s (config %s)\n", version, *listen, *cfgPath)
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	return 0
}

func countOnline(list []fleetEntry) int {
	n := 0
	for _, e := range list {
		if e.Online {
			n++
		}
	}
	return n
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// cmdServe terminates the tunnel. Linux/macOS need a TUN device and root.
func cmdServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfg := fs.String("config", "hub.json", "hub config")
	dry := fs.Bool("dry-run", false, "print the plan, change nothing")
	only := fs.String("network", "", "nur dieses Netz bedienen (leer = alle Hub-Netze)")
	force := fs.Bool("force", false, "auch wenn ein Netz die lokale Schnittstelle ueberschneidet")
	_ = fs.Parse(args)

	f, err := loadFleet(*cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}

	// Nur Hub-Netze brauchen diesen Prozess: bei Art "router" endet der
	// Tunnel im Router, hier gibt es nichts zu terminieren.
	var chosen []*Hub
	for i := range f.Networks {
		n := &f.Networks[i]
		if *only != "" && !strings.EqualFold(n.Name, *only) {
			continue
		}
		if n.Kind != "hub" {
			if *only != "" {
				fmt.Fprintf(os.Stderr, "error: Netz %q ist Art %q — dessen Tunnel endet im Router\n",
					n.Name, n.Kind)
				return 2
			}
			continue
		}
		if n.ListenPort <= 0 || strings.TrimSpace(n.PrivateKey) == "" {
			fmt.Fprintf(os.Stderr, "error: Netz %q hat Port oder Schluessel nicht gesetzt\n", n.Name)
			return 2
		}
		chosen = append(chosen, n)
	}
	if len(chosen) == 0 {
		fmt.Fprintln(os.Stderr, "error: kein Netz der Art \"hub\" vorhanden — Router-Netze terminiert der Router")
		return 2
	}

	interfaceFor := func(n *Hub, idx int) string {
		if len(chosen) == 1 {
			return n.iface() // wie bisher: eine Schnittstelle, ein Name
		}
		return ifaceName(n.Name, idx)
	}

	if *dry {
		for i, n := range chosen {
			active := activePeers(n)
			fmt.Printf("netz %-12s art %s, interface %s, port %d\n",
				n.Name, n.Kind, interfaceFor(n, i), n.ListenPort)
			fmt.Printf("  hub-adresse : %s\n", n.HubAddress)
			fmt.Printf("  subnetz     : %s\n", n.Subnet)
			fmt.Printf("  endpunkt    : %s\n", n.Endpoint)
			fmt.Printf("  peers       : %d aktiv\n", len(active))
			for _, p := range active {
				fmt.Printf("    %-14s %-18s %s\n", p.Name, p.Address, p.PublicKey)
			}
			if clash := localOverlap(n.Subnet); clash != "" {
				fmt.Fprintf(os.Stderr, "  WARNUNG: %s ueberschneidet die lokale Schnittstelle %s — hier nicht startbar (nur mit --force).\n",
					n.Subnet, clash)
			}
		}
		return 0
	}
	if runtime.GOOS == "windows" {
		fmt.Fprintln(os.Stderr, "error: run the hub on Linux/macOS (or use `sesame-hub wgconf` and the OS WireGuard service)")
		return 4
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "error: serve needs root (TUN device)")
		return 3
	}

	type bound struct {
		hub *Hub
		dev *device.Device
		td  tun.Device
	}
	var running []bound
	closeAll := func() {
		for _, b := range running {
			b.dev.Close()
			_ = b.td.Close()
		}
	}

	for i, n := range chosen {
		iface := interfaceFor(n, i)
		if clash := localOverlap(n.Subnet); clash != "" {
			fmt.Fprintf(os.Stderr, "error: Netz %s (%s) ueberschneidet die lokale Schnittstelle %s.\n",
				n.Name, n.Subnet, clash)
			fmt.Fprintln(os.Stderr, "       Auf dieser Maschine laege das Netz danach auf dem Tunnel — sie waere dort nicht mehr direkt erreichbar.")
			fmt.Fprintln(os.Stderr, "       Anderes Subnetz waehlen oder mit --force starten.")
			if !*force {
				closeAll()
				return 2
			}
		}
		active := activePeers(n)
		td, err := tun.CreateTUN(iface, n.mtu())
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %s: tun: %v\n", n.Name, err)
			closeAll()
			return 4
		}
		dev := device.NewDevice(td, conn.NewDefaultBind(), device.NewLogger(device.LogLevelError, "hub: "))
		uapi, err := n.uapi(active)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %s: %v\n", n.Name, err)
			closeAll()
			return 4
		}
		if err := dev.IpcSet(uapi); err != nil {
			fmt.Fprintf(os.Stderr, "error: %s: device config: %v\n", n.Name, err)
			closeAll()
			return 4
		}
		if err := dev.Up(); err != nil {
			fmt.Fprintf(os.Stderr, "error: %s: device up: %v\n", n.Name, err)
			closeAll()
			return 4
		}
		_, _ = run("ip", "link", "set", "dev", iface, "mtu", strconv.Itoa(n.mtu()), "up")
		// Die Hub-Adresse gehoert auf die Schnittstelle, sonst ist der Hub im
		// eigenen Netz nicht erreichbar. Prefix aus dem Netz, nicht das /32
		// der Peer-Eintraege.
		if addr := hubIfaceAddress(n); addr != "" {
			_, _ = run("ip", "addr", "add", addr, "dev", iface)
		}
		running = append(running, bound{hub: n, dev: dev, td: td})
		fmt.Printf("netz %s up: interface %s, %s, %d peer(s), port %d\n",
			n.Name, iface, n.HubAddress, len(active), n.ListenPort)
		// Warnung statt Abbruch: ein ueberschneidendes Netz legt das lokale LAN
		// auf den Tunnel — das faellt sonst erst auf, wenn der Hub nicht mehr
		// antwortet.
		if clash := localOverlap(n.Subnet); clash != "" {
			fmt.Fprintf(os.Stderr, "WARNUNG: Netz %s (%s) ueberschneidet die lokale Schnittstelle %s.\n",
				n.Name, n.Subnet, clash)
			fmt.Fprintf(os.Stderr, "         Auf der Hub-Maschine ist dieses Netz danach ueber den Tunnel erreichbar, nicht mehr direkt.\n")
		}
	}
	_, _ = run("sysctl", "-w", "net.ipv4.ip_forward=1")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	closeAll()
	fmt.Println("hub closed")
	return 0
}

// activePeers filtert gesperrte Peers heraus und sortiert nach Adresse.
func activePeers(h *Hub) []Peer {
	var out []Peer
	for _, p := range h.Peers {
		if !p.Revoked {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out
}

// ifaceName baut einen Schnittstellennamen aus dem Netznamen. Linux erlaubt
// 15 Zeichen, also wird gekuerzt und auf harmlose Zeichen reduziert.
func ifaceName(netName string, idx int) string {
	clean := make([]rune, 0, len(netName))
	for _, r := range strings.ToLower(netName) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			clean = append(clean, r)
		}
	}
	short := strings.Trim(string(clean), "-")
	if short == "" {
		short = strconv.Itoa(idx)
	}
	if len(short) > 8 {
		short = short[:8]
	}
	return "sesame-" + short
}

// hubIfaceAddress liefert die Hub-Adresse mit dem Prefix ihres Netzes.
func hubIfaceAddress(h *Hub) string {
	ipStr := strings.TrimSpace(h.HubAddress)
	if i := strings.IndexByte(ipStr, '/'); i >= 0 {
		ipStr = ipStr[:i]
	}
	if ipStr == "" {
		return ""
	}
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return ""
	}
	prefix := 24
	if _, network, err := net.ParseCIDR(strings.TrimSpace(h.Subnet)); err == nil {
		ones, bits := network.Mask.Size()
		if bits == 32 && ones > 0 {
			prefix = ones
		}
	}
	return fmt.Sprintf("%s/%d", ip.String(), prefix)
}

func (h *Hub) uapi(peers []Peer) (string, error) {
	var b strings.Builder
	privHex, err := b64ToHex(h.PrivateKey)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "private_key=%s\n", privHex)
	fmt.Fprintf(&b, "listen_port=%d\n", h.ListenPort)
	for _, p := range peers {
		pubHex, err := b64ToHex(p.PublicKey)
		if err != nil {
			return "", fmt.Errorf("peer %s: %w", p.Name, err)
		}
		fmt.Fprintf(&b, "public_key=%s\n", pubHex)
		fmt.Fprintf(&b, "allowed_ip=%s\n", p.Address)
	}
	return b.String(), nil
}

// cmdWGConf prints a wg-quick compatible configuration for the hub, for setups
// that would rather run the OS WireGuard service than this binary.
func cmdWGConf(args []string) int {
	fs := flag.NewFlagSet("wgconf", flag.ExitOnError)
	cfg := fs.String("config", "hub.json", "hub config")
	_ = fs.Parse(args)
	h, err := loadHub(*cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	fmt.Println("[Interface]")
	fmt.Printf("PrivateKey = %s\n", h.PrivateKey)
	fmt.Printf("Address = %s\n", h.HubAddress)
	fmt.Printf("ListenPort = %d\n", h.ListenPort)
	fmt.Printf("MTU = %d\n", h.mtu())
	fmt.Println("SaveConfig = false")
	for _, p := range h.Peers {
		if p.Revoked {
			continue
		}
		fmt.Println()
		fmt.Printf("# %s\n[Peer]\nPublicKey = %s\nAllowedIPs = %s\n", p.Name, p.PublicKey, p.Address)
	}
	return 0
}

func cmdStatus(args []string) int {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	cfg := fs.String("config", "hub.json", "hub config")
	asJSON := fs.Bool("json", false, "machine readable")
	_ = fs.Parse(args)
	h, err := loadHub(*cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	active, revoked := 0, 0
	for _, p := range h.Peers {
		if p.Revoked {
			revoked++
		} else {
			active++
		}
	}
	st := map[string]any{
		"ok": true, "version": version, "hub": h.Name, "subnet": h.Subnet,
		"hub_address": h.HubAddress, "endpoint": h.Endpoint, "listen_port": h.ListenPort,
		"peers_active": active, "peers_revoked": revoked,
	}
	if *asJSON {
		b, _ := json.MarshalIndent(st, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Printf("hub %s (%s)\n", h.Name, version)
	fmt.Printf("  subnet   : %s\n", h.Subnet)
	fmt.Printf("  address  : %s\n", h.HubAddress)
	fmt.Printf("  endpoint : %s\n", h.Endpoint)
	fmt.Printf("  peers    : %d active, %d revoked\n", active, revoked)
	return 0
}

// ---------------------------------------------------------------- helpers

func run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func b64ToHex(s string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return "", fmt.Errorf("bad key: %w", err)
	}
	if len(raw) != 32 {
		return "", fmt.Errorf("bad key length %d", len(raw))
	}
	return hex.EncodeToString(raw), nil
}

func usage() {
	fmt.Fprintf(os.Stderr, `sesame-hub %s — the server side of a sesame fleet

usage:
  sesame-hub init   --endpoint host:port [--name fleet] [--subnet 10.88.0.0/24] [--out hub.json]
  sesame-hub import --wg fritzbox.conf [--name pc1]   router config + SSH key -> bundle
  sesame-hub peer add    --name pc1 [--role windows] [--address 10.88.0.10/32] [--out pc1.sesame]
  sesame-hub peer list   [--json]
  sesame-hub peer revoke --name pc1
  sesame-hub serve       [--dry-run]        terminate the tunnel (root, TUN)
  sesame-hub api --listen 0.0.0.0:8080    fleet status over HTTP (no root needed)
  sesame-hub wgconf                          print a wg-quick config instead
  sesame-hub status      [--json]

passphrase for bundles: --passphrase-file, $SESAME_SEAL_PASSPHRASE
exit codes: 0 ok · 2 usage/config · 3 privileges · 4 wireguard
`, version)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprint(os.Stderr, "\nPress Enter to close this window … ")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		}
		os.Exit(2)
	}
	var code int
	switch os.Args[1] {
	case "init":
		code = cmdInit(os.Args[2:])
	case "peer":
		code = cmdPeer(os.Args[2:])
	case "network":
		code = cmdNetwork(os.Args[2:])
	case "import":
		code = cmdImport(os.Args[2:])
	case "serve":
		code = cmdServe(os.Args[2:])
	case "api":
		code = cmdAPI(os.Args[2:])
	case "wgconf":
		code = cmdWGConf(os.Args[2:])
	case "status":
		code = cmdStatus(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Printf("sesame-hub %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
	default:
		usage()
		code = 2
	}
	os.Exit(code)
}
