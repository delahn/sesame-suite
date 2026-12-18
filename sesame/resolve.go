package main

// Versions-Aufloesung zur Laufzeit: ein Rezept kann "resolve" tragen und beim
// Installieren den gerade neuesten Stand ermitteln, statt feste Dateinamen
// zu benutzen. Zwei allgemeine Arten, damit auch kuenftige Programme ohne
// Client-Neubau aktuell installiert werden:
//
//	{ "kind": "github-release", "repo": "owner/name", "asset": "namens-teil" }
//	{ "kind": "index-newest",   "url": "<verzeichnis>", "pattern": "<regex>" }
//
// Die feste Adresse im Rezept bleibt Notnagel: schlaegt die Aufloesung fehl
// (kein Netz, Seite geaendert), wird trotzdem installiert - dann halt der
// bekannte Stand, mit einem Hinweis in der Titelzeile.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// catalogResolve beschreibt, wie der aktuelle Stand ermittelt wird.
type catalogResolve struct {
	Kind    string `json:"kind"` // github-release | index-newest
	Repo    string `json:"repo,omitempty"`
	Asset   string `json:"asset,omitempty"`
	URL     string `json:"url,omitempty"`
	Pattern string `json:"pattern,omitempty"`
}

// catalogMethod ist ein Installationsweg aus dem Rezept (z. B. winget ueber
// PowerShell wie auf git-scm.com/install/windows). Ein Rezept kann mehrere
// listen; der Client nimmt den ersten Weg, dessen Werkzeug (Binary) auf der
// Maschine sichtbar ist, und sagt Klartext, wenn keiner passt.
type catalogMethod struct {
	Name    string `json:"name"`             // Anzeigename, z. B. "winget (PowerShell)"
	Binary  string `json:"binary,omitempty"` // das Programm, das vorhanden sein muss (winget, choco)
	Shell   string `json:"shell,omitempty"`  // powershell | cmd | sh (leer = Plattform-Standard)
	Command string `json:"command"`          // der Befehl selbst
}

// resolveInstallURL ermittelt die aktuelle Paketadresse. Rueckfall ist immer
// das Rezept selbst; note erklaert, was passiert ist.
func resolveInstallURL(in catalogInstall) (url, file, note string) {
	url, file = in.URL, in.File
	if file == "" && url != "" {
		file = filepath.Base(url)
	}
	if in.Resolve == nil {
		return url, file, ""
	}
	client := &http.Client{Timeout: 10 * time.Second}
	var err error
	switch in.Resolve.Kind {
	case "github-release":
		url, file, err = resolveGitHubRelease(client, in.Resolve)
		if err == nil {
			return url, file, "neuestes Release: " + file
		}
	case "index-newest":
		url, file, err = resolveIndexNewest(client, in.Resolve)
		if err == nil {
			return url, file, "neuester Stand: " + file
		}
	default:
		return url, file, ""
	}
	// Notnagel: die feste Adresse bleibt genutzt.
	note = "Versions-Aufloesung fehlgeschlagen (" + err.Error() + "), feste Adresse genutzt"
	return in.URL, firstNonEmpty(in.File, filepath.Base(in.URL)), note
}

// resolveGitHubRelease holt das neueste stabile Release eines GitHub-Projekts
// und das Paket, dessen Name den gesuchten Teilstrecke traegt.
func resolveGitHubRelease(client *http.Client, r *catalogResolve) (string, string, error) {
	if r.Repo == "" || r.Asset == "" {
		return "", "", fmt.Errorf("resolve github-release braucht repo und asset")
	}
	resp, err := client.Get("https://api.github.com/repos/" + r.Repo + "/releases/latest")
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", "", fmt.Errorf("GitHub antwortete %d", resp.StatusCode)
	}
	var rel struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return "", "", err
	}
	for _, a := range rel.Assets {
		if strings.Contains(a.Name, r.Asset) {
			return a.URL, a.Name, nil
		}
	}
	return "", "", fmt.Errorf("kein Paket wie %q in %s", r.Asset, rel.TagName)
}

// resolveIndexNewest liest ein Dateiverzeichnis (HTML-Liste) und waehlt den
// neuesten Treffer des Musters - Zahlen als Zahlen sortiert.
func resolveIndexNewest(client *http.Client, r *catalogResolve) (string, string, error) {
	if r.URL == "" || r.Pattern == "" {
		return "", "", fmt.Errorf("resolve index-newest braucht url und pattern")
	}
	re, err := regexp.Compile(r.Pattern)
	if err != nil {
		return "", "", err
	}
	resp, err := client.Get(r.URL)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", "", fmt.Errorf("Index antwortete %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", "", err
	}
	matches := re.FindAllString(string(body), -1)
	if len(matches) == 0 {
		return "", "", fmt.Errorf("nichts passendes zu %q im Index", r.Pattern)
	}
	sort.Slice(matches, func(i, j int) bool { return naturalLess(matches[i], matches[j]) })
	best := matches[len(matches)-1]
	return strings.TrimRight(r.URL, "/") + "/" + best, best, nil
}

var tokenRe = regexp.MustCompile(`\d+|\D+`)

// naturalLess sortiert Versionsnummern als Zahlen: 4.5.9 < 4.5.18.
func naturalLess(a, b string) bool {
	as, bs := tokenRe.FindAllString(a, -1), tokenRe.FindAllString(b, -1)
	for i := 0; i < len(as) && i < len(bs); i++ {
		if as[i] == bs[i] {
			continue
		}
		ai, aErr := strconv.Atoi(as[i])
		bi, bErr := strconv.Atoi(bs[i])
		if aErr == nil && bErr == nil {
			return ai < bi
		}
		return as[i] < bs[i]
	}
	return len(as) < len(bs)
}
