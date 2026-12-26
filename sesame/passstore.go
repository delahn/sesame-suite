package main

// Die Passphrase eines Bundles auf Wunsch merken.
//
// Auf Windows verschlüsselt DPAPI sie mit dem Benutzerprofil: eine andere
// Anmeldung oder ein anderer Rechner kann die Datei nicht lesen. Auf Linux und
// macOS bleibt nur eine Datei mit Modus 0600 — ehrlich gesagt: dort schützen die
// Dateirechte, sonst nichts.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// secretPath leitet den Speicherort aus dem Bundle-Pfad ab, damit zwei Bundles
// auf derselben Maschine nicht dieselbe Passphrase teilen.
func secretPath(bundlePath string) (string, error) {
	abs, err := filepath.Abs(bundlePath)
	if err != nil {
		return "", err
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	// Windows-Pfade sind case-insensitiv; sonst gäbe es zwei Einträge für
	// dieselbe Datei, je nachdem wie sie getippt wurde.
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.ToSlash(abs))))
	return filepath.Join(dir, "sesame", hex.EncodeToString(sum[:8])+".secret"), nil
}

// storedPassphrase liest eine gemerkte Passphrase. Fehlt sie, ist das kein
// Fehler — dann wird eben gefragt.
func storedPassphrase(bundlePath string) (string, bool) {
	path, err := secretPath(bundlePath)
	if err != nil {
		return "", false
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return "", false
	}
	plain, err := secretUnprotect(raw)
	if err != nil {
		return "", false
	}
	p := strings.TrimRight(string(plain), "\r\n")
	return p, p != ""
}

// savePassphrase prüft die Passphrase gegen das Bundle, bevor sie gespeichert
// wird. Eine falsche Passphrase zu merken wäre schlimmer als keine.
func savePassphrase(bundlePath, pass string) (string, error) {
	blob, err := readFile(bundlePath)
	if err != nil {
		return "", err
	}
	if _, err := unseal(blob, pass); err != nil {
		return "", errors.New("Passphrase passt nicht zu diesem Bundle")
	}
	protected, err := secretProtect([]byte(pass))
	if err != nil {
		return "", err
	}
	path, err := secretPath(bundlePath)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, protected, 0o600); err != nil {
		return "", err
	}
	_ = os.Chmod(path, 0o600)
	return path, nil
}

func forgetPassphrase(bundlePath string) (string, error) {
	path, err := secretPath(bundlePath)
	if err != nil {
		return "", err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return path, err
	}
	return path, nil
}

func secretStorageNote() string {
	if runtime.GOOS == "windows" {
		return "mit DPAPI gespeichert — lesbar nur für dieses Windows-Benutzerkonto auf dieser Maschine"
	}
	return "als Datei mit Modus 0600 gespeichert — geschützt durch die Dateirechte, nicht verschlüsselt"
}

// cmdPassphrase merkt, zeigt den Ablageort oder vergisst die Passphrase.
func cmdPassphrase(args []string) int {
	fs := flag.NewFlagSet("passphrase", flag.ExitOnError)
	cfgPath := fs.String("config", "", "sealed bundle")
	passFile := fs.String("passphrase-file", "", "read the passphrase from this file instead of asking")
	forget := fs.Bool("forget", false, "delete the stored passphrase")
	show := fs.Bool("where", false, "print the storage path and whether one is stored")
	asJSON := fs.Bool("json", false, "machine readable output")
	_ = fs.Parse(args)

	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "usage: sesame passphrase --config bundle.sesame [--forget|--where]")
		return 2
	}
	if *forget {
		path, err := forgetPassphrase(*cfgPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
		if *asJSON {
			fmt.Printf("{\"ok\":true,\"stored\":false,\"path\":%q}\n", path)
			return 0
		}
		fmt.Printf("Passphrase vergessen (%s)\n", path)
		return 0
	}
	if *show {
		path, err := secretPath(*cfgPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
		_, ok := storedPassphrase(*cfgPath)
		if *asJSON {
			fmt.Printf("{\"ok\":true,\"stored\":%t,\"path\":%q}\n", ok, path)
			return 0
		}
		if ok {
			fmt.Printf("gemerkt: %s (%s)\n", path, secretStorageNote())
		} else {
			fmt.Printf("nichts gemerkt für %s\n", *cfgPath)
		}
		return 0
	}

	if *passFile != "" {
		b, err := os.ReadFile(*passFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 1
		}
		pass := strings.TrimRight(string(b), "\r\n")
		path, err := savePassphrase(*cfgPath, pass)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 3
		}
		fmt.Printf("gemerkt (%s)\n", path)
		_ = secretStorageNote()
		return 0
	}

	pass, err := passphrase("", "SESAME_PASSPHRASE")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 2
	}
	path, err := savePassphrase(*cfgPath, pass)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 3
	}
	if *asJSON {
		fmt.Printf("{\"ok\":true,\"stored\":true,\"path\":%q}\n", path)
		return 0
	}
	fmt.Printf("gemerkt (%s)\n  %s\n", path, secretStorageNote())
	return 0
}
