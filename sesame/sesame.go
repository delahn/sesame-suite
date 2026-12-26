// sesame — encrypted bootstrap tunnel for remote agents.
//
// One binary. It opens a passphrase-sealed configuration, brings up an
// embedded WireGuard tunnel (wireguard-go, wintun on Windows) and makes sure
// an SSH server is reachable with the keys listed in the configuration.
//
// The tool is agent-agnostic: every subcommand has a --json mode, writes a
// status file and uses documented exit codes, so any automation (Hermes,
// Claude Code, a shell script, an MCP server) can drive it.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"
)

const (
	version   = "0.17.24"
	magic     = "SESAME1"
	argonTime = 3
	argonMem  = 64 * 1024 // KiB
	argonPar  = 4
	keyLen    = 32
)

// wintun.dll ships inside the binary so the Windows build stays one file.
//
//go:embed wintun.dll
var wintunDLL []byte

// ---------------------------------------------------------------- config

type Peer struct {
	PublicKey           string   `json:"public_key"`
	PresharedKey        string   `json:"preshared_key,omitempty"`
	Endpoint            string   `json:"endpoint"`
	AllowedIPs          []string `json:"allowed_ips"`
	PersistentKeepalive int      `json:"persistent_keepalive,omitempty"`
}

type WireGuard struct {
	// Only narrows the tunnel to the listed destinations. Empty means
	// "whatever the peer allows" - right for a device joining a network,
	// wrong for one that already sits in it.
	Only       []string `json:"only,omitempty"`
	PrivateKey string   `json:"private_key"`
	Address    []string `json:"address"`
	MTU        int      `json:"mtu,omitempty"`
	DNS        []string `json:"dns,omitempty"`
	Peers      []Peer   `json:"peers"`
}

type SSH struct {
	Enable         bool     `json:"enable"`
	User           string   `json:"user,omitempty"`
	Port           int      `json:"port,omitempty"`
	AuthorizedKeys []string `json:"authorized_keys"`
}

type Agent struct {
	Name       string `json:"name"`
	StatusPath string `json:"status_path,omitempty"`
	Interface  string `json:"interface,omitempty"`
	// Hub is the base URL of the fleet hub's API (e.g. http://<hub>:8080).
	// Empty means "no heartbeat": the hub then falls back to its TCP probe.
	Hub string `json:"hub,omitempty"`
}

type Config struct {
	Version   int       `json:"version"`
	Name      string    `json:"name"`
	WireGuard WireGuard `json:"wireguard"`
	SSH       SSH       `json:"ssh"`
	Agent     Agent     `json:"agent"`
}

func (c *Config) iface() string {
	if c.Agent.Interface != "" {
		return c.Agent.Interface
	}
	switch runtime.GOOS {
	case "windows":
		return "Sesame"
	case "darwin":
		return "utun"
	default:
		return "sesame0"
	}
}

func (c *Config) mtu() int {
	if c.WireGuard.MTU > 0 {
		return c.WireGuard.MTU
	}
	return 1420
}

func (c *Config) validate() error {
	if len(c.WireGuard.PrivateKey) != 44 {
		return errors.New("wireguard.private_key missing or not base64 (44 chars)")
	}
	if len(c.WireGuard.Address) == 0 {
		return errors.New("wireguard.address missing")
	}
	if len(c.WireGuard.Peers) == 0 {
		return errors.New("wireguard.peers is empty")
	}
	for i, p := range c.WireGuard.Peers {
		if len(p.PublicKey) != 44 {
			return fmt.Errorf("peers[%d].public_key invalid", i)
		}
		if p.Endpoint == "" {
			return fmt.Errorf("peers[%d].endpoint missing", i)
		}
		if len(p.AllowedIPs) == 0 {
			return fmt.Errorf("peers[%d].allowed_ips missing", i)
		}
	}
	return nil
}

// ---------------------------------------------------------------- seal / open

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
	key := deriveKey(pass, h)
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ct := aead.Seal(nil, nonce, plain, hb)

	var out []byte
	out = append(out, []byte(magic+"\n")...)
	out = append(out, hb...)
	out = append(out, '\n')
	out = append(out, nonce...)
	out = append(out, ct...)
	return out, nil
}

func unseal(blob []byte, pass string) ([]byte, error) {
	if !strings.HasPrefix(string(blob), magic+"\n") {
		return nil, errors.New("not a sesame file (bad magic)")
	}
	rest := blob[len(magic)+1:]
	nl := strings.IndexByte(string(rest), '\n')
	if nl < 0 {
		return nil, errors.New("corrupt header")
	}
	hb := rest[:nl]
	var h header
	if err := json.Unmarshal(hb, &h); err != nil {
		return nil, fmt.Errorf("corrupt header: %w", err)
	}
	body := rest[nl+1:]
	aead, err := chacha20poly1305.NewX(deriveKey(pass, h))
	if err != nil {
		return nil, err
	}
	if len(body) < aead.NonceSize() {
		return nil, errors.New("file truncated")
	}
	nonce, ct := body[:aead.NonceSize()], body[aead.NonceSize():]
	plain, err := aead.Open(nil, nonce, ct, hb)
	if err != nil {
		return nil, errors.New("wrong passphrase or damaged file")
	}
	return plain, nil
}

// ---------------------------------------------------------------- helpers

func passphrase(flagFile, flagEnv string) (string, error) {
	p := os.Getenv(flagEnv)
	if p == "" {
		p = os.Getenv("SESAME_PASSPHRASE")
	}
	if p != "" {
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
		r := bufio.NewReader(os.Stdin)
		line, err := r.ReadString('\n')
		if err != nil && line == "" {
			return "", err
		}
		fmt.Fprintln(os.Stderr)
		return strings.TrimRight(line, "\r\n"), nil
	}
	return "", errors.New("no passphrase (use --passphrase-file, $SESAME_PASSPHRASE, a terminal, or remember it once with: sesame passphrase --config <bundle>)")
}

func run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// readFile reads a file and strips a UTF-8 BOM (PowerShell's Set-Content and
// Notepad on Windows add one, which breaks JSON parsing).
func readFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF}), nil
}

func privEscalated() bool {
	if runtime.GOOS == "windows" {
		out, err := run("net", "session")
		return err == nil && out != ""
	}
	return os.Geteuid() == 0
}

// b64ToHex converts a WireGuard base64 key to the hex form the device API wants.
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

func hexToB64(s string) string {
	raw, err := hex.DecodeString(s)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// parseWGConf reads a WireGuard configuration in INI form — the format a
// FRITZ!Box exports, and the one wg-quick uses.
func parseWGConf(path string) (WireGuard, error) {
	raw, err := readFile(path)
	if err != nil {
		return WireGuard{}, err
	}
	var wg WireGuard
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
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch section {
		case "interface":
			switch k {
			case "privatekey":
				wg.PrivateKey = v
			case "address":
				for _, a := range strings.Split(v, ",") {
					if a = strings.TrimSpace(a); a != "" {
						wg.Address = append(wg.Address, a)
					}
				}
			case "mtu":
				if n, err := strconv.Atoi(v); err == nil {
					wg.MTU = n
				}
			}
		case "peer":
			if len(wg.Peers) == 0 {
				wg.Peers = append(wg.Peers, Peer{})
			}
			p := &wg.Peers[len(wg.Peers)-1]
			switch k {
			case "publickey":
				if p.PublicKey != "" {
					wg.Peers = append(wg.Peers, Peer{})
					p = &wg.Peers[len(wg.Peers)-1]
				}
				p.PublicKey = v
			case "presharedkey":
				p.PresharedKey = v
			case "endpoint":
				p.Endpoint = v
			case "allowedips":
				for _, a := range strings.Split(v, ",") {
					if a = strings.TrimSpace(a); a != "" {
						p.AllowedIPs = append(p.AllowedIPs, a)
					}
				}
			case "persistentkeepalive":
				if n, err := strconv.Atoi(v); err == nil {
					p.PersistentKeepalive = n
				}
			}
		}
	}
	if wg.PrivateKey == "" {
		return wg, errors.New("no PrivateKey in [Interface]")
	}
	if len(wg.Address) == 0 {
		return wg, errors.New("no Address in [Interface]")
	}
	if len(wg.Peers) == 0 || wg.Peers[0].PublicKey == "" {
		return wg, errors.New("no [Peer] with a PublicKey")
	}
	return wg, nil
}

// sshKeyFromFile accepts either a public key (ssh-ed25519 AAAA…) or a private
// key file, deriving the public part with ssh-keygen when needed.
func sshKeyFromFile(path string) (string, error) {
	raw, err := readFile(path)
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(string(raw))
	for _, prefix := range []string{"ssh-ed25519 ", "ssh-rsa ", "ecdsa-sha2-", "sk-ssh-"} {
		if strings.HasPrefix(text, prefix) {
			return strings.Split(text, "\n")[0], nil
		}
	}
	if strings.Contains(text, "PRIVATE KEY") {
		out, err := run("ssh-keygen", "-y", "-f", path)
		if err != nil {
			return "", fmt.Errorf("could not derive the public key from %s: %v (%s)", path, err, firstLine(out))
		}
		return strings.TrimSpace(out), nil
	}
	return "", fmt.Errorf("%s is neither a public nor a private key", path)
}

// ---------------------------------------------------------------- status

type Status struct {
	OK        bool     `json:"ok"`
	Version   string   `json:"version"`
	Agent     string   `json:"agent,omitempty"`
	OS        string   `json:"os"`
	Interface string   `json:"interface"`
	WireGuard string   `json:"wireguard"`
	SSH       string   `json:"ssh"`
	Addresses []string `json:"addresses,omitempty"`
	Peers     int      `json:"peers"`
	PublicKey string   `json:"public_key,omitempty"`
	Hub       string   `json:"hub,omitempty"`
	Since     string   `json:"since,omitempty"`
	DryRun    bool     `json:"dry_run,omitempty"`
	Error     string   `json:"error,omitempty"`
	Details   []string `json:"details,omitempty"`
}

func (s Status) emit(path string, asJSON bool) {
	b, _ := json.MarshalIndent(s, "", "  ")
	if path != "" {
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		_ = os.WriteFile(path, append(b, '\n'), 0o600)
	}
	if asJSON {
		fmt.Println(string(b))
	} else {
		state := "up"
		if !s.OK {
			state = "down"
		}
		fmt.Printf("sesame %s — %s\n", s.Version, state)
		fmt.Printf("  agent:      %s\n", s.Agent)
		fmt.Printf("  interface:  %s (%s)\n", s.Interface, s.WireGuard)
		fmt.Printf("  ssh:        %s\n", s.SSH)
		if len(s.Addresses) > 0 {
			fmt.Printf("  addresses:  %s\n", strings.Join(s.Addresses, ", "))
		}
		fmt.Printf("  peers:      %d\n", s.Peers)
		if s.Hub != "" {
			fmt.Printf("  hub:        %s\n", s.Hub)
		}
		if s.Error != "" {
			fmt.Printf("  error:      %s\n", s.Error)
		}
		for _, d := range s.Details {
			fmt.Printf("  · %s\n", d)
		}
	}
}

// ---------------------------------------------------------------- keygen

func cmdKeygen(args []string) int {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	out := fs.String("out", ".", "directory for the generated keys")
	jsonOut := fs.Bool("json", false, "machine readable output")
	_ = fs.Parse(args)

	if err := os.MkdirAll(*out, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	curve := ecdh.X25519()
	wgPriv, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	wgPub := wgPriv.PublicKey()
	privB64 := base64.StdEncoding.EncodeToString(wgPriv.Bytes())
	pubB64 := base64.StdEncoding.EncodeToString(wgPub.Bytes())

	wgPrivPath := filepath.Join(*out, "wg_private.key")
	if err := os.WriteFile(wgPrivPath, []byte(privB64+"\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	wgPubPath := filepath.Join(*out, "wg_public.key")
	if err := os.WriteFile(wgPubPath, []byte(pubB64+"\n"), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}

	// SSH identity: ed25519 via the local ssh-keygen when available, otherwise
	// we tell the operator to create one.
	sshKey := filepath.Join(*out, "id_ed25519")
	sshNote := ""
	if _, err := exec.LookPath("ssh-keygen"); err == nil {
		if _, err := os.Stat(sshKey); err == nil {
			sshNote = "already present"
		} else {
			o, err := run("ssh-keygen", "-t", "ed25519", "-N", "", "-C", "sesame-agent", "-f", sshKey)
			if err != nil {
				sshNote = "ssh-keygen failed: " + firstLine(o)
			} else {
				sshNote = "created"
			}
		}
	} else {
		sshNote = "ssh-keygen not found — create an ed25519 key yourself"
	}

	res := map[string]string{
		"wg_private_key": wgPrivPath,
		"wg_public_key":  wgPubPath,
		"ssh_key":        sshKey,
		"ssh_note":       sshNote,
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
	} else {
		fmt.Printf("WireGuard private key : %s\n", wgPrivPath)
		fmt.Printf("WireGuard public key  : %s  (give this to the peer)\n", wgPubPath)
		fmt.Printf("SSH identity          : %s (%s)\n", sshKey, sshNote)
		fmt.Println("\nPublic WireGuard key:")
		fmt.Println("  " + pubB64)
	}
	return 0
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// ---------------------------------------------------------------- seal / open / template

func cmdSeal(args []string) int {
	fs := flag.NewFlagSet("seal", flag.ExitOnError)
	in := fs.String("in", "", "plaintext config (JSON)")
	out := fs.String("out", "", "sealed output file")
	pf := fs.String("passphrase-file", "", "file holding the passphrase")
	_ = fs.Parse(args)
	if *in == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "usage: sesame seal --in config.json --out config.sesame [--passphrase-file F]")
		return 2
	}
	plain, err := readFile(*in)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	var c Config
	if err := json.Unmarshal(plain, &c); err != nil {
		fmt.Fprintf(os.Stderr, "error: %s is not valid JSON: %v\n", *in, err)
		return 2
	}
	if err := c.validate(); err != nil {
		fmt.Fprintf(os.Stderr, "error: config invalid: %v\n", err)
		return 2
	}
	pass, err := passphrase(*pf, "SESAME_SEAL_PASSPHRASE")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	if len(pass) < 8 {
		fmt.Fprintln(os.Stderr, "error: passphrase must be at least 8 characters")
		return 2
	}
	blob, err := seal(plain, pass)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	if err := os.WriteFile(*out, blob, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	fmt.Printf("sealed %s (%d bytes) -> %s\n", *in, len(blob), *out)
	return 0
}

func cmdOpen(args []string) int {
	fs := flag.NewFlagSet("open", flag.ExitOnError)
	in := fs.String("in", "", "sealed config")
	pf := fs.String("passphrase-file", "", "file holding the passphrase")
	_ = fs.Parse(args)
	if *in == "" {
		fmt.Fprintln(os.Stderr, "usage: sesame open --in config.sesame [--passphrase-file F]")
		return 2
	}
	blob, err := readFile(*in)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	pass, err := passphrase(*pf, "SESAME_PASSPHRASE")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	plain, err := unseal(blob, pass)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	var pretty any
	if err := json.Unmarshal(plain, &pretty); err == nil {
		b, _ := json.MarshalIndent(pretty, "", "  ")
		os.Stdout.Write(b)
		fmt.Println()
		return 0
	}
	os.Stdout.Write(plain)
	return 0
}

const exampleConfig = `{
  "version": 1,
  "name": "example-machine",
  "wireguard": {
    "private_key": "<base64 private key from: sesame keygen>",
    "address": ["10.88.0.7/32"],
    "mtu": 1420,
    "dns": [],
    "peers": [
      {
        "public_key": "<base64 public key of the hub>",
        "endpoint": "hub.example.com:51820",
        "allowed_ips": ["10.88.0.0/24"],
        "persistent_keepalive": 25
      }
    ]
  },
  "ssh": {
    "enable": true,
    "user": "",
    "port": 22,
    "authorized_keys": ["ssh-ed25519 AAAA... agent@hub"]
  },
  "agent": {
    "name": "example-machine",
    "status_path": "",
    "interface": ""
  }
}`

func cmdTemplate(args []string) int {
	fmt.Println(exampleConfig)
	return 0
}

// ---------------------------------------------------------------- up

var plan []string

func step(format string, a ...any) {
	line := fmt.Sprintf(format, a...)
	plan = append(plan, line)
	fmt.Fprintln(os.Stderr, "  · "+line)
}

func execStep(dry bool, name string, args ...string) error {
	if dry {
		step("would run: %s %s", name, strings.Join(args, " "))
		return nil
	}
	out, err := run(name, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %v (%s)", name, strings.Join(args, " "), err, firstLine(out))
	}
	return nil
}

// resolveEndpoint turns a hostname endpoint into a numeric one.
//
// Not cosmetic: the Windows bind of wireguard-go sets AI_NUMERICHOST, so it
// never resolves names — an endpoint like "vpn.example.com:51820" fails with
// "No such host is known" even though the system resolver knows it. Linux and
// macOS resolve on their own, Windows does not, so we do it here for all.
func resolveEndpoint(ep string) (string, error) {
	ep = strings.TrimSpace(ep)
	if ep == "" {
		return "", nil
	}
	host, port, err := net.SplitHostPort(ep)
	if err != nil {
		return ep, nil // let the device report the malformed value
	}
	if net.ParseIP(host) != nil {
		return ep, nil // already numeric
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return "", fmt.Errorf("endpoint %s cannot be resolved: %v", host, err)
	}
	var v4, v6 string
	for _, ip := range ips {
		if ip.To4() != nil {
			if v4 == "" {
				v4 = ip.String()
			}
		} else if v6 == "" {
			v6 = ip.String()
		}
	}
	pick := v4 // IPv4 first: a router endpoint is almost always v4
	if pick == "" {
		pick = v6
	}
	if pick == "" {
		return "", fmt.Errorf("endpoint %s has no address", host)
	}
	return net.JoinHostPort(pick, port), nil
}

func uapiConfig(c *Config) (string, error) {
	var b strings.Builder
	privHex, err := b64ToHex(c.WireGuard.PrivateKey)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "private_key=%s\n", privHex)
	fmt.Fprintf(&b, "listen_port=0\n")
	for _, p := range c.WireGuard.Peers {
		pubHex, err := b64ToHex(p.PublicKey)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "public_key=%s\n", pubHex)
		if p.PresharedKey != "" {
			pskHex, err := b64ToHex(p.PresharedKey)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&b, "preshared_key=%s\n", pskHex)
		}
		if p.Endpoint != "" {
			num, rerr := resolveEndpoint(p.Endpoint)
			if rerr != nil {
				return "", rerr
			}
			fmt.Fprintf(&b, "endpoint=%s\n", num)
		}
		if p.PersistentKeepalive > 0 {
			fmt.Fprintf(&b, "persistent_keepalive_interval=%d\n", p.PersistentKeepalive)
		}
		for _, ip := range p.AllowedIPs {
			fmt.Fprintf(&b, "allowed_ip=%s\n", ip)
		}
	}
	return b.String(), nil
}

// prefixIsLocal reports whether this machine already has an address inside the
// given prefix on some other interface.
//
// A router hands out configs with AllowedIPs pointing at its own LAN — right for
// a device joining from outside, wrong for a device that already sits in that
// LAN: the route would pull the whole local network into the tunnel and cut the
// machine off from its own neighbours.

func maskBits(cidr string) int {
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return 0
	}
	ones, _ := ipnet.Mask.Size()
	return ones
}

func prefixIsLocal(c *Config, cidr string) bool {
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return false
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, ifi := range ifaces {
		if ifi.Name == c.iface() || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipnet.Contains(ipn.IP) {
				return true
			}
		}
	}
	return false
}

// applyOnly replaces the peer's allowed networks with explicit targets.
// WireGuard treats AllowedIPs as a crypto-routing filter, so this also narrows
// what may go through the tunnel at all.
func (c *Config) applyOnly(targets []string) error {
	clean := make([]string, 0, len(targets))
	for _, t := range targets {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if _, _, err := net.ParseCIDR(t); err != nil {
			if ip := net.ParseIP(t); ip != nil {
				if ip.To4() != nil {
					t = ip.String() + "/32"
				} else {
					t = ip.String() + "/128"
				}
			} else {
				return fmt.Errorf("target %q is not an address or network", t)
			}
		}
		clean = append(clean, t)
	}
	if len(clean) == 0 {
		return nil
	}
	for i := range c.WireGuard.Peers {
		c.WireGuard.Peers[i].AllowedIPs = append([]string(nil), clean...)
	}
	return nil
}

func configureInterface(c *Config, dry bool) error {
	iface := c.iface()
	for _, addr := range c.WireGuard.Address {
		// Immer /32: die Tunnel-Schnittstelle soll kein ganzes Subnetz
		// beanspruchen. Sonst liegen zwei Interfaces im selben Netz - genau der
		// Konflikt, der ein lokales LAN abschneidet.
		if host, _, err := net.ParseCIDR(addr); err == nil {
			if host.To4() != nil {
				addr = host.String() + "/32"
			} else {
				addr = host.String() + "/128"
			}
		}
		switch runtime.GOOS {
		case "windows":
			host, prefix := splitCIDR(addr)
			if strings.Contains(host, ":") {
				// IPv6 kennt keine Maske; netsh erwartet hier "add address" und
				// nimmt das Präfix aus der Adresse.
				if err := execStep(dry, "netsh", "interface", "ipv6", "add", "address",
					iface, host); err != nil {
					return err
				}
				break
			}
			mask := prefixToMask(prefix)
			if err := execStep(dry, "netsh", "interface", "ip", "set", "address",
				"name="+iface, "static", host, mask); err != nil {
				return err
			}
		case "darwin":
			host, _ := splitCIDR(addr)
			if err := execStep(dry, "ifconfig", iface, "inet", host, host, "netmask", "255.255.255.255"); err != nil {
				return err
			}
		default:
			if err := execStep(dry, "ip", "addr", "add", addr, "dev", iface); err != nil {
				return err
			}
		}
	}
	if runtime.GOOS != "windows" {
		if err := execStep(dry, "ip", "link", "set", "dev", iface, "mtu", strconv.Itoa(c.mtu()), "up"); err != nil {
			return err
		}
	} else {
		if err := execStep(dry, "netsh", "interface", "ip", "set", "interface", iface, "admin=enable"); err != nil {
			return err
		}
	}
	for _, p := range c.WireGuard.Peers {
		for _, net := range p.AllowedIPs {
			if maskBits(net) < 32 && prefixIsLocal(c, net) {
				step("route %s skipped: this machine is already inside that network", net)
				continue
			}
			switch runtime.GOOS {
			case "windows":
				// route.exe meldet Erfolg und legt nichts an, wenn das Ziel nicht
				// im Subnetz der Schnittstelle liegt. netsh nimmt CIDR und Namen.
				fam := "ipv4"
				if strings.Contains(net, ":") {
					fam = "ipv6"
				}
				if err := execStep(dry, "netsh", "interface", fam, "add", "route", net, iface); err != nil {
					return err
				}
			case "darwin":
				if err := execStep(dry, "route", "add", "-net", net, "-interface", iface); err != nil {
					return err
				}
			default:
				if err := execStep(dry, "ip", "route", "add", net, "dev", iface); err != nil {
					return err
				}
			}
		}
	}
	if len(c.WireGuard.DNS) > 0 {
		if runtime.GOOS == "linux" {
			step("dns: %s (set manually or via resolvconf on your system)", strings.Join(c.WireGuard.DNS, ", "))
		} else {
			step("dns: %s (configure the resolver for %s)", strings.Join(c.WireGuard.DNS, ", "), iface)
		}
	}
	if runtime.GOOS == "windows" && len(wintunDLL) > 0 {
		step("wintun.dll is embedded in the binary and extracted automatically")
	}
	return nil
}

func splitCIDR(s string) (string, int) {
	i := strings.LastIndexByte(s, '/')
	if i < 0 {
		return s, 32
	}
	n, _ := strconv.Atoi(s[i+1:])
	return s[:i], n
}

// prefixToMask erwartet ein IPv4-Präfix. Wer ein IPv6-Präfix (/64, /128)
// durchreicht, bekommt sonst eine negative Verschiebung — ein Panic, der den
// ganzen Tunnelstart abbricht. Deshalb hier hart auf 0..32 begrenzen.
func prefixToMask(prefix int) string {
	if prefix < 0 {
		prefix = 0
	}
	if prefix > 32 {
		prefix = 32
	}
	m := binary.BigEndian.Uint32([]byte{0, 0, 0, 0})
	if prefix > 0 {
		m = ^uint32(0) << (32 - prefix)
	}
	return fmt.Sprintf("%d.%d.%d.%d", byte(m>>24), byte(m>>16), byte(m>>8), byte(m))
}

func ensureSSH(c *Config, dry bool) (string, error) {
	if !c.SSH.Enable {
		return "disabled in config", nil
	}
	port := c.SSH.Port
	if port == 0 {
		port = 22
	}
	keys := strings.Join(c.SSH.AuthorizedKeys, "\n")
	if strings.TrimSpace(keys) == "" {
		return "no keys in config", errors.New("ssh.authorized_keys is empty")
	}

	switch runtime.GOOS {
	case "windows":
		if err := execStep(dry, "powershell", "-NoProfile", "-Command",
			"$c=Get-WindowsCapability -Online -Name 'OpenSSH.Server*'; if($c.State -ne 'Installed'){Add-WindowsCapability -Online -Name $c.Name}"); err != nil {
			return "failed", err
		}
		if err := execStep(dry, "powershell", "-NoProfile", "-Command",
			"Set-Service sshd -StartupType Automatic; Start-Service sshd"); err != nil {
			return "failed", err
		}
		if err := execStep(dry, "powershell", "-NoProfile", "-Command",
			"Set-Service ssh-agent -StartupType Automatic -ErrorAction SilentlyContinue"); err != nil {
			return "failed", err
		}
		adminKeys := `C:\ProgramData\ssh\administrators_authorized_keys`
		if !dry {
			_ = os.MkdirAll(`C:\ProgramData\ssh`, 0o755)
			f, err := os.OpenFile(adminKeys, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				return "failed", err
			}
			_, _ = f.WriteString("\n" + keys + "\n")
			_ = f.Close()
			_ = exec.Command("icacls", adminKeys, "/inheritance:r", "/grant",
				"Administrators:F", "/grant", "SYSTEM:F").Run()
		} else {
			step("would append %d key(s) to %s", len(c.SSH.AuthorizedKeys), adminKeys)
		}
		if err := execStep(dry, "powershell", "-NoProfile", "-Command",
			fmt.Sprintf("New-NetFirewallRule -DisplayName 'sesame ssh' -Direction Inbound -Protocol TCP -LocalPort %d -Action Allow -ErrorAction SilentlyContinue", port)); err != nil {
			return "failed", err
		}
		return fmt.Sprintf("running on port %d", port), nil

	case "darwin":
		if err := execStep(dry, "systemsetup", "-setremotelogin", "on"); err != nil {
			return "failed", err
		}
		if !dry {
			home, _ := os.UserHomeDir()
			_ = os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
			if err := appendKeys(filepath.Join(home, ".ssh", "authorized_keys"), c.SSH.AuthorizedKeys); err != nil {
				return "failed", err
			}
		} else {
			step("would append %d key(s) to authorized_keys", len(c.SSH.AuthorizedKeys))
		}
		return fmt.Sprintf("enabled on port %d", port), nil

	default:
		if err := execStep(dry, "systemctl", "enable", "--now", "ssh"); err != nil {
			if err2 := execStep(dry, "systemctl", "enable", "--now", "sshd"); err2 != nil {
				return "failed", err
			}
		}
		user := c.SSH.User
		home := ""
		if user != "" && user != "root" {
			out, err := run("getent", "passwd", user)
			if err == nil {
				parts := strings.Split(out, ":")
				if len(parts) > 5 {
					home = parts[5]
				}
			}
		}
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		target := filepath.Join(home, ".ssh", "authorized_keys")
		if !dry {
			_ = os.MkdirAll(filepath.Dir(target), 0o700)
			if err := appendKeys(target, c.SSH.AuthorizedKeys); err != nil {
				return "failed", err
			}
		} else {
			step("would append %d key(s) to %s", len(c.SSH.AuthorizedKeys), target)
		}
		return fmt.Sprintf("running on port %d", port), nil
	}
}

func appendKeys(path string, keys []string) error {
	existing, _ := os.ReadFile(path)
	have := string(existing)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" || strings.Contains(have, k) {
			continue
		}
		if _, err := f.WriteString(k + "\n"); err != nil {
			return err
		}
	}
	return nil
}

func cmdUp(args []string) int {
	fs := flag.NewFlagSet("up", flag.ExitOnError)
	cfgPath := fs.String("config", "", "sealed bundle (one file, passphrase)")
	wgPath := fs.String("wg", "", "plain WireGuard .conf, e.g. exported by a FRITZ!Box")
	sshKey := fs.String("ssh-key", "", "SSH key file to authorise (public or private)")
	only := fs.String("only", "", "targets routed through the tunnel, comma separated (e.g. <ziel>/32)")
	name := fs.String("name", "", "machine name for --wg (default: file name)")
	pf := fs.String("passphrase-file", "", "file holding the passphrase")
	dry := fs.Bool("dry-run", false, "print the plan, change nothing")
	jsonOut := fs.Bool("json", false, "machine readable output")
	hubFlag := fs.String("hub", "", "hub API base URL for heartbeats, overrides the bundle")
	beatEvery := fs.Duration("beat-every", 60*time.Second, "heartbeat interval, 0 disables it")
	remember := fs.Bool("remember", false, "store the passphrase, so later starts need none")
	sshYes := fs.Bool("ssh-yes", false, "allow the SSH setup on this machine without asking")
	sshNo := fs.Bool("ssh-no", false, "never set up SSH here, even if the bundle includes it")
	_ = fs.Parse(args)

	if *cfgPath == "" && *wgPath == "" {
		fmt.Fprintln(os.Stderr, "usage:\n  sesame up --config bundle.sesame        (sealed, one file)\n  sesame up --wg fritz.conf [--ssh-key id_ed25519]   (two files)")
		return 2
	}

	var cfg *Config
	var pass string
	var err error
	if *cfgPath != "" {
		cfg, pass, err = loadSealedPass(*cfgPath, *pf)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 2
		}
		if *remember && pass != "" {
			if stored, serr := savePassphrase(*cfgPath, pass); serr == nil {
				step("passphrase gemerkt: %s", stored)
			} else {
				step("passphrase nicht gemerkt: %v", serr)
			}
		}
	} else {
		wg, perr := parseWGConf(*wgPath)
		if perr != nil {
			fmt.Fprintln(os.Stderr, "error:", perr)
			return 2
		}
		machine := *name
		if machine == "" {
			base := filepath.Base(*wgPath)
			machine = strings.TrimSuffix(base, filepath.Ext(base))
		}
		cfg = &Config{Version: 1, Name: machine, WireGuard: wg}
		cfg.Agent.Name = machine
		if *sshKey != "" {
			pub, kerr := sshKeyFromFile(*sshKey)
			if kerr != nil {
				fmt.Fprintln(os.Stderr, "error:", kerr)
				return 2
			}
			cfg.SSH.Enable, cfg.SSH.Port, cfg.SSH.AuthorizedKeys = true, 22, []string{pub}
		}
		if err := cfg.validate(); err != nil {
			fmt.Fprintln(os.Stderr, "error: config invalid:", err)
			return 2
		}
	}

	targets := cfg.WireGuard.Only
	if *only != "" {
		targets = strings.Split(*only, ",")
	}
	if len(targets) > 0 {
		if err := cfg.applyOnly(targets); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 2
		}
	}
	hub := hubURL(cfg.Agent.Hub, *hubFlag)

	if *dry {
		st := Status{Version: version, Agent: cfg.Agent.Name, OS: runtime.GOOS,
			Interface: cfg.iface(), Peers: len(cfg.WireGuard.Peers),
			Addresses: cfg.WireGuard.Address, DryRun: true, WireGuard: "planned",
			SSH: "planned"}
		if hub != "" && *beatEvery > 0 {
			st.Hub = hub
			step("would post a heartbeat every %s to %s", beatEvery.String(), hub)
		}
		step("would create WireGuard interface %s (mtu %d)", cfg.iface(), cfg.mtu())
		if ua, err := uapiConfig(cfg); err == nil {
			step("would apply device config with %d peer(s), %d allowed_ip line(s)",
				len(cfg.WireGuard.Peers), strings.Count(ua, "allowed_ip="))
		}
		if err := configureInterface(cfg, true); err != nil {
			st.Error = err.Error()
			st.WireGuard = "failed"
			st.emit(cfg.Agent.StatusPath, *jsonOut)
			return 4
		}
		sshState, err := ensureSSH(cfg, true)
		if err != nil {
			st.Error = "ssh: " + err.Error()
			st.SSH = "failed"
			st.emit(cfg.Agent.StatusPath, *jsonOut)
			return 5
		}
		st.SSH = sshState
		st.OK, st.Since, st.Details = true, time.Now().Format(time.RFC3339), plan
		st.emit(cfg.Agent.StatusPath, *jsonOut)
		return 0
	}

	st := Status{Version: version, Agent: cfg.Agent.Name, OS: runtime.GOOS,
		Interface: cfg.iface(), Peers: len(cfg.WireGuard.Peers),
		Addresses: cfg.WireGuard.Address}

	if !privEscalated() {
		st.Error = "requires administrator/root"
		st.WireGuard, st.SSH = "not started", "not started"
		st.emit(cfg.Agent.StatusPath, *jsonOut)
		return 3
	}

	// SSH am eigenen Rechner ist eine Entscheidung des Menschen dort: ohne
	// ausdrueckliches Ja richtet der Befehl keinen Zugang ein.
	sshOK := *sshYes
	if !*sshYes && !*sshNo && cfg.SSH.Enable {
		fmt.Print("SSH auf diesem Rechner einrichten (OpenSSH-Server, Zugriffsschluessel)? [j/N] ")
		var answer string
		_, _ = fmt.Scanln(&answer)
		sshOK = answer == "j" || answer == "J" || strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
	}
	if *sshNo {
		sshOK = false
	}

	if err := tm.start(cfg, sshOK); err != nil {
		st.Error = err.Error()
		st.WireGuard = "failed"
		st.emit(cfg.Agent.StatusPath, *jsonOut)
		return 4
	}
	st = tm.snapshot()
	st.Hub = hub
	stopBeat := startHeartbeat(cfg, hub, *beatEvery)
	st.emit(cfg.Agent.StatusPath, *jsonOut)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	stopBeat()
	tm.stop()
	after := tm.snapshot()
	after.OK = false
	after.WireGuard = "closed"
	after.emit(cfg.Agent.StatusPath, false)
	return 0
}

// resolvePassphrase answers where the passphrase comes from, in a fixed order:
// environment, explicit file, remembered secret, prompt. Explicit sources must
// win over a stored one — otherwise an old secret hides a freshly set
// passphrase and the error looks like a corrupt bundle.
func resolvePassphrase(path, passFile string) (string, string, error) {
	if p := os.Getenv("SESAME_PASSPHRASE"); p != "" {
		return p, "env", nil
	}
	if passFile != "" {
		b, err := os.ReadFile(passFile)
		if err != nil {
			return "", "", err
		}
		return strings.TrimRight(string(b), "\r\n"), "file", nil
	}
	if p, ok := storedPassphrase(path); ok {
		return p, "stored", nil
	}
	p, err := passphrase("", "SESAME_PASSPHRASE")
	return p, "prompt", err
}

// loadSealed reads, decrypts and validates a sealed config.
func loadSealed(path, passFile string) (*Config, error) {
	cfg, _, err := loadSealedPass(path, passFile)
	return cfg, err
}

// loadSealedPass also returns the passphrase that worked, so a caller can offer
// to remember it.
func loadSealedPass(path, passFile string) (*Config, string, error) {
	blob, err := readFile(path)
	if err != nil {
		return nil, "", err
	}
	pass, _, err := resolvePassphrase(path, passFile)
	if err != nil {
		return nil, "", err
	}
	plain, err := unseal(blob, pass)
	if err != nil {
		return nil, "", err
	}
	var cfg Config
	if err := json.Unmarshal(plain, &cfg); err != nil {
		return nil, "", fmt.Errorf("config is not valid JSON: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return nil, "", fmt.Errorf("config invalid: %w", err)
	}
	return &cfg, pass, nil
}

// ---------------------------------------------------------------- status / doctor

func cmdStatus(args []string) int {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "machine readable output")
	cfgPath := fs.String("config", "", "sealed config (used to find the status file)")
	pf := fs.String("passphrase-file", "", "file holding the passphrase")
	_ = fs.Parse(args)

	st := Status{Version: version, OS: runtime.GOOS, WireGuard: "unknown", SSH: "unknown"}
	path := ""
	if *cfgPath != "" {
		if blob, err := readFile(*cfgPath); err == nil {
			if pass, _, perr := resolvePassphrase(*cfgPath, *pf); perr == nil {
				if plain, err := unseal(blob, pass); err == nil {
					var cfg Config
					if json.Unmarshal(plain, &cfg) == nil {
						path = cfg.Agent.StatusPath
						st.Agent = cfg.Agent.Name
						st.Interface = cfg.iface()
					}
				}
			}
		}
	}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			var prev Status
			if json.Unmarshal(b, &prev) == nil {
				prev.Details = nil
				prev.emit("", *jsonOut)
				if prev.OK {
					return 0
				}
				return 1
			}
		}
	}
	// live probe: is the interface there?
	st.Interface = "sesame0"
	st.WireGuard = "not running"
	st.SSH = "unknown"
	st.emit("", *jsonOut)
	return 1
}

func cmdDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "machine readable output")
	_ = fs.Parse(args)

	type check struct {
		Name string `json:"name"`
		OK   bool   `json:"ok"`
		Note string `json:"note"`
	}
	var checks []check
	add := func(name string, ok bool, note string) {
		checks = append(checks, check{name, ok, note})
	}

	add("privileges", privEscalated(), map[bool]string{true: "elevated", false: "run as administrator/root to bring tunnels up"}[privEscalated()])
	switch runtime.GOOS {
	case "linux":
		_, err := os.Stat("/dev/net/tun")
		add("/dev/net/tun", err == nil, "kernel TUN device")
		_, errIP := exec.LookPath("ip")
		add("iproute2", errIP == nil, "used for addresses and routes")
	case "windows":
		add("wintun embedded", len(wintunDLL) > 0, fmt.Sprintf("%d bytes", len(wintunDLL)))
	}
	_, errSSH := exec.LookPath("ssh-keygen")
	add("ssh-keygen", errSSH == nil, "needed by keygen for the SSH identity")
	_, errWG := exec.LookPath("wg")
	add("wg (optional)", errWG == nil, "not required, the client is embedded")

	if *jsonOut {
		b, _ := json.MarshalIndent(map[string]any{"version": version, "os": runtime.GOOS, "checks": checks}, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Printf("sesame doctor — %s on %s\n", version, runtime.GOOS)
	for _, c := range checks {
		mark := "ok  "
		if !c.OK {
			mark = "warn"
		}
		fmt.Printf("  [%s] %-18s %s\n", mark, c.Name, c.Note)
	}
	return 0
}

// ---------------------------------------------------------------- wintun

// extractWintun writes the embedded DLL next to the executable. That is the
// first place the Windows loader searches, so a plain LoadLibrary("wintun.dll")
// inside wireguard-go finds it without any extra API calls.
func extractWintun() error {
	if runtime.GOOS != "windows" || len(wintunDLL) == 0 {
		return nil
	}
	dirs := []string{}
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe))
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		dirs = append(dirs, filepath.Join(local, "sesame"))
	}
	var lastErr error
	for _, dir := range dirs {
		path := filepath.Join(dir, "wintun.dll")
		if fi, err := os.Stat(path); err == nil && fi.Size() == int64(len(wintunDLL)) {
			return nil
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			lastErr = err
			continue
		}
		if err := os.WriteFile(path, wintunDLL, 0o644); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("no writable directory for wintun.dll")
	}
	return lastErr
}

// ---------------------------------------------------------------- tunnel manager

// managed keeps at most one tunnel alive per process, shared by `up` and the UI.
type managed struct {
	mu      sync.Mutex
	dev     *device.Device
	td      tun.Device
	cfg     *Config
	since   time.Time
	lastErr string
	log     []string
}

var tm = &managed{}

// uiAnnounce bekommt die URL, wenn die UI in einem Fenster laeuft.
var uiAnnounce chan string

func (m *managed) logf(format string, a ...any) {
	line := time.Now().Format("15:04:05") + "  " + fmt.Sprintf(format, a...)
	m.log = append(m.log, line)
	if len(m.log) > 300 {
		m.log = m.log[len(m.log)-300:]
	}
	fmt.Fprintln(os.Stderr, "  · "+fmt.Sprintf(format, a...))
}

func (m *managed) running() bool { return m.dev != nil }

func (m *managed) start(c *Config, sshOK bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dev != nil {
		return nil
	}
	if runtime.GOOS == "windows" {
		if err := extractWintun(); err != nil {
			m.lastErr = "wintun: " + err.Error()
			m.logf("wintun: %v", err)
			return errors.New(m.lastErr)
		}
	}
	td, err := tun.CreateTUN(c.iface(), c.mtu())
	if err != nil {
		m.lastErr = "tun: " + err.Error()
		m.logf("interface %s failed: %v", c.iface(), err)
		return errors.New(m.lastErr)
	}
	dev := device.NewDevice(td, conn.NewDefaultBind(), device.NewLogger(device.LogLevelError, "wg: "))
	ua, err := uapiConfig(c)
	if err != nil {
		dev.Close()
		_ = td.Close()
		m.lastErr = err.Error()
		return err
	}
	if err := dev.IpcSet(ua); err != nil {
		dev.Close()
		_ = td.Close()
		m.lastErr = "device config: " + err.Error()
		m.logf("%s", m.lastErr)
		return errors.New(m.lastErr)
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		_ = td.Close()
		m.lastErr = "device up: " + err.Error()
		m.logf("%s", m.lastErr)
		return errors.New(m.lastErr)
	}
	m.dev, m.td, m.cfg, m.since, m.lastErr = dev, td, c, time.Now(), ""
	m.logf("tunnel %s up (%d peer(s))", c.iface(), len(c.WireGuard.Peers))

	if err := configureInterface(c, false); err != nil {
		m.logf("interface config: %v", err)
		m.lastErr = err.Error()
		m.stopLocked()
		return err
	}
	// SSH ist eine bewusste Entscheidung am Rechner: das Bundle darf es
	// vorsehen, eingerichtet wird es erst nach der Zustimmung dort.
	if c.SSH.Enable && !sshOK {
		m.logf("ssh: nicht eingerichtet — keine Zustimmung am Rechner")
	} else if st, err := ensureSSH(c, false); err != nil {
		m.logf("ssh: %v", err)
		m.lastErr = "ssh: " + err.Error()
	} else {
		m.logf("ssh: %s", st)
	}
	return nil
}

func (m *managed) stopLocked() {
	if m.dev != nil {
		m.dev.Close()
		m.dev = nil
	}
	if m.td != nil {
		_ = m.td.Close()
		m.td = nil
	}
	m.cfg = nil
}

func (m *managed) stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dev != nil {
		m.logf("tunnel %s down", m.cfg.iface())
	}
	m.stopLocked()
}

func (m *managed) snapshot() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := Status{Version: version, OS: runtime.GOOS, WireGuard: "down", SSH: "inactive"}
	if m.cfg != nil {
		st.Agent = m.cfg.Agent.Name
		st.Interface = m.cfg.iface()
		st.Peers = len(m.cfg.WireGuard.Peers)
		st.Addresses = m.cfg.WireGuard.Address
	}
	if m.dev != nil {
		st.OK = true
		st.WireGuard = "up"
		if m.cfg != nil && !m.cfg.SSH.Enable {
			st.SSH = "disabled"
		} else {
			st.SSH = "configured"
		}
		st.Since = m.since.Format(time.RFC3339)
		if dump, err := m.dev.IpcGet(); err == nil {
			for _, line := range strings.Split(dump, "\n") {
				if strings.HasPrefix(line, "public_key=") {
					st.PublicKey = hexToB64(strings.TrimPrefix(line, "public_key="))
				}
			}
		}
	} else if m.lastErr != "" {
		st.Error = m.lastErr
		st.WireGuard = "failed"
	}
	return st
}

// ---------------------------------------------------------------- heartbeat

// A heartbeat is how a client answers "are you there" without a port scan.
// The hub keeps it for its TTL and lists the machine as online with the roles
// it really has; the TCP probe only ever knows that something answered.
type heartbeat struct {
	Name    string   `json:"name"`
	Address string   `json:"address,omitempty"`
	Roles   []string `json:"roles,omitempty"`
	OS      string   `json:"os,omitempty"`
	// Version ist die des laufenden Clients - so sieht der Hub, wer veraltet ist.
	Version string `json:"version,omitempty"`
	// Tags sind Merkmale dieses Rechners (z. B. "gpu", "buero"); der Name gilt
	// zusaetzlich immer als eigenes Tag. Auftraege koennen Tags verlangen und
	// landen dann nur bei einem passenden Rechner.
	Tags []string `json:"tags,omitempty"`
	// Tools sind absolute Pfade der installierten Werkzeuge (z. B. comfy,
	// python, studio). Der Hub zeigt sie, damit ein Agent Auftraege bauen kann,
	// ohne Pfade zu raten.
	Tools map[string]string `json:"tools,omitempty"`
	// DesktopVersion ist die Fassung der Desktop-EXE, wenn der Desktop seinen
	// Pfad meldet (er startet den Kern als Kindprozess).
	DesktopVersion string `json:"desktop_version,omitempty"`
	// Worker sagt, ob dieser Prozess Auftraege holt. Das UI meldet sich zwar auch,
	// zieht aber nichts — ohne dieses Feld sieht der Hub "online" und weiss nicht,
	// ob jemand arbeitet.
	Worker bool `json:"worker,omitempty"`
}

// hubURL resolves where beats go: the flag wins over the bundle.
func hubURL(fromConfig, override string) string {
	u := strings.TrimSpace(override)
	if u == "" {
		u = strings.TrimSpace(fromConfig)
	}
	if u == "" {
		return ""
	}
	if !strings.Contains(u, "://") {
		u = "http://" + u
	}
	return strings.TrimRight(u, "/")
}

// ownAddress is the tunnel address this machine holds, without the mask.
func ownAddress(cfg *Config) string {
	for _, a := range cfg.WireGuard.Address {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if i := strings.IndexByte(a, '/'); i > 0 {
			return a[:i]
		}
		return a
	}
	return ""
}

func sendBeat(hub string, b heartbeat) error {
	body, err := json.Marshal(b)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, hub+"/beat", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("hub answered %s", resp.Status)
	}
	return nil
}

// beatStatus is what the UI shows about the heartbeat: target, last success and
// the last error. Without it a silent failure looks like "hub says offline".
type beatStatus struct {
	URL     string `json:"url,omitempty"`
	OK      bool   `json:"ok"`
	Last    string `json:"last,omitempty"`
	LastErr string `json:"last_error,omitempty"`
}

var (
	beatStateMu sync.Mutex
	beatState   beatStatus
)

// toolsDirty verlangt einen frischen Werkzeug-Lauf: gesetzt, wenn ein Fundort
// festgelegt wurde, dann meldet der naechste Herzschlag (hoechstens eine
// Minute spaeter) den neuen Ort an den Hub.
var toolsDirty atomic.Bool

func setBeatStatus(f func(*beatStatus)) {
	beatStateMu.Lock()
	f(&beatState)
	beatStateMu.Unlock()
}

func currentBeatStatus() beatStatus {
	beatStateMu.Lock()
	defer beatStateMu.Unlock()
	return beatState
}

// startHeartbeat posts this machine's state every interval until stop is called.
// Roles are gathered once and refreshed every ten minutes — gathering runs tools
// and must not happen on every beat.
// isWorkerProcess: true nur im Prozess, der Auftraege holt (sesame work).
var isWorkerProcess bool

func startHeartbeat(cfg *Config, hub string, every time.Duration) (stop func()) {
	if hub == "" || every <= 0 {
		setBeatStatus(func(s *beatStatus) { *s = beatStatus{} })
		return func() {}
	}
	setBeatStatus(func(s *beatStatus) { *s = beatStatus{URL: hub} })
	activeHub.Store(hub)
	b := heartbeat{Name: cfg.Agent.Name, Address: ownAddress(cfg), OS: runtime.GOOS,
		Version: version, Tags: loadTags(), DesktopVersion: desktopVersion,
		Worker: isWorkerProcess}
	if b.Name == "" {
		b.Name = cfg.Name
	}
	done := make(chan struct{})
	var once sync.Once
	go func() {
		var lastRoles time.Time
		// Erst senden, dann Rollen ermitteln: die Erkennung startet fremde
		// Programme und darf den ersten Beat nicht aufhalten.
		beat := func() {
			// Tags liegen in einer Datei und lesen sich schnell - jeder
			// Takt aktualisiert sie, sonst ueberschreibt ein frueher leerer
			// Stand eine gerade gesetzte Merkmale.
			b.Tags = loadTags()
			if err := sendBeat(hub, b); err != nil {
				fmt.Fprintf(os.Stderr, "  heartbeat %s: %v\n", hub, err)
				setBeatStatus(func(s *beatStatus) { s.OK, s.LastErr = false, err.Error() })
			} else {
				now := time.Now().Format("15:04:05")
				setBeatStatus(func(s *beatStatus) { s.OK, s.Last, s.LastErr = true, now, "" })
			}
			if toolsDirty.Swap(false) || time.Since(lastRoles) >= 10*time.Minute {
				caps := gatherCapabilities()
				b.Roles, b.Tools = caps.Roles, caps.Tools
				// Workflows stehen im Hub, nicht hier - sie gehoeren deshalb
				// nicht in die Werkzeugliste dieses Rechners.
				lastRoles = time.Now()
			}
		}
		beat()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				beat()
			}
		}
	}()
	return func() { once.Do(func() { close(done) }) }
}

func cmdBeat(args []string) int {
	fs := flag.NewFlagSet("beat", flag.ExitOnError)
	cfgPath := fs.String("config", "", "sealed bundle (name, address, hub)")
	hubFlag := fs.String("hub", "", "hub API base URL, overrides the bundle")
	pf := fs.String("passphrase-file", "", "file holding the passphrase")
	asJSON := fs.Bool("json", false, "machine readable")
	_ = fs.Parse(args)

	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "usage: sesame beat --config bundle.sesame [--hub http://host:8080]")
		return 2
	}
	cfg, err := loadSealed(*cfgPath, *pf)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	hub := hubURL(cfg.Agent.Hub, *hubFlag)
	if hub == "" {
		fmt.Fprintln(os.Stderr, "error: no hub in this bundle — pass --hub http://host:8080")
		return 2
	}
	b := heartbeat{Name: cfg.Agent.Name, Address: ownAddress(cfg),
		OS: runtime.GOOS, Version: version, Roles: gatherCapabilities().Roles, Tags: loadTags()}
	if b.Name == "" {
		b.Name = cfg.Name
	}
	if err := sendBeat(hub, b); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 6
	}
	if *asJSON {
		payload, _ := json.Marshal(map[string]any{"ok": true, "hub": hub, "name": b.Name,
			"address": b.Address, "roles": b.Roles})
		fmt.Println(string(payload))
		return 0
	}
	fmt.Printf("beat %s → %s (address %s, roles %s)\n", b.Name, hub, b.Address, strings.Join(b.Roles, ", "))
	return 0
}

// ---------------------------------------------------------------- jobs

// jobView mirrors what the hub hands out. The client only reads it; the queue
// itself lives on the hub.
type jobView struct {
	ID       string   `json:"id"`
	Title    string   `json:"title,omitempty"`
	Command  string   `json:"command"`
	Shell    string   `json:"shell,omitempty"`
	Dir      string   `json:"dir,omitempty"`
	Roles    []string `json:"roles,omitempty"`
	Inputs   []string `json:"inputs,omitempty"`
	Outputs  []string `json:"outputs,omitempty"`
	TimeoutS int      `json:"timeout_s,omitempty"`
	// Workflow: Vorlagenname im Hub. Der Worker holt die Vorlage und rendert
	// sie mit den Parametern darunter — kein Befehl, keine Pfade.
	Workflow string `json:"workflow,omitempty"`
	Prompt   string `json:"prompt,omitempty"`
	Negative string `json:"negative,omitempty"`
	// Bild-Eingaben: Dateinamen im Tauschordner. Der Worker holt sie vor dem
	// Lauf und laedt sie in sein eigenes ComfyUI.
	Image       string  `json:"image,omitempty"`
	Denoise     float64 `json:"denoise,omitempty"`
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
	Status      string  `json:"status"`
	Machine     string  `json:"machine,omitempty"`
	Exit        int     `json:"exit"`
	Output      string  `json:"output,omitempty"`
	Error       string  `json:"error,omitempty"`
	Created     string  `json:"created,omitempty"`
	Started     string  `json:"started,omitempty"`
	Finished    string  `json:"finished,omitempty"`
}

func hubRequest(hub, method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, hub+path, body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, nil
	}
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

// shellCommand picks the interpreter the job asked for, defaulting to the one
// that exists on this platform.
func shellCommand(j jobView) *exec.Cmd {
	switch strings.ToLower(strings.TrimSpace(j.Shell)) {
	case "powershell", "pwsh":
		return exec.Command("powershell", "-NoProfile", "-Command", j.Command)
	case "cmd":
		return exec.Command("cmd", "/c", j.Command)
	case "sh", "bash":
		return exec.Command(j.Shell, "-c", j.Command)
	case "":
		if runtime.GOOS == "windows" {
			return exec.Command("cmd", "/c", j.Command)
		}
		return exec.Command("sh", "-c", j.Command)
	default:
		return exec.Command(j.Shell, "-c", j.Command)
	}
}

// resolveJobDir keeps every job inside the folder the user chose. A job may
// name a subfolder, but never an absolute path outside the work dir — the hub
// would otherwise be able to write anywhere on the machine.
// safeJobFolder macht aus einer Auftragskennung einen Ordnernamen, der auf
// jedem System gültig ist.
func safeJobFolder(id string) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		}
		return '-'
	}, strings.TrimSpace(id))
	clean = strings.Trim(clean, "-")
	if clean == "" {
		clean = "auftrag"
	}
	return "auftrag-" + clean
}

func resolveJobDir(base, want string) (string, error) {
	if want == "" {
		return base, nil
	}
	candidate := want
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(base, candidate)
	}
	abs, err := filepath.Abs(candidate)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(base, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("Arbeitsordner %q liegt außerhalb von %s", want, base)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", err
	}
	return abs, nil
}

// runJob executes one job and returns exit code, combined output and an error
// text for the hub. A timeout is reported as 124, like timeout(1).
func runJob(j jobView, dir string) (int, string, string) {
	// Pfade gehören dem Gerät: Platzhalter einsetzen und fremde absolute Pfade
	// auf den hiesigen Ort umbiegen, bevor die Shell etwas sieht.
	translated, notes := translateJobCommand(j.Command)
	if translated != j.Command {
		j.Command = translated
	}
	timeout := time.Duration(j.TimeoutS) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := shellCommand(j)
	cmd = exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	out := buf.String()
	if len(notes) > 0 {
		out = "[pfade] " + strings.Join(notes, "; ") + "\n" + out
	}
	if len(out) > 200000 {
		out = out[len(out)-200000:]
	}
	if ctx.Err() == context.DeadlineExceeded {
		return 124, out, fmt.Sprintf("timeout after %s", timeout)
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), out, ""
		}
		return 1, out, err.Error()
	}
	return 0, out, ""
}

// cmdWork is the worker loop: claim a job, run it, report the result.
func cmdWork(args []string) int {
	fs := flag.NewFlagSet("work", flag.ExitOnError)
	cfgPath := fs.String("config", "", "sealed bundle (name, hub, roles source)")
	hubFlag := fs.String("hub", "", "hub API base URL, overrides the bundle")
	pf := fs.String("passphrase-file", "", "file holding the passphrase")
	once := fs.Bool("once", false, "claim at most one job, then exit")
	idle := fs.Duration("idle", 15*time.Second, "pause between empty polls")
	shutdownAfter := fs.Duration("shutdown-after", 0, "nach dieser Leerlaufzeit einmal ausschalten (z. B. 60m; 0 = nie)")
	shutdownCmd := fs.String("shutdown-cmd", defaultShutdownCommand(), "Befehl fürs Ausschalten")
	dirFlag := fs.String("dir", ".", "Arbeitsordner: jeder Auftrag laeuft in seinem eigenen Unterordner darin")
	selfUp := fs.Duration("self-update", 6*time.Hour, "Abstand der Selbstpruefung auf eine neue Client-Fassung (0 = aus)")
	deskVer := fs.String("desktop-version", "", "Fassung des Desktops (meldet der Desktop selbst)")
	deskExe := fs.String("desktop", "", "Ort der Desktop-EXE (meldet der Desktop selbst)")
	nameFlag := fs.String("name", "", "worker name when no bundle is used (default: hostname)")
	asJSON := fs.Bool("json", false, "machine readable output")
	_ = fs.Parse(args)
	desktopVersion = strings.TrimSpace(*deskVer)
	// Ohne diesen Schalter meldet der Worker keinen Desktop-Pfad — und der Hub
	// kann die App nicht mit aktualisieren. Fehlt er, bricht der Worker beim
	// Start ab (unbekannter Schalter), deshalb HIER und in der App gepflegt.
	desktopPath = strings.TrimSpace(*deskExe)
	isWorkerProcess = true

	if *cfgPath == "" && *hubFlag == "" {
		fmt.Fprintln(os.Stderr, "usage: sesame work --config bundle.sesame [--once] [--dir ORDNER]\n"+
			"       sesame work --hub http://host:7331 [--name worker] [--once]")
		return 2
	}
	var cfg *Config
	if *cfgPath != "" {
		loaded, err := loadSealed(*cfgPath, *pf)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 2
		}
		cfg = loaded
	}
	hub := hubURL("", *hubFlag)
	if cfg != nil {
		hub = hubURL(cfg.Agent.Hub, *hubFlag)
	}
	if hub == "" {
		fmt.Fprintln(os.Stderr, "error: kein Hub — --hub http://host:7331 oder ein Bundle mit Hub")
		return 2
	}
	name := *nameFlag
	if cfg != nil {
		name = cfg.Agent.Name
		if name == "" {
			name = cfg.Name
		}
	}
	if name == "" {
		name, _ = os.Hostname()
	}
	// Der Worker meldet sich selbst beim Hub. Bisher tickte nur die Oberfläche:
	// der Hub sah "online", konnte aber nicht sagen, ob jemand Aufträge holt.
	// Diese Meldung setzt die Marke "worker", die der Hub in /fleet zeigt.
	beatCfg := cfg
	if beatCfg == nil {
		beatCfg = &Config{}
	}
	if beatCfg.Agent.Name == "" {
		beatCfg.Agent.Name = name
	}
	stopBeat := startHeartbeat(beatCfg, hub, time.Minute)
	defer stopBeat()

	roles := gatherCapabilities().Roles
	tags := loadTags()
	workDir, err := filepath.Abs(*dirFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	// Leerlauf-Abschaltung: die Uhr läuft ab dem letzten Auftrag. Ein neuer
	// Auftrag setzt sie zurück; abgelaufen wird genau einmal ausgeschaltet
	// (kein Dauerfeuer — wenn der Rechner danach weiterläuft, ist das so).
	lastJob := time.Now()
	shutdownFired := false
	if !*asJSON {
		fmt.Printf("worker %s → %s\n  Arbeitsordner: %s\n  Rollen: %s\n",
			name, hub, workDir, strings.Join(roles, ", "))
		if *shutdownAfter > 0 {
			fmt.Printf("  Leerlauf: nach %s einmal ausschalten (%s)\n", *shutdownAfter, *shutdownCmd)
		}
	}
	lastSelfCheck := time.Time{}
	for {
		// Holt sich der Worker selbst eine neue Fassung? Nur im Leerlauf, damit
		// kein laufender Auftrag abgerissen wird.
		if selfUpdateDue(lastSelfCheck, time.Now(), *selfUp) {
			lastSelfCheck = time.Now()
			updated, uerr := installSelf(hub, func(line string) {
				if !*asJSON {
					fmt.Println("  " + line)
				}
			})
			if uerr != nil {
				if !*asJSON {
					fmt.Fprintln(os.Stderr, "  Selbst-Update nicht möglich:", uerr)
				}
			} else if updated {
				// Der Helfer tauscht und startet uns neu — hier aufhören.
				return 0
			}
		}
		var j jobView
		code, err := hubRequest(hub, http.MethodPost, "/jobs/claim",
			map[string]any{"name": name, "roles": roles, "tags": tags}, &j)
		if err != nil {
			fmt.Fprintln(os.Stderr, "claim:", err)
			if *once {
				return 6
			}
			time.Sleep(*idle)
			continue
		}
		if code == http.StatusNoContent {
			if *once {
				if *asJSON {
					fmt.Println(`{"ok":true,"job":null}`)
				} else {
					fmt.Println("no job waiting")
				}
				return 0
			}
			if idleDue(*shutdownAfter, lastJob, shutdownFired, time.Now()) {
				if !*asJSON {
					fmt.Printf("Leerlauf seit %s — schalte aus: %s\n",
						time.Since(lastJob).Round(time.Second), *shutdownCmd)
				}
				if err := runShutdown(*shutdownCmd); err != nil {
					fmt.Fprintln(os.Stderr, "aus:", err)
				}
				shutdownFired = true
			}
			time.Sleep(*idle)
			continue
		}
		if !*asJSON {
			label := j.Title
			if label == "" {
				label = firstLineOf(j.Command)
			}
			fmt.Printf("job %s: %s\n", j.ID, label)
		}
		// Jeder Auftrag bekommt seinen eigenen Ordner INNERHALB des gewählten
		// Arbeitsordners. Damit liegen Eingänge und Ergebnisse nie übereinander,
		// und nichts zeigt aus dem Arbeitsordner heraus.
		want := j.Dir
		if strings.TrimSpace(want) == "" {
			want = safeJobFolder(j.ID)
		}
		jobDir, dirErr := resolveJobDir(workDir, want)
		if dirErr != nil {
			exit, out, errText := 1, "", dirErr.Error()
			reportJob(hub, name, j.ID, exit, out, errText, *asJSON)
			if *once {
				return 7
			}
			continue
		}
		// Eingaben aus dem Tauschordner holen, bevor der Befehl läuft.
		inputFailed := ""
		for _, in := range j.Inputs {
			if !*asJSON {
				fmt.Printf("  hole %s\n", in)
			}
			if _, err := pullFile(hub, in, jobDir, !*asJSON); err != nil {
				inputFailed = fmt.Sprintf("Eingabe %s: %v", in, err)
				break
			}
		}
		exit, out, errText := 0, "", inputFailed
		if inputFailed == "" {
			if j.Workflow != "" {
				// Vorlage aus dem Hub holen und hier ausfuehren: der Agent auf dem
				// NAS beschreibt den Auftrag, dieser Rechner kennt ComfyUI.
				var produced string
				var producedFiles []string
				exit, out, errText, produced, producedFiles = runHubWorkflow(hub, j, jobDir)
				// Ohne outputs im Auftrag alles nehmen, was der Lauf erzeugt hat —
				// bei 3D sind das GLB und Vorschaubild.
				if exit == 0 && len(j.Outputs) == 0 {
					j.Outputs = producedFiles
					if len(j.Outputs) == 0 && produced != "" {
						j.Outputs = []string{filepath.Base(produced)}
					}
				}
			} else {
				exit, out, errText = runJob(j, jobDir)
			}
		}
		// Ergebnisse in den Tauschordner legen, damit sie beim NAS ankommen —
		// nur bei Erfolg, halbe Ergebnisse will niemand einsammeln.
		if exit == 0 && errText == "" {
			// Muster wie foto-*.png aufloesen: ein Workflow weiss oft erst nach
			// dem Lauf, wie seine Datei heisst.
			outs := []string{}
			for _, o := range j.Outputs {
				if strings.ContainsAny(o, "*?") {
					if m, gerr := filepath.Glob(filepath.Join(jobDir, o)); gerr == nil {
						for _, f := range m {
							outs = append(outs, filepath.Base(f))
						}
						continue
					}
				}
				outs = append(outs, o)
			}
			for _, o := range outs {
				local := filepath.Join(jobDir, o)
				if !*asJSON {
					fmt.Printf("  lege %s ab\n", o)
				}
				if err := pushFile(hub, local, filepath.Base(o), !*asJSON); err != nil {
					fmt.Fprintf(os.Stderr, "  Ausgabe %s: %v\n", o, err)
					errText = fmt.Sprintf("Ausgabe %s: %v", o, err)
					exit = 1
				}
			}
		}
		reportJob(hub, name, j.ID, exit, out, errText, *asJSON)
		lastJob = time.Now()
		shutdownFired = false
		if *once {
			if exit != 0 {
				return 7
			}
			return 0
		}
	}
}

func reportJob(hub, name, id string, exit int, out, errText string, asJSON bool) {
	var done jobView
	if _, err := hubRequest(hub, http.MethodPost, "/jobs/finish", map[string]any{
		"id": id, "machine": name, "exit": exit, "output": out, "error": errText,
	}, &done); err != nil {
		fmt.Fprintln(os.Stderr, "report:", err)
	}
	if asJSON {
		b, _ := json.Marshal(map[string]any{"ok": exit == 0, "id": id,
			"exit": exit, "output": out, "error": errText})
		fmt.Println(string(b))
		return
	}
	fmt.Printf("  exit %d, %d line(s)\n", exit, strings.Count(strings.TrimSpace(out), "\n")+1)
}

// cmdJob talks to the hub queue from the operator's side.
func cmdJob(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: sesame job submit|list|cancel …")
		return 2
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "submit":
		fs := flag.NewFlagSet("job submit", flag.ExitOnError)
		cfgPath := fs.String("config", "", "sealed bundle (only for the hub URL)")
		hubFlag := fs.String("hub", "", "hub API base URL, overrides the bundle")
		pf := fs.String("passphrase-file", "", "file holding the passphrase")
		command := fs.String("command", "", "command to run on the worker")
		title := fs.String("title", "", "human readable label")
		roles := fs.String("roles", "", "required worker roles, comma separated")
		shell := fs.String("shell", "", "cmd|sh|powershell (default: platform)")
		timeoutS := fs.Int("timeout", 600, "seconds before the job is killed")
		_ = fs.Parse(rest)

		hub := hubURL("", *hubFlag)
		if hub == "" && *cfgPath != "" {
			if cfg, err := loadSealed(*cfgPath, *pf); err == nil {
				hub = hubURL(cfg.Agent.Hub, "")
			}
		}
		if hub == "" {
			fmt.Fprintln(os.Stderr, "error: pass --hub http://host:8080 (or --config with a hub)")
			return 2
		}
		if *command == "" {
			fmt.Fprintln(os.Stderr, "error: --command is required")
			return 2
		}
		spec := map[string]any{"command": *command, "title": *title, "shell": *shell,
			"timeout_s": *timeoutS}
		if *roles != "" {
			var list []string
			for _, r := range strings.Split(*roles, ",") {
				if r = strings.TrimSpace(r); r != "" {
					list = append(list, r)
				}
			}
			spec["roles"] = list
		}
		var j jobView
		if _, err := hubRequest(hub, http.MethodPost, "/jobs", spec, &j); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 6
		}
		fmt.Printf("queued %s (%s)\n", j.ID, j.Status)
		return 0

	case "list":
		fs := flag.NewFlagSet("job list", flag.ExitOnError)
		cfgPath := fs.String("config", "", "sealed bundle (only for the hub URL)")
		hubFlag := fs.String("hub", "", "hub API base URL, overrides the bundle")
		pf := fs.String("passphrase-file", "", "file holding the passphrase")
		status := fs.String("status", "", "queued|running|done|failed|canceled")
		machine := fs.String("machine", "", "only jobs of this machine")
		limit := fs.Int("limit", 20, "how many to show")
		asJSON := fs.Bool("json", false, "machine readable output")
		_ = fs.Parse(rest)

		hub := hubURL("", *hubFlag)
		if hub == "" && *cfgPath != "" {
			if cfg, err := loadSealed(*cfgPath, *pf); err == nil {
				hub = hubURL(cfg.Agent.Hub, "")
			}
		}
		if hub == "" {
			fmt.Fprintln(os.Stderr, "error: pass --hub http://host:8080 (or --config with a hub)")
			return 2
		}
		q := fmt.Sprintf("/jobs?limit=%d&status=%s&machine=%s", *limit, *status, *machine)
		var res struct {
			Count int       `json:"count"`
			Jobs  []jobView `json:"jobs"`
		}
		if _, err := hubRequest(hub, http.MethodGet, q, nil, &res); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 6
		}
		if *asJSON {
			b, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		if res.Count == 0 {
			fmt.Println("no jobs")
			return 0
		}
		for _, j := range res.Jobs {
			label := j.Title
			if label == "" {
				label = firstLineOf(j.Command)
			}
			fmt.Printf("%-10s %-9s %-12s %s\n", j.ID, j.Status, j.Machine, label)
		}
		return 0

	case "cancel":
		fs := flag.NewFlagSet("job cancel", flag.ExitOnError)
		hubFlag := fs.String("hub", "", "hub API base URL")
		id := fs.String("id", "", "job id")
		_ = fs.Parse(rest)
		hub := hubURL("", *hubFlag)
		if hub == "" || *id == "" {
			fmt.Fprintln(os.Stderr, "usage: sesame job cancel --hub http://host:8080 --id <job>")
			return 2
		}
		var j jobView
		if _, err := hubRequest(hub, http.MethodPost, "/jobs/cancel", map[string]any{"id": *id}, &j); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 6
		}
		fmt.Printf("%s → %s\n", j.ID, j.Status)
		return 0
	}
	fmt.Fprintln(os.Stderr, "usage: sesame job submit|list|cancel …")
	return 2
}

// ---------------------------------------------------------------- capabilities & install

// Capability describes what a machine can do. The hub uses it to decide which
// job may run where; the UI uses it to show what is missing.
type Capability struct {
	Host     string            `json:"host"`
	OS       string            `json:"os"`
	Arch     string            `json:"arch"`
	CPUCores int               `json:"cpu_cores"`
	RAMGB    int               `json:"ram_gb"`
	DiskFree int               `json:"disk_free_gb"`
	GPUs     []GPU             `json:"gpus"`
	Tools    map[string]string `json:"tools"`
	// DesktopVersion ist die Fassung der Desktop-EXE, wenn der Desktop seinen
	// Pfad meldet (er startet den Kern als Kindprozess).
	DesktopVersion string          `json:"desktop_version,omitempty"`
	Features       map[string]bool `json:"features"`
	Roles          []string        `json:"roles"`
	CheckedAt      string          `json:"checked_at"`
}

type GPU struct {
	Name   string `json:"name"`
	VRAMGB int    `json:"vram_gb"`
}

func firstLineOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

// runTimeout runs a helper with a hard deadline. Capability detection must never
// block the tunnel or the heartbeat: on Windows an elevated process can sit in
// nvidia-smi or powershell indefinitely while the GPU is busy.
func runTimeout(d time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// which returns the path of a tool, or "" when it is not installed.
// which sucht ein Programm im PATH — und überspringt dabei die
// Microsoft-Store-Platzhalter. Unter Windows legt der Store 0-Byte-Hüllen in
// ...\WindowsApps ab, die beim Aufruf nur "Python wurde nicht gefunden"
// melden. Sie stehen im PATH vor der echten Installation; wer den ersten
// Treffer nimmt, meldet "Python ist da", obwohl keiner läuft.
func which(name string) string {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		for _, ext := range pathExtensions() {
			cand := filepath.Join(dir, name+ext)
			fi, err := os.Stat(cand)
			if err != nil || fi.IsDir() {
				continue
			}
			if isStoreStub(cand, fi) {
				continue
			}
			return cand
		}
	}
	return ""
}

// isStoreStub erkennt Store-Verknüpfungen: eigener Ordner oder leere Datei.
func isStoreStub(path string, fi os.FileInfo) bool {
	if strings.Contains(strings.ToLower(path), "\\windowsapps\\") {
		return true
	}
	if runtime.GOOS == "windows" && fi.Size() == 0 {
		return true
	}
	return false
}

// pathExtensions sind die Endungen, die beim Suchen angehängt werden.
func pathExtensions() []string {
	if runtime.GOOS != "windows" {
		return []string{""}
	}
	out := []string{}
	for _, e := range strings.Split(os.Getenv("PATHEXT"), ";") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, strings.ToLower(e))
		}
	}
	if len(out) == 0 {
		out = []string{".exe", ".cmd", ".bat"}
	}
	return out
}

func gatherCapabilities() Capability {
	host, _ := os.Hostname()
	c := Capability{
		Host: host, OS: runtime.GOOS, Arch: runtime.GOARCH,
		Tools: map[string]string{}, Features: map[string]bool{},
		CheckedAt: time.Now().Format(time.RFC3339),
	}
	// Der eigene Ort: damit der Hub (oder ein Agent) genau DIESE Datei zum
	// Aktualisieren ansprechen kann - "update" ist ein Befehl des Clients.
	if p := selfPath(); p != "" {
		c.Tools["sesame"] = p
	}
	// Der Desktop meldet sich beim Start; damit weiss der Hub, welche Datei
	// zu tauschen ist und wie alt sie ist.
	reportDesktop(c.Tools)
	if desktopVersion != "" {
		c.DesktopVersion = desktopVersion
	}
	c.CPUCores = runtime.NumCPU()

	switch runtime.GOOS {
	case "windows":
		if out, err := runTimeout(5*time.Second, "powershell", "-NoProfile", "-Command",
			"[math]::Round((Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory/1GB)"); err == nil {
			c.RAMGB, _ = strconv.Atoi(firstLineOf(out))
		}
		if out, err := runTimeout(5*time.Second, "powershell", "-NoProfile", "-Command",
			"[math]::Round((Get-PSDrive C).Free/1GB)"); err == nil {
			c.DiskFree, _ = strconv.Atoi(firstLineOf(out))
		}
		if out, err := runTimeout(5*time.Second, "nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader,nounits"); err == nil {
			for _, line := range strings.Split(out, "\n") {
				parts := strings.Split(line, ",")
				if len(parts) < 2 {
					continue
				}
				mb, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
				c.GPUs = append(c.GPUs, GPU{Name: strings.TrimSpace(parts[0]), VRAMGB: mb / 1024})
			}
		}
	case "darwin":
		if out, err := runTimeout(3*time.Second, "sysctl", "-n", "hw.memsize"); err == nil {
			if n, err := strconv.ParseInt(firstLineOf(out), 10, 64); err == nil {
				c.RAMGB = int(n / (1 << 30))
			}
		}
		if out, err := runTimeout(3*time.Second, "sysctl", "-n", "hw.model"); err == nil {
			c.GPUs = append(c.GPUs, GPU{Name: firstLineOf(out), VRAMGB: 0})
		}
	default:
		if b, err := os.ReadFile("/proc/meminfo"); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(line, "MemTotal:") {
					fields := strings.Fields(line)
					if len(fields) > 1 {
						if kb, err := strconv.Atoi(fields[1]); err == nil {
							c.RAMGB = kb / (1024 * 1024)
						}
					}
				}
			}
		}
		if out, err := runTimeout(3*time.Second, "df", "-Pk", "/"); err == nil {
			lines := strings.Split(strings.TrimSpace(out), "\n")
			if len(lines) > 1 {
				fields := strings.Fields(lines[len(lines)-1])
				if len(fields) > 3 {
					if kb, err := strconv.Atoi(fields[3]); err == nil {
						c.DiskFree = kb / (1024 * 1024)
					}
				}
			}
		}
		if out, err := runTimeout(5*time.Second, "nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader,nounits"); err == nil {
			for _, line := range strings.Split(out, "\n") {
				parts := strings.Split(line, ",")
				if len(parts) < 2 {
					continue
				}
				mb, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
				c.GPUs = append(c.GPUs, GPU{Name: strings.TrimSpace(parts[0]), VRAMGB: mb / 1024})
			}
		}
	}

	for _, tool := range []string{"python", "python3", "git", "blender", "docker", "ssh", "ssh-keygen"} {
		if p := which(tool); p != "" {
			c.Tools[tool] = p
		}
	}
	// ComfyUI is not on PATH; checkouts and portable distros are found by findComfyUI.
	if p := findComfyUI(); p != "" {
		c.Tools["comfyui"] = p
	}
	// Katalog-Fundorte ueberlagern alles: Festlegung, Prozesse, Registry,
	// Pfad und Suche. Der Hub sieht so, wo die Programme wirklich liegen
	// (F: statt C:\AI ...), und braucht keine vorgegebenen Pfade mehr.
	if specs := fetchCatalog(activeHubURL()); len(specs) > 0 {
		for _, t := range specs {
			if f := findTool(t); f.Path != "" {
				c.Tools[t.Name] = f.Path
			}
		}
	}

	_, tunErr := os.Stat("/dev/net/tun")
	c.Features["tun"] = tunErr == nil || runtime.GOOS == "windows"
	c.Features["admin"] = privEscalated()
	c.Features["ssh_server"] = runtime.GOOS != "windows" ||
		which("sshd") != "" || fileExists(`C:\ProgramData\ssh\sshd_config`)

	// Studio-Werkzeuge: der Chat-Agent auf dem NAS baut Auftraege aus diesen
	// Pfaden, statt sie zu raten. Gefunden wird der Studio-Ordner ueber eine
	// kurze Kandidatenliste und ein optionales SESAME_STUDIO_ROOT.
	for _, root := range studioRoots() {
		comfy := filepath.Join(root, "tools", "comfy.py")
		if !fileExists(comfy) {
			continue
		}
		c.Tools["comfy"] = comfy
		c.Tools["studio"] = root
		for _, py := range []string{
			filepath.Join(root, "venv", "Scripts", "python.exe"),
			filepath.Join(root, "venv", "bin", "python3"),
		} {
			if fileExists(py) {
				c.Tools["python"] = py
				break
			}
		}
		break
	}

	// Roles are the labels the scheduler matches on.
	if len(c.GPUs) > 0 {
		c.Roles = append(c.Roles, "gpu")
		for _, g := range c.GPUs {
			if g.VRAMGB >= 12 {
				c.Roles = append(c.Roles, "gpu-large")
			}
		}
	}
	if c.Tools["comfyui"] != "" {
		c.Roles = append(c.Roles, "comfyui")
	}
	if c.Tools["blender"] != "" {
		c.Roles = append(c.Roles, "blender")
	}
	return c
}

// findComfyUI looks for a ComfyUI install: a plain checkout (ComfyUI/main.py) or a
// portable distro layout (.../ComfyUI/main.py with python_embeded next to it). An
// explicit path can be forced with SESAME_COMFYUI (full path to main.py).
// The scan runs under a hard time budget: a hanging volume (e.g. an empty optical
// drive) must never stall capability gathering and with it the heartbeat.
func findComfyUI() string {
	if p := strings.TrimSpace(os.Getenv("SESAME_COMFYUI")); p != "" && fileExists(p) {
		return p
	}
	done := make(chan string, 1)
	go func() { done <- scanForComfyUI() }()
	select {
	case p := <-done:
		return p
	case <-time.After(10 * time.Second):
		return ""
	}
}

// scanForComfyUI checks the cheap fixed layouts first, then walks at most three
// levels deep for a folder named "ComfyUI*" containing main.py. System and
// dependency trees are pruned and the walk is bounded in size.
func scanForComfyUI() string {
	skip := map[string]bool{
		"windows": true, "program files": true, "program files (x86)": true,
		"programdata": true, "$recycle.bin": true, "system volume information": true,
		"appdata": true, "node_modules": true, ".git": true, "__pycache__": true,
	}
	bases := []string{"."}
	if home, err := os.UserHomeDir(); err == nil {
		bases = append(bases, home)
	}
	if runtime.GOOS == "windows" {
		for _, d := range []string{"C", "D", "E", "F"} {
			bases = append(bases, d+`:\`)
		}
	} else {
		bases = append(bases, "/opt", "/srv")
	}
	// feste Layouts: Checkout und Distro mit eingebettetem Python
	for _, base := range bases {
		for _, rel := range []string{
			filepath.Join("ComfyUI", "main.py"),
			filepath.Join("comfyui", "main.py"),
			filepath.Join("ComfyUI-Easy-Install", "ComfyUI", "main.py"),
		} {
			if p := filepath.Join(base, rel); fileExists(p) {
				return p
			}
		}
	}
	// begrenzte Suche: drei Ebenen, hoechstens 4000 Ordner je Basis
	for _, base := range bases {
		type item struct {
			dir   string
			depth int
		}
		queue := []item{{base, 0}}
		seen := 0
		for len(queue) > 0 && seen < 4000 {
			it := queue[0]
			queue = queue[1:]
			entries, err := os.ReadDir(it.dir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				seen++
				name := strings.ToLower(e.Name())
				p := filepath.Join(it.dir, e.Name())
				if skip[name] {
					continue
				}
				if strings.HasPrefix(name, "comfyui") && fileExists(filepath.Join(p, "main.py")) {
					return filepath.Join(p, "main.py")
				}
				if it.depth < 3 {
					queue = append(queue, item{p, it.depth + 1})
				}
			}
		}
	}
	return ""
}

// studioRoots sind die Orte, an denen die Studio-Installation liegen kann.
func studioRoots() []string {
	roots := []string{}
	if r := strings.TrimSpace(os.Getenv("SESAME_STUDIO_ROOT")); r != "" {
		roots = append(roots, r)
	}
	roots = append(roots, `C:\AI\Studio`, `C:\Studio`, "/opt/studio")
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, "Studio"))
	}
	return roots
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func cmdCapabilities(args []string) int {
	fs := flag.NewFlagSet("capabilities", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "machine readable (default is a table)")
	out := fs.String("out", "", "also write the JSON to this file")
	_ = fs.Parse(args)

	c := gatherCapabilities()
	b, _ := json.MarshalIndent(c, "", "  ")
	if *out != "" {
		if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
	}
	if *asJSON || *out != "" {
		fmt.Println(string(b))
		return 0
	}
	fmt.Printf("%s — %s/%s\n", c.Host, c.OS, c.Arch)
	fmt.Printf("  cpu      : %d cores\n", c.CPUCores)
	fmt.Printf("  ram      : %d GB   disk free: %d GB\n", c.RAMGB, c.DiskFree)
	if len(c.GPUs) == 0 {
		fmt.Printf("  gpu      : none detected\n")
	}
	for _, g := range c.GPUs {
		fmt.Printf("  gpu      : %s (%d GB)\n", g.Name, g.VRAMGB)
	}
	fmt.Printf("  roles    : %s\n", strings.Join(c.Roles, ", "))
	fmt.Printf("  tools    :\n")
	keys := make([]string, 0, len(c.Tools))
	for k := range c.Tools {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("    %-10s %s\n", k, c.Tools[k])
	}
	return 0
}

// InstallStep is one row in the setup checklist.
type InstallStep struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	State    string `json:"state"`   // ok | missing | manual
	Auto     bool   `json:"auto"`    // can sesame do it itself
	Command  string `json:"command"` // for manual steps
	Requires string `json:"requires,omitempty"`
}

func setupSteps(c Capability) []InstallStep {
	var steps []InstallStep

	sshState := "missing"
	if c.Features["ssh_server"] {
		sshState = "ok"
	}
	steps = append(steps, InstallStep{
		ID: "ssh", Title: "SSH server",
		Detail: "lets an operator (and the fleet) reach this machine",
		State:  sshState, Auto: true,
	})

	auto := "missing"
	if fileExists(autostartPath()) {
		auto = "ok"
	}
	steps = append(steps, InstallStep{
		ID: "autostart", Title: "Keep the tunnel running",
		Detail: "starts the tunnel at login and restarts it on failure",
		State:  auto, Auto: true, Requires: "a sealed config",
	})

	if _, ok := c.Tools["python3"]; !ok {
		if _, ok2 := c.Tools["python"]; !ok2 {
			cmd := map[string]string{
				"windows": "winget install -e --id Python.Python.3.12",
				"darwin":  "brew install python@3.12",
				"linux":   "sudo apt install python3 python3-venv",
			}[c.OS]
			steps = append(steps, InstallStep{
				ID: "python", Title: "Python 3", Detail: "needed by most workloads",
				State: "missing", Auto: false, Command: cmd,
			})
		}
	}

	if _, ok := c.Tools["git"]; !ok {
		cmd := map[string]string{
			"windows": "winget install -e --id Git.Git",
			"darwin":  "brew install git",
			"linux":   "sudo apt install git",
		}[c.OS]
		steps = append(steps, InstallStep{
			ID: "git", Title: "Git", Detail: "needed to fetch workloads",
			State: "missing", Auto: false, Command: cmd,
		})
	}

	if _, ok := c.Tools["comfyui"]; !ok {
		steps = append(steps, InstallStep{
			ID: "comfyui", Title: "ComfyUI",
			Detail: "image generation worker — large download (models are not included)",
			State:  "manual", Auto: false,
			Command: "git clone https://github.com/comfyanonymous/ComfyUI && cd ComfyUI && pip install -r requirements.txt",
		})
	}
	if _, ok := c.Tools["blender"]; !ok {
		cmd := map[string]string{
			"windows": "winget install -e --id BlenderFoundation.Blender",
			"darwin":  "brew install --cask blender",
			"linux":   "sudo snap install blender --classic",
		}[c.OS]
		steps = append(steps, InstallStep{
			ID: "blender", Title: "Blender", Detail: "rendering and 3D workloads",
			State: "manual", Auto: false, Command: cmd,
		})
	}
	return steps
}

func autostartPath() string {
	switch runtime.GOOS {
	case "windows":
		base := os.Getenv("LOCALAPPDATA")
		return filepath.Join(base, "sesame", "autostart.flag")
	case "darwin":
		home, _ := os.UserHomeDir()
		return filepath.Join(home, "Library", "LaunchAgents", "de.sesame.tunnel.plist")
	default:
		return "/etc/systemd/system/sesame.service"
	}
}

// applyStep performs the automatable steps. Heavy tools are never installed
// silently — they stay manual on purpose.
func applyStep(id string) (string, error) {
	switch id {
	case "ssh":
		if runtime.GOOS == "windows" {
			if out, err := run("powershell", "-NoProfile", "-Command",
				"$c=Get-WindowsCapability -Online -Name 'OpenSSH.Server*'; if($c.State -ne 'Installed'){Add-WindowsCapability -Online -Name $c.Name}; Set-Service sshd -StartupType Automatic; Start-Service sshd"); err != nil {
				return "", fmt.Errorf("%v (%s)", err, firstLineOf(out))
			}
			return "OpenSSH server installed and running", nil
		}
		if runtime.GOOS == "darwin" {
			if out, err := run("systemsetup", "-setremotelogin", "on"); err != nil {
				return "", fmt.Errorf("%v (%s)", err, firstLineOf(out))
			}
			return "remote login enabled", nil
		}
		if out, err := run("systemctl", "enable", "--now", "ssh"); err != nil {
			if out2, err2 := run("systemctl", "enable", "--now", "sshd"); err2 != nil {
				return "", fmt.Errorf("%v (%s)", err, firstLineOf(out+out2))
			}
		}
		return "sshd enabled", nil
	case "autostart":
		return "", errors.New("run: sesame install --apply autostart --config <bundle> (needs the config path)")
	}
	return "", fmt.Errorf("unknown step %q", id)
}

func cmdInstall(args []string) int {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "machine readable plan")
	apply := fs.String("apply", "", "comma separated step ids to execute")
	cfg := fs.String("config", "", "sealed config, needed by the autostart step")
	_ = fs.Parse(args)

	c := gatherCapabilities()
	steps := setupSteps(c)

	if *apply != "" {
		for _, id := range strings.Split(*apply, ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if id == "autostart" {
				if *cfg == "" {
					fmt.Fprintln(os.Stderr, "error: autostart needs --config <bundle>")
					return 2
				}
				msg, err := installAutostart(*cfg)
				if err != nil {
					fmt.Fprintln(os.Stderr, "error:", err)
					return 5
				}
				fmt.Println("✓", msg)
				continue
			}
			msg, err := applyStep(id)
			if err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				return 5
			}
			fmt.Println("✓", msg)
		}
		steps = setupSteps(gatherCapabilities())
	}

	if *asJSON {
		b, _ := json.MarshalIndent(map[string]any{
			"version": version, "host": c.Host, "steps": steps, "capabilities": c,
		}, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Printf("setup — %s (%s)\n\n", c.Host, c.OS)
	for _, s := range steps {
		mark := map[string]string{"ok": "ok  ", "missing": "FEHLT", "manual": "manuell"}[s.State]
		fmt.Printf("  [%s] %-16s %s\n", mark, s.Title, s.Detail)
		if s.State == "missing" && s.Command != "" {
			fmt.Printf("              %s\n", s.Command)
		}
		if s.State == "missing" && s.Auto {
			fmt.Printf("              install: sesame install --apply %s\n", s.ID)
		}
	}
	fmt.Println()
	return 0
}

// installAutostart registers a scheduled task (Windows) or systemd unit.
func installAutostart(cfgPath string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "windows":
		flagDir := filepath.Dir(autostartPath())
		_ = os.MkdirAll(flagDir, 0o755)
		ps := fmt.Sprintf(`$a=New-ScheduledTaskAction -Execute '%s' -Argument 'up --config "%s" --json'; `+
			`$t=New-ScheduledTaskTrigger -AtLogOn; `+
			`$s=New-ScheduledTaskSettingsSet -Hidden -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -ExecutionTimeLimit ([TimeSpan]::Zero); `+
			`Register-ScheduledTask -TaskName 'sesame' -Action $a -Trigger $t -Settings $s -RunLevel Highest -Force | Out-Null`, exe, cfgPath)
		if out, err := run("powershell", "-NoProfile", "-Command", ps); err != nil {
			return "", fmt.Errorf("%v (%s)", err, firstLineOf(out))
		}
		if err := os.WriteFile(autostartPath(), []byte(cfgPath+"\n"), 0o644); err != nil {
			return "", err
		}
		return "scheduled task 'sesame' created (runs at logon, restarts on failure)", nil
	case "darwin":
		home, _ := os.UserHomeDir()
		dir := filepath.Join(home, "Library", "LaunchAgents")
		_ = os.MkdirAll(dir, 0o755)
		plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>de.sesame.tunnel</string>
  <key>ProgramArguments</key><array><string>%s</string><string>up</string><string>--config</string><string>%s</string></array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
</dict></plist>`, exe, cfgPath)
		if err := os.WriteFile(autostartPath(), []byte(plist), 0o644); err != nil {
			return "", err
		}
		_, _ = run("launchctl", "load", "-w", autostartPath())
		return "launchd agent de.sesame.tunnel installed", nil
	default:
		unit := fmt.Sprintf(`[Unit]
Description=sesame tunnel
After=network-online.target

[Service]
ExecStart=%s up --config %s --json
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`, exe, cfgPath)
		p := autostartPath()
		if err := os.WriteFile(p, []byte(unit), 0o644); err != nil {
			return "", err
		}
		if out, err := run("systemctl", "daemon-reload"); err != nil {
			return "", fmt.Errorf("%v (%s)", err, firstLineOf(out))
		}
		if out, err := run("systemctl", "enable", "--now", "sesame"); err != nil {
			return "", fmt.Errorf("%v (%s)", err, firstLineOf(out))
		}
		return "systemd unit sesame enabled", nil
	}
}

// ---------------------------------------------------------------- UI

const uiHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>sesame</title>
<style>
  :root{--bg:#0f1115;--card:#171a21;--line:#262b36;--fg:#e6e9ef;--dim:#8b93a5;
        --ok:#4ade80;--bad:#f87171;--accent:#60a5fa}
  *{box-sizing:border-box}
  body{margin:0;background:var(--bg);color:var(--fg);font:14px/1.5 ui-sans-serif,system-ui,-apple-system,"Segoe UI",Roboto,sans-serif}
  header{display:flex;align-items:center;gap:14px;padding:18px 24px;border-bottom:1px solid var(--line);position:sticky;top:0;background:rgba(15,17,21,.92);backdrop-filter:blur(8px);z-index:5}
  h1{font-size:16px;margin:0;font-weight:600;letter-spacing:.2px}
  h1 span{color:var(--dim);font-weight:400}
  .pill{display:inline-flex;align-items:center;gap:8px;padding:5px 12px;border-radius:999px;font-size:12px;font-weight:600;border:1px solid var(--line)}
  .dot{width:8px;height:8px;border-radius:50%;background:var(--dim)}
  .up .dot{background:var(--ok);box-shadow:0 0 10px var(--ok)}
  .down .dot{background:var(--bad)}
  main{max-width:1180px;margin:0 auto;padding:24px;display:grid;grid-template-columns:1fr 1fr;gap:18px}
  .card{background:var(--card);border:1px solid var(--line);border-radius:14px;padding:18px}
  .card h2{font-size:12px;text-transform:uppercase;letter-spacing:.9px;color:var(--dim);margin:0 0 14px;font-weight:600}
  .grid{display:grid;grid-template-columns:130px 1fr;gap:6px 14px;font-size:13px}
  .grid .k{color:var(--dim)}
  .grid .v{word-break:break-all}
  .row{display:flex;gap:10px;flex-wrap:wrap;margin-top:16px}
  button{background:#222836;color:var(--fg);border:1px solid var(--line);border-radius:9px;padding:9px 15px;font-size:13px;font-weight:500;cursor:pointer;transition:.15s}
  button:hover{border-color:#3a4356;background:#262d3d}
  button.primary{background:var(--accent);border-color:var(--accent);color:#06101f;font-weight:600}
  button.primary:hover{background:#79b4fb}
  button.danger{border-color:#5a2a2a;color:#fca5a5}
  button:disabled{opacity:.45;cursor:not-allowed}
  input,textarea,select{width:100%;background:#10131a;border:1px solid var(--line);border-radius:8px;color:var(--fg);padding:9px 11px;font:inherit;font-size:13px}
  input:focus,textarea:focus,select:focus{outline:none;border-color:var(--accent)}
  textarea{resize:vertical;min-height:64px;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:12px}
  label{display:block;font-size:11px;color:var(--dim);margin:12px 0 5px;text-transform:uppercase;letter-spacing:.7px}
  .two{display:grid;grid-template-columns:1fr 1fr;gap:12px}
  .log{grid-column:1/-1}
  pre{background:#0c0e13;border:1px solid var(--line);border-radius:10px;padding:14px;height:180px;overflow:auto;font-size:12px;line-height:1.6;margin:0;color:#b9c2d4}
  .muted{color:var(--dim);font-size:12px}
  .warn{color:#fbbf24}
  #toast{position:fixed;bottom:22px;right:22px;background:#1c2333;border:1px solid var(--line);border-left:3px solid var(--accent);border-radius:10px;padding:12px 16px;font-size:13px;opacity:0;transform:translateY(8px);transition:.2s;pointer-events:none;max-width:420px}
  #toast.show{opacity:1;transform:none}
  @media(max-width:900px){main{grid-template-columns:1fr}}
</style>
</head>
<body>
<header>
  <h1>sesame <span id="ver"></span></h1>
  <div id="pill" class="pill down"><span class="dot"></span><span id="pillText">checking</span></div>
  <div style="flex:1"></div>
  <div class="muted" id="agent"></div>
</header>

<main>
  <section class="card" style="grid-column:1/-1">
    <h2>So geht's</h2>
    <div id="steps" style="display:grid;grid-template-columns:repeat(auto-fit,minmax(190px,1fr));gap:10px">
      <div class="step" data-s="1"><b>1. Datei wählen</b><div class="muted">Dein Bundle (.sesame) aus dem Chat auf dem NAS.</div></div>
      <div class="step" data-s="2"><b>2. Passphrase</b><div class="muted">Dieselbe, die beim Ausstatten angezeigt wurde.</div></div>
      <div class="step" data-s="3"><b>3. Verbinden</b><div class="muted">Knopf drücken — der Tunnel steht nach wenigen Sekunden.</div></div>
      <div class="step" data-s="4"><b>4. Läuft</b><div class="muted">Adresse und SSH stehen unten. Dieses Fenster darf zu.</div></div>
    </div>
    <div class="muted" style="margin-top:12px" id="plain">noch keine Verbindung</div>
  </section>
  <section class="card">
    <h2>Connection</h2>
    <div class="grid">
      <div class="k">Interface</div><div class="v" id="iface">—</div>
      <div class="k">Addresses</div><div class="v" id="addrs">—</div>
      <div class="k">Peers</div><div class="v" id="peers">—</div>
      <div class="k">Public key</div><div class="v" id="pubkey">—</div>
      <div class="k">Since</div><div class="v" id="since">—</div>
      <div class="k">OS</div><div class="v" id="os">—</div>
      <div class="k">Last error</div><div class="v" id="err">—</div>
    </div>
    <div class="row">
      <button class="danger" id="btnDown">Trennen</button>
      <button id="btnRefresh">Aktualisieren</button>
    </div>
  </section>

  <section class="card">
    <h2>Bundle</h2>
    <label>Datei in <span class="muted" id="cwd"></span></label>
    <select id="fileSel"><option value="">— keine —</option></select>
    <div style="display:flex;gap:8px;align-items:center;margin-top:8px">
      <input id="bundleFile" type="file" accept=".sesame" style="display:none">
      <button id="btnPickFile">Bundle wählen…</button>
      <span class="muted" id="pickHint">oder ablegen: <code id="dropHint">.sesame</code></span>
    </div>
    <label>Passphrase</label>
    <input id="pass" type="password" placeholder="passphrase for this file" autocomplete="off">
    <div class="row">
      <button id="btnLoad">Im Editor öffnen</button>
      <button id="btnUpFile" class="primary">Verbinden</button>
    </div>
    <div class="muted" style="margin-top:14px">The passphrase never leaves this process. Nothing is written to disk except the sealed file you create.</div>
  </section>

  <details style="grid-column:1/-1">
    <summary style="cursor:pointer;color:var(--dim);padding:8px 0;font-size:12px;text-transform:uppercase;letter-spacing:.9px">Erweitert: Config selbst bauen</summary>
    <section class="card" style="margin-top:10px">

    <div class="two">
      <div>
        <label>Machine name</label>
        <input id="fName" placeholder="workshop-pc">
        <label>Tunnel addresses</label>
        <input id="fAddr" placeholder="10.88.0.7/32, fd00::7/128">
        <label>Peer endpoint</label>
        <input id="fEndpoint" placeholder="hub.example.com:51820">
        <label>Allowed IPs</label>
        <input id="fAllowed" placeholder="10.88.0.0/24">
      </div>
      <div>
        <label>Private key (base64)</label>
        <input id="fPriv" placeholder="from keygen">
        <label>Peer public key (base64)</label>
        <input id="fPeerPub" placeholder="hub public key">
        <label>Status file</label>
        <input id="fStatus" placeholder="/var/lib/sesame/status.json">
        <label>SSH authorized keys (one per line)</label>
        <textarea id="fKeys" placeholder="ssh-ed25519 AAAA… agent@hub"></textarea>
      </div>
    </div>
    <div class="row">
      <button id="btnKeys">Generate keypair</button>
      <button class="primary" id="btnSeal">Seal to file</button>
      <button id="btnClear">Clear</button>
    </div>
    </section>
  </details>

  <section class="card" style="grid-column:1/-1">
    <h2>Setup &amp; capabilities</h2>
    <div class="muted" id="capsLine">—</div>
    <div id="setupRows" style="margin-top:12px"></div>
  </section>

  <section class="card log">
    <h2>Log</h2>
    <pre id="log"></pre>
  </section>
  <div class="card" id="toolPathsCard">
    <h2>Werkzeuge &amp; Fundorte</h2>
    <div class="muted">Wo ein Programm liegt, meldet dieser Rechner selbst. Eine Festlegung hier schlaegt jede Erkennung und geht mit dem Herzschlag an den Hub.</div>
    <div id="tpList" class="grid" style="margin-top:12px"></div>
    <label>Werkzeug</label>
    <select id="tpName"></select>
    <label>Ordner der Installation</label>
    <input id="tpPath" placeholder="z. B. F:\ComfyUI">
    <div class="row">
      <button class="primary" onclick="tpSet()">Pfad festlegen</button>
      <button class="danger" onclick="tpClear()">Festlegung aufheben</button>
    </div>
    <div class="muted" id="tpMsg"></div>
  </div>
</main>
<div id="toast"></div>

<script>
var TOKEN = new URLSearchParams(location.search).get('t') || '';
var state = {};

function toast(msg, bad){
  var t = document.getElementById('toast');
  t.textContent = msg;
  t.style.borderLeftColor = bad ? '#f87171' : '#60a5fa';
  t.classList.add('show');
  clearTimeout(window._tt);
  window._tt = setTimeout(function(){ t.classList.remove('show'); }, 4200);
}

function api(path, body){
  var opt = { headers: { 'X-Sesame-Token': TOKEN } };
  if (body !== undefined){
    opt.method = 'POST';
    opt.headers['Content-Type'] = 'application/json';
    opt.body = JSON.stringify(body);
  }
  return fetch('/api/' + path, opt).then(function(r){
    return r.json().catch(function(){ return { ok:false, error:'HTTP ' + r.status }; });
  });
}

function set(id, v){ document.getElementById(id).textContent = (v === undefined || v === null || v === '') ? '—' : v; }

function render(s){
  state = s;
  var st = s.status || {};
  var pill = document.getElementById('pill');
  pill.className = 'pill ' + (st.ok ? 'up' : 'down');
  document.getElementById('pillText').textContent = st.ok ? 'verbunden' : 'nicht verbunden';
  document.getElementById('ver').textContent = 'v' + (s.version || '');
  document.getElementById('agent').textContent = st.agent || '';
  set('os', st.os);
  set('iface', st.interface);
  set('addrs', (st.addresses || []).join(', '));
  set('peers', st.peers);
  set('pubkey', st.public_key);
  set('since', st.since);
  set('err', st.error);
  document.getElementById('err').className = 'v' + (st.error ? ' warn' : '');
  document.getElementById('cwd').textContent = s.cwd || '';
  document.getElementById('btnDown').disabled = !st.ok;
  document.getElementById('log').textContent = (s.log || []).join('\n');
  var logEl = document.getElementById('log');
  logEl.scrollTop = logEl.scrollHeight;

  // Anleitung: aktuellen Schritt hervorheben
  var step = 1;
  if (st.ok) { step = 4; }
  else if (document.getElementById('fileSel').value) { step = document.getElementById('pass').value ? 3 : 2; }
  Array.prototype.forEach.call(document.querySelectorAll('#steps .step'), function(el){
    var n = parseInt(el.getAttribute('data-s'), 10);
    var active = (n === step) || (n < step);
    el.style.borderColor = active ? 'var(--ok)' : 'var(--line)';
    el.style.boxShadow = (n === step) ? '0 0 0 1px var(--ok) inset' : 'none';
    el.style.opacity = (n < step) ? '.75' : (n === step ? '1' : '.55');
  });
  var plain = document.getElementById('plain');
  if (st.ok) {
    var sshBit = '';
    var sshState = (st.ssh || '').toLowerCase();
    if (sshState.indexOf('disabled') >= 0 || sshState.indexOf('aus') === 0) {
      sshBit = ' SSH ist in dieser Konfiguration abgeschaltet.';
    } else if (sshState) {
      sshBit = ' SSH: ' + st.ssh;
    }
    plain.textContent = 'Verbindung steht' + (st.addresses && st.addresses.length ? ' · Adresse ' + st.addresses.join(', ') : '')
      + (st.since ? ' · seit ' + st.since : '') + '.' + sshBit;
    plain.style.color = 'var(--ok)';
  } else if (st.error) {
    plain.textContent = 'Nicht verbunden: ' + st.error;
    plain.style.color = '#f87171';
  } else {
    plain.textContent = 'Nicht verbunden. Datei wählen, Passphrase eingeben, Verbinden.';
    plain.style.color = '';
  }
  var sel = document.getElementById('fileSel');
  var cur = sel.value;
  var files = s.files || [];
  if (sel.options.length - 1 !== files.length){
    sel.innerHTML = '<option value="">— none —</option>';
    files.forEach(function(f){
      var o = document.createElement('option');
      o.value = f; o.textContent = f;
      sel.appendChild(o);
    });
    sel.value = files.indexOf(cur) >= 0 ? cur : (files[0] || '');
  }
}

function capsRow(st){
  var color = st.state === 'ok' ? '#4ade80' : (st.state === 'missing' ? '#f87171' : '#fbbf24');
  var action;
  if (st.state === 'ok') {
    action = '<span class="muted">ok</span>';
  } else if (st.auto) {
    action = '<button data-step="' + st.id + '">Install</button>';
  } else if (st.command) {
    action = '<button data-copy="' + encodeURIComponent(st.command) + '">Copy command</button>';
  } else {
    action = '<span class="muted">manual</span>';
  }
  return '<div style="display:flex;align-items:center;gap:12px;padding:8px 0;border-top:1px solid var(--line)">'
    + '<span style="width:9px;height:9px;border-radius:50%;background:' + color + ';flex:0 0 auto"></span>'
    + '<div style="flex:1"><div>' + st.title + '</div><div class="muted">' + st.detail + '</div></div>'
    + action + '</div>';
}

function renderSetup(d){
  var c = d.capabilities || {};
  var gpu = (c.gpus && c.gpus.length) ? c.gpus.map(function(g){ return g.name + ' (' + g.vram_gb + ' GB)'; }).join(', ') : 'keine GPU';
  document.getElementById('capsLine').textContent =
    c.host + ' · ' + c.os + '/' + c.arch + ' · ' + c.cpu_cores + ' Kerne · ' + c.ram_gb + ' GB RAM · '
    + c.disk_free_gb + ' GB frei · ' + gpu + (c.roles && c.roles.length ? ' · Rollen: ' + c.roles.join(', ') : '');
  document.getElementById('setupRows').innerHTML = (d.steps || []).map(capsRow).join('');
  Array.prototype.forEach.call(document.querySelectorAll('#setupRows button[data-step]'), function(b){
    b.onclick = function(){
      b.disabled = true;
      api('install', { step: b.getAttribute('data-step'), config: document.getElementById('fileSel').value })
        .then(function(r){ toast(r.ok ? r.message : (r.error || 'failed'), !r.ok); loadCaps(); });
    };
  });
  Array.prototype.forEach.call(document.querySelectorAll('#setupRows button[data-copy]'), function(b){
    b.onclick = function(){
      navigator.clipboard.writeText(decodeURIComponent(b.getAttribute('data-copy')))
        .then(function(){ toast('command copied'); });
    };
  });
}

function loadCaps(){ api('capabilities').then(function(d){ if (d && d.steps) renderSetup(d); }).catch(function(){}); }

function poll(){ api('state').then(render).catch(function(){}); }

document.getElementById('btnRefresh').onclick = poll;


document.getElementById('btnPickFile').onclick = function () {
  document.getElementById('bundleFile').click();
};
document.getElementById('bundleFile').onchange = function () {
  var f = this.files && this.files[0];
  if (!f) return;
  var fd = new FormData();
  fd.append('file', f);
  var hint = document.getElementById('pickHint');
  hint.textContent = 'wird geladen …';
  fetch('/api/bundle', { method: 'POST', body: fd, headers: { 'X-Sesame-Token': TOKEN } })
    .then(function (r) { return r.json(); })
    .then(function (d) {
      if (!d.ok) { hint.textContent = d.error || 'fehlgeschlagen'; return; }
      hint.textContent = d.file + ' abgelegt (' + d.bytes + ' Bytes)';
      poll();
      setTimeout(function () {
        var sel = document.getElementById('fileSel');
        if (Array.prototype.some.call(sel.options, function (o) { return o.value === d.file; })) {
          sel.value = d.file;
          sel.dispatchEvent(new Event('change'));
        }
      }, 400);
    })
    .catch(function (e) { hint.textContent = 'Fehler: ' + e; });
};
document.getElementById('btnUpFile').onclick = function(){
  var f = document.getElementById('fileSel').value;
  var p = document.getElementById('pass').value;
  if (!f) return toast('pick a sealed file first', true);
  if (!p) return toast('passphrase required', true);
  toast('starting…');
  api('up', { path: f, pass: p }).then(function(r){
    if (r.ok) toast('tunnel is up'); else toast(r.error || 'failed', true);
    poll();
  });
};

document.getElementById('btnDown').onclick = function(){
  api('down', {}).then(function(r){ toast('stopped'); poll(); });
};

document.getElementById('btnLoad').onclick = function(){
  var f = document.getElementById('fileSel').value;
  var p = document.getElementById('pass').value;
  if (!f) return toast('pick a sealed file first', true);
  api('unseal', { path: f, pass: p }).then(function(r){
    if (!r.ok) return toast(r.error || 'could not open', true);
    var c = r.config || {};
    document.getElementById('fName').value = c.name || '';
    document.getElementById('fAddr').value = (c.wireguard && c.wireguard.address || []).join(', ');
    document.getElementById('fEndpoint').value = (c.wireguard && c.wireguard.peers && c.wireguard.peers[0] ? c.wireguard.peers[0].endpoint : '') || '';
    document.getElementById('fAllowed').value = (c.wireguard && c.wireguard.peers && c.wireguard.peers[0] ? c.wireguard.peers[0].allowed_ips.join(', ') : '') || '';
    document.getElementById('fPriv').value = (c.wireguard && c.wireguard.private_key) || '';
    document.getElementById('fPeerPub').value = (c.wireguard && c.wireguard.peers && c.wireguard.peers[0] ? c.wireguard.peers[0].public_key : '') || '';
    document.getElementById('fStatus').value = (c.agent && c.agent.status_path) || '';
    document.getElementById('fKeys').value = (c.ssh && c.ssh.authorized_keys || []).join('\n');
    toast('config loaded — edit and seal again');
  });
};

document.getElementById('btnKeys').onclick = function(){
  api('keygen', {}).then(function(r){
    if (!r.ok) return toast(r.error || 'keygen failed', true);
    document.getElementById('fPriv').value = r.private_key;
    document.getElementById('fPeerPub').value = '';
    toast('private key inserted — send ' + r.public_key + ' to the hub');
  });
};

function splitList(v){
  return (v || '').split(',').map(function(s){ return s.trim(); }).filter(Boolean);
}

document.getElementById('btnSeal').onclick = function(){
  var p = document.getElementById('pass').value;
  if (!p || p.length < 8) return toast('passphrase needs at least 8 characters', true);
  var cfg = {
    version: 1,
    name: document.getElementById('fName').value || 'unnamed',
    wireguard: {
      private_key: document.getElementById('fPriv').value.trim(),
      address: splitList(document.getElementById('fAddr').value),
      mtu: 1420,
      peers: [{
        public_key: document.getElementById('fPeerPub').value.trim(),
        endpoint: document.getElementById('fEndpoint').value.trim(),
        allowed_ips: splitList(document.getElementById('fAllowed').value),
        persistent_keepalive: 25
      }]
    },
    ssh: {
      enable: true,
      port: 22,
      authorized_keys: document.getElementById('fKeys').value.split('\n').map(function(s){ return s.trim(); }).filter(Boolean)
    },
    agent: {
      name: document.getElementById('fName').value || 'unnamed',
      status_path: document.getElementById('fStatus').value.trim()
    }
  };
  var fname = (cfg.name.replace(/[^a-z0-9._-]+/gi, '-')) + '.sesame';
  api('seal', { config: cfg, pass: p, filename: fname }).then(function(r){
    if (!r.ok) return toast(r.error || 'seal failed', true);
    toast('sealed → ' + r.path + ' (' + r.bytes + ' bytes)');
    poll();
  });
};

document.getElementById('btnClear').onclick = function(){
  ['fName','fAddr','fEndpoint','fAllowed','fPriv','fPeerPub','fStatus','fKeys'].forEach(function(id){
    document.getElementById(id).value = '';
  });
};

poll();
loadCaps();
setInterval(poll, 2500);
setInterval(loadCaps, 20000);
</script>
<script>
// Werkzeug-Fundorte: eigenstaendige Karte, ohne den Rest der Seite. (In einem
// rohen Go-String leben, also ohne Backticks im Quelltext.)
async function tpLoad() {
  try {
    const r = await fetch("/api/tools");
    const d = await r.json();
    const list = d.tools || [];
    document.getElementById("tpList").innerHTML = list.map(function (t) {
      const right = t.present ? t.path : "-";
      const src = t.source ? " (" + t.source + ")" : "";
      return '<div class="k">' + t.name + '</div><div class="v">' + right + '<span class="muted">' + src + '</span></div>';
    }).join("");
    const sel = document.getElementById("tpName");
    const cur = sel.value;
    sel.innerHTML = list.map(function (t) {
      return '<option value="' + t.name + '">' + (t.label || t.name) + '</option>';
    }).join("");
    if (cur) sel.value = cur;
    document.getElementById("tpMsg").textContent = "";
  } catch (e) {
    document.getElementById("tpMsg").textContent = "Fehler: " + e.message;
  }
}
async function tpPost(body) {
  const r = await fetch("/api/tools", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
  const d = await r.json();
  document.getElementById("tpMsg").textContent = d.ok ? d.message : ("Fehler: " + d.error);
  tpLoad();
}
async function tpSet() {
  await tpPost({ name: document.getElementById("tpName").value, path: document.getElementById("tpPath").value });
}
async function tpClear() {
  await tpPost({ name: document.getElementById("tpName").value, path: "" });
}
tpLoad();
</script>
</body>
</html>
`

type uiState struct {
	Version string   `json:"version"`
	CWD     string   `json:"cwd"`
	Files   []string `json:"files"`
	// Remembered lists the bundles whose passphrase is stored on this machine,
	// so a UI can offer "connect without typing" instead of guessing.
	Remembered []string `json:"remembered,omitempty"`
	// Heartbeat says whether the hub is actually being fed.
	Heartbeat beatStatus `json:"heartbeat"`
	Log       []string   `json:"log"`
	Status    Status     `json:"status"`
}

func cmdGUI(args []string) int {
	fs := flag.NewFlagSet("gui", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:0", "loopback address for the embedded UI")
	_ = fs.Parse(args)

	ready := make(chan string, 1)
	uiAnnounce = ready
	go func() {
		if code := cmdUI([]string{"--listen", *listen, "--open=false", "--quiet"}); code != 0 {
			select {
			case ready <- "":
			default:
			}
		}
	}()
	url := <-ready
	if url == "" {
		fmt.Fprintln(os.Stderr, "error: could not start the local UI")
		return 1
	}
	if err := openWindow(url); err != nil {
		fmt.Fprintln(os.Stderr, "  · kein eigenes Fenster ("+err.Error()+"), Browser wird geoeffnet")
		fmt.Println("  " + url)
		openBrowser(url)
	}
	return 0
}

func cmdUI(args []string) int {
	fs := flag.NewFlagSet("ui", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:7331", "address to serve on (keep it on loopback)")
	open := fs.Bool("open", true, "open the browser")
	app := fs.Bool("app", false, "open in a chromeless app window (Edge/Chrome) instead of a tab")
	quiet := fs.Bool("quiet", false, "no banner (used by sesame gui)")
	deskExe := fs.String("desktop", "", "Ort der Desktop-EXE (meldet der Desktop selbst)")
	deskVer := fs.String("desktop-version", "", "Fassung des Desktops (meldet der Desktop selbst)")
	fixedToken := fs.String("token", "", "use this token instead of a random one (for embedders)")
	pf := fs.String("passphrase-file", "", "default passphrase file (optional)")
	_ = fs.Parse(args)
	desktopPath = strings.TrimSpace(*deskExe)
	desktopVersion = strings.TrimSpace(*deskVer)

	cwd, _ := os.Getwd()
	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	token := hex.EncodeToString(tokenBytes)
	if *fixedToken != "" {
		token = *fixedToken
	}

	mux := http.NewServeMux()
	guard := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Sesame-Token") != token && r.URL.Query().Get("t") != token {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			// Ein Panic in einem Handler hat früher die Verbindung ohne Meldung
			// geschlossen: die Oberfläche sah "keine Antwort", das Protokoll
			// nichts, und der Tunnel stand halb aufgebaut da.
			defer func() {
				if rec := recover(); rec != nil {
					stack := make([]byte, 16<<10)
					n := runtime.Stack(stack, false)
					tm.logf("PANIK in %s: %v", r.URL.Path, rec)
					tm.logf("%s", strings.TrimSpace(string(stack[:n])))
					http.Error(w, "internal error", http.StatusInternalServerError)
				}
			}()
			h(w, r)
		}
	}
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}

	// Heartbeat neben dem Tunnel: das UI startet ihn mit /api/up und beendet
	// ihn mit /api/down, sonst stünde der Rechner im Hub auf "veraltet".
	var beatMu sync.Mutex
	var beatStop func()
	setBeat := func(cfg *Config, hub string) {
		beatMu.Lock()
		defer beatMu.Unlock()
		if beatStop != nil {
			beatStop()
			beatStop = nil
		}
		if hub != "" {
			beatStop = startHeartbeat(cfg, hub, time.Minute)
		}
	}
	stopBeat := func() {
		beatMu.Lock()
		defer beatMu.Unlock()
		if beatStop != nil {
			beatStop()
			beatStop = nil
		}
	}
	defer stopBeat()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, uiHTML)
	})

	// POST /api/bundle — eine .sesame ablegen, damit sie im Auswahlfeld auftaucht.
	// Ohne das muss die Datei von Hand in den Arbeitsordner kopiert werden.
	mux.HandleFunc("/api/bundle", guard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "upload: " + err.Error()})
			return
		}
		f, hdr, err := r.FormFile("file")
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "file: " + err.Error()})
			return
		}
		defer f.Close()
		name := filepath.Base(hdr.Filename)
		name = strings.Map(func(c rune) rune {
			if c == '/' || c == '\\' || c == 0 {
				return -1
			}
			return c
		}, name)
		if !strings.HasSuffix(strings.ToLower(name), ".sesame") {
			writeJSON(w, map[string]any{"ok": false, "error": "only .sesame files"})
			return
		}
		dst := filepath.Join(cwd, name)
		out, err := os.Create(dst)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		n, err := io.Copy(out, f)
		out.Close()
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		_ = os.Chmod(dst, 0o600)
		tm.logf("bundle %s abgelegt (%d bytes)", name, n)
		writeJSON(w, map[string]any{"ok": true, "file": name, "bytes": n})
	}))
	mux.HandleFunc("/api/state", guard(func(w http.ResponseWriter, r *http.Request) {
		files := []string{}
		entries, _ := os.ReadDir(cwd)
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".sesame") {
				files = append(files, e.Name())
			}
		}
		sort.Strings(files)
		remembered := []string{}
		for _, name := range files {
			if _, ok := storedPassphrase(filepath.Join(cwd, name)); ok {
				remembered = append(remembered, name)
			}
		}
		tm.mu.Lock()
		logCopy := append([]string{}, tm.log...)
		tm.mu.Unlock()
		writeJSON(w, uiState{Version: version, CWD: cwd, Files: files, Remembered: remembered,
			Heartbeat: currentBeatStatus(), Log: logCopy, Status: tm.snapshot()})
	}))

	mux.HandleFunc("/api/unseal", guard(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Path, Pass string
			Only       []string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "bad request"})
			return
		}
		if !filepath.IsAbs(req.Path) {
			req.Path = filepath.Join(cwd, req.Path)
		}
		// Wie bei /api/up: leeres Passwort heisst, nimm das gemerkte.
		if req.Pass == "" {
			if p, ok := storedPassphrase(req.Path); ok {
				req.Pass = p
			}
		}
		blob, err := readFile(req.Path)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		plain, err := unseal(blob, req.Pass)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		var cfg any
		if err := json.Unmarshal(plain, &cfg); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "config is not JSON"})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "config": cfg})
	}))

	mux.HandleFunc("/api/seal", guard(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Config   json.RawMessage
			Pass     string
			Filename string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "bad request"})
			return
		}
		if len(req.Pass) < 8 {
			writeJSON(w, map[string]any{"ok": false, "error": "passphrase needs at least 8 characters"})
			return
		}
		var cfg Config
		if err := json.Unmarshal(req.Config, &cfg); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "config is not valid: " + err.Error()})
			return
		}
		if err := cfg.validate(); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		name := req.Filename
		if name == "" {
			name = "config.sesame"
		}
		name = filepath.Base(name)
		if !strings.HasSuffix(name, ".sesame") {
			name += ".sesame"
		}
		blob, err := seal(req.Config, req.Pass)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		out := filepath.Join(cwd, name)
		if err := os.WriteFile(out, blob, 0o600); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		tm.logf("sealed %s (%d bytes)", name, len(blob))
		writeJSON(w, map[string]any{"ok": true, "path": name, "bytes": len(blob)})
	}))

	mux.HandleFunc("/api/keygen", guard(func(w http.ResponseWriter, r *http.Request) {
		curve := ecdh.X25519()
		priv, err := curve.GenerateKey(rand.Reader)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		privB64 := base64.StdEncoding.EncodeToString(priv.Bytes())
		pubB64 := base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes())
		writeJSON(w, map[string]any{"ok": true, "private_key": privB64, "public_key": pubB64})
	}))

	mux.HandleFunc("/api/up", guard(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Path, Pass string
			Only       []string
			Remember   bool
			Hub        string
			SSHOk      bool `json:"sshOk"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "bad request"})
			return
		}
		if !privEscalated() {
			writeJSON(w, map[string]any{"ok": false, "error": "sesame ui must run as administrator/root to start a tunnel"})
			return
		}
		if !filepath.IsAbs(req.Path) {
			req.Path = filepath.Join(cwd, req.Path)
		}
		tm.logf("aufbau für %s (hub=%q, passphrase %d Zeichen, merken=%v)",
			filepath.Base(req.Path), req.Hub, len(req.Pass), req.Remember)
		// An empty field means "use the remembered passphrase" — that is the
		// whole point of storing one.
		if req.Pass == "" {
			if p, ok := storedPassphrase(req.Path); ok {
				req.Pass = p
			}
		}
		if req.Pass == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "passphrase required"})
			return
		}
		blob, err := readFile(req.Path)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		plain, err := unseal(blob, req.Pass)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		var cfg Config
		if err := json.Unmarshal(plain, &cfg); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if len(req.Only) > 0 {
			if err := cfg.applyOnly(req.Only); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
		}
		// Der Hub steht im Bundle (agent.hub) und hat dort Vorrang. Was die
		// Oberfläche mitgibt, ist nur der Rueckfall fuer alte Bundles ohne
		// agent.hub — ohne ihn gaebe es keinen Heartbeat, obwohl der Tunnel
		// laeuft und alles "verbunden" aussieht.
		if cfg.Agent.Hub == "" {
			if h := strings.TrimSpace(req.Hub); h != "" {
				cfg.Agent.Hub = hubURL("", h)
			}
		}
		if err := cfg.validate(); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		// Die Passphrase ist an dieser Stelle bewiesen (entsiegelt und gültig),
		// also darf sie gespeichert werden, auch wenn der Tunnel danach scheitert.
		if req.Remember && req.Pass != "" {
			if _, err := savePassphrase(req.Path, req.Pass); err != nil {
				tm.logf("passphrase nicht gemerkt: %v", err)
			}
		}
		if err := tm.start(&cfg, req.SSHOk); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "status": tm.snapshot()})
			return
		}
		beatURL := hubURL(cfg.Agent.Hub, "")
		setBeat(&cfg, beatURL)
		if beatURL == "" {
			tm.logf("kein Hub gesetzt — es wird kein Heartbeat gesendet")
		} else {
			tm.logf("heartbeat → %s (jede Minute)", beatURL)
		}
		writeJSON(w, map[string]any{"ok": true, "status": tm.snapshot(), "hub": beatURL})
	}))

	mux.HandleFunc("/api/capabilities", guard(func(w http.ResponseWriter, r *http.Request) {
		c := gatherCapabilities()
		writeJSON(w, map[string]any{"version": version, "host": c.Host,
			"steps": setupSteps(c), "capabilities": c})
	}))

	// GET /api/tools zeigt die Erkennung mit Fundort und Quelle; POST legt
	// einen Fundort fest (path leer = Festlegung aufheben) und stoesst eine
	// sofortige Meldung an den Hub an - "Pfad festlegen" aus der Oberflaeche.
	mux.HandleFunc("/api/tools", guard(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			src, list := toolsReport(activeHubURL())
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "source": src,
				"tools": list, "overrides": loadOverrides()})
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct{ Name, Path string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "name fehlt"})
			return
		}
		m := loadOverrides()
		msg := ""
		if strings.TrimSpace(req.Path) == "" {
			delete(m, req.Name)
			msg = "Festlegung aufgehoben"
		} else {
			p := filepath.Clean(os.ExpandEnv(strings.TrimSpace(req.Path)))
			fi, err := os.Stat(p)
			if err != nil || !fi.IsDir() {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "Ordner nicht vorhanden: " + p})
				return
			}
			m[req.Name] = p
			msg = "Fundort gespeichert: " + p
		}
		if err := saveOverrides(m); err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		toolsDirty.Store(true)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true,
			"message": msg + " - wird dem Hub im naechsten Herzschlag gemeldet"})
	}))

	mux.HandleFunc("/api/install", guard(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Step, Config string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "bad request"})
			return
		}
		if req.Step == "autostart" {
			if req.Config == "" {
				writeJSON(w, map[string]any{"ok": false, "error": "pick a sealed config first — autostart needs its path"})
				return
			}
			msg, err := installAutostart(filepath.Join(cwd, req.Config))
			if err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			tm.logf("install autostart: %s", msg)
			writeJSON(w, map[string]any{"ok": true, "message": msg})
			return
		}
		msg, err := applyStep(req.Step)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		tm.logf("install %s: %s", req.Step, msg)
		writeJSON(w, map[string]any{"ok": true, "message": msg})
	}))

	mux.HandleFunc("/api/down", guard(func(w http.ResponseWriter, r *http.Request) {
		stopBeat()
		tm.stop()
		writeJSON(w, map[string]any{"ok": true, "status": tm.snapshot()})
	}))

	ln, lnErr := net.Listen("tcp", *listen)
	if lnErr != nil {
		fmt.Fprintln(os.Stderr, "\nerror: cannot serve on "+*listen+": "+lnErr.Error())
		fmt.Fprintln(os.Stderr, "try another port:  sesame ui --listen 127.0.0.1:7440")
		return 1
	}
	// Bei --listen 127.0.0.1:0 vergibt das System den Port. Die URL muss den
	// echten Port tragen, sonst landet der Browser auf :0 (ERR_UNSAFE_PORT).
	bound := ln.Addr().String()
	url := "http://" + bound + "/?t=" + token
	if uiAnnounce != nil {
		select {
		case uiAnnounce <- url:
		default:
		}
	}
	if *quiet {
		// Für einbettende Programme: genau eine Zeile, die URL.
		fmt.Println(url)
	} else {
		fmt.Println()
		fmt.Println("  sesame ui is running — leave this window open, Ctrl+C stops it.")
		fmt.Println()
		fmt.Println("  " + url)
		fmt.Println()
		fmt.Fprintln(os.Stderr, "  · the token in the URL is the only credential; keep the window private")
	}
	if *pf != "" {
		fmt.Fprintln(os.Stderr, "  · passphrase file:", *pf)
	}

	if *open {
		go func() {
			time.Sleep(400 * time.Millisecond)
			if *app {
				if err := openAppWindow(url); err == nil {
					return
				} else {
					fmt.Fprintln(os.Stderr, "  · app window not available ("+err.Error()+"), opening a tab instead")
				}
			}
			openBrowser(url)
		}()
	}
	srv := &http.Server{Handler: mux}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "\nerror: cannot serve on "+*listen+": "+err.Error())
		fmt.Fprintln(os.Stderr, "try another port:  sesame ui --listen 127.0.0.1:7440")
		if fi, e := os.Stdin.Stat(); e == nil && fi.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprint(os.Stderr, "\nPress Enter to close this window … ")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		}
		return 1
	}
	return 0
}

// openAppWindow starts Edge or Chrome in app mode: a normal window with its own
// taskbar entry, no address bar and no tabs — closest thing to a native GUI
// without shipping a second runtime.
func openAppWindow(url string) error {
	var candidates []string
	switch runtime.GOOS {
	case "windows":
		for _, base := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), os.Getenv("LOCALAPPDATA")} {
			if base == "" {
				continue
			}
			candidates = append(candidates,
				filepath.Join(base, `Microsoft\Edge\Application\msedge.exe`),
				filepath.Join(base, `Google\Chrome\Application\chrome.exe`))
		}
	case "darwin":
		candidates = []string{
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		}
	default:
		for _, n := range []string{"microsoft-edge", "google-chrome", "chromium", "chromium-browser"} {
			if p, err := exec.LookPath(n); err == nil {
				candidates = append(candidates, p)
			}
		}
	}
	for _, exe := range candidates {
		if _, err := os.Stat(exe); err != nil {
			continue
		}
		cmd := exec.Command(exe,
			"--app="+url,
			"--window-size=1180,820",
			"--user-data-dir="+filepath.Join(os.TempDir(), "sesame-ui-profile"),
			"--no-first-run", "--no-default-browser-check")
		if err := cmd.Start(); err != nil {
			continue
		}
		return nil
	}
	return errors.New("no Edge or Chrome found")
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "  · no browser could be started — open this URL manually:")
		fmt.Fprintln(os.Stderr, "    "+url)
	}
}

// ---------------------------------------------------------------- main

func usage() {
	fmt.Fprintf(os.Stderr, `sesame %s — encrypted bootstrap tunnel for remote agents

usage:
  sesame keygen   [--out DIR] [--json]        create a WireGuard keypair + SSH identity
  sesame template                              print an example configuration
  sesame seal     --in cfg.json --out cfg.sesame [--passphrase-file F]
  sesame open     --in cfg.sesame [--passphrase-file F]
  sesame up       --config cfg.sesame          sealed bundle, one file
  sesame up       --wg fritz.conf [--ssh-key KEY]   two files: WireGuard + key
  sesame status   [--config cfg.sesame] [--json]
  sesame beat     --config cfg.sesame [--hub http://host:8080]   one heartbeat, now
  sesame passphrase --config cfg.sesame [--forget|--where]   remember the bundle passphrase
  sesame work     --config cfg.sesame [--once] [--idle 15s]    claim and run queued jobs
  sesame job      submit|list|cancel --hub http://host:8080 …  operator side of the queue
  sesame files    [--hub URL | --config bundle]               Dateien im Tauschordner
  sesame pull     <name> [--dir ORDNER]                        Datei holen (mit Fortsetzen)
  sesame push     <datei> [--name NAME]                        Datei ablegen (mit Prüfsumme)
  sesame capabilities [--json]                 what this machine can do
  sesame install  [--apply STEP] [--json]      setup checklist, install what is safe
  sesame doctor   [--json]
  sesame tags     set --tags a,b | list | clear   Rechner-Merkmale fuer gezielte Auftraege
  sesame update   [--yes] [--from URL]            Client selbst aktualisieren (alt -> neu)
  sesame ui       [--app] [--listen 127.0.0.1:7331]          local UI, --app = own window

passphrase: --passphrase-file, $SESAME_PASSPHRASE (or $SESAME_SEAL_PASSPHRASE for seal)
exit codes:  0 ok · 2 usage/config · 3 privileges · 4 wireguard · 5 ssh · 6 hub unreachable · 7 job failed
`, version)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		fmt.Fprintln(os.Stderr, "\nTo open the web interface:  "+filepath.Base(os.Args[0])+" ui")
		// A double-clicked console closes the moment the process ends, which
		// looks like a crash. Wait for Enter when we have a real terminal.
		if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprint(os.Stderr, "\nPress Enter to close this window … ")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		}
		os.Exit(2)
	}
	var code int
	switch os.Args[1] {
	case "keygen":
		code = cmdKeygen(os.Args[2:])
	case "template":
		code = cmdTemplate(os.Args[2:])
	case "seal":
		code = cmdSeal(os.Args[2:])
	case "open":
		code = cmdOpen(os.Args[2:])
	case "up":
		code = cmdUp(os.Args[2:])
	case "status":
		code = cmdStatus(os.Args[2:])
	case "beat":
		code = cmdBeat(os.Args[2:])
	case "passphrase":
		code = cmdPassphrase(os.Args[2:])
	case "work":
		code = cmdWork(os.Args[2:])
	case "job":
		code = cmdJob(os.Args[2:])
	case "files":
		code = cmdFiles(os.Args[2:])
	case "pull":
		code = cmdPull(os.Args[2:])
	case "push":
		code = cmdPush(os.Args[2:])
	case "doctor":
		code = cmdDoctor(os.Args[2:])
	case "idle-watch":
		code = cmdIdleWatch(os.Args[2:])
	case "paths":
		code = cmdPaths(os.Args[2:])
	case "ui":
		code = cmdUI(os.Args[2:])
	case "gui":
		code = cmdGUI(os.Args[2:])
	case "capabilities":
		code = cmdCapabilities(os.Args[2:])
	case "tools":
		code = cmdTools(os.Args[2:])
	case "tags":
		code = cmdTags(os.Args[2:])
	case "update":
		code = cmdUpdate(os.Args[2:])
	case "workflows":
		code = cmdWorkflows(os.Args[2:])
	case "workflow":
		if len(os.Args) > 2 && os.Args[2] == "run" {
			code = cmdWorkflowRun(os.Args[3:])
		} else {
			code = cmdWorkflows(append([]string{"list"}, os.Args[2:]...))
		}
	case "install":
		code = cmdInstall(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Printf("sesame %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
	default:
		usage()
		code = 2
	}
	os.Exit(code)
}
