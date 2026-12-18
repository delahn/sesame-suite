package main

// Die Auflsung muss den neuesten Stand finden und im Zweifel sauber
// auf die feste Adresse zurueckfallen - beides mit Test-Servern belegt.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResolveGitHubRelease(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/storytold/photocraft/releases/latest" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{
		  "tag_name": "v0.24.6",
		  "assets": [
		    {"name": "photocraft-0.24.6-windows-x64.msi", "browser_download_url": "https://x/msi"},
		    {"name": "photocraft-0.24.6-windows-x64-portable.zip", "browser_download_url": "https://x/portable"}
		  ]
		}`))
	}))
	defer srv.Close()

	// Der Client spricht api.github.com fest an - fuer den Test ersetzen wir
	// den Aufruf ueber einen eigenen Client mit Test-Server-Basis.
	c := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		req.URL.Scheme = "http"
		req.URL.Host = strings.TrimPrefix(srv.URL, "http://")
		return http.DefaultTransport.RoundTrip(req)
	})}
	u, f, err := resolveGitHubRelease(c, &catalogResolve{
		Kind: "github-release", Repo: "storytold/photocraft", Asset: "windows-x64-portable.zip"})
	if err != nil {
		t.Fatal(err)
	}
	if u != "https://x/portable" || f != "photocraft-0.24.6-windows-x64-portable.zip" {
		t.Fatalf("falsches Paket: %s %s", u, f)
	}
	if _, _, err := resolveGitHubRelease(c, &catalogResolve{
		Kind: "github-release", Repo: "storytold/photocraft", Asset: "gibtsnicht"}); err == nil {
		t.Fatal("fehlendes Paket muss ein Fehler sein")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestResolveIndexNewest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html><body>
		  <a href="blender-4.5.9-windows-x64.zip">x</a>
		  <a href="blender-4.5.18-windows-x64.zip">x</a>
		  <a href="blender-4.5.16-windows-x64.zip">x</a>
		  <a href="blender-4.5.18-linux-x64.tar.xz">x</a>
		</body></html>`))
	}))
	defer srv.Close()

	u, f, err := resolveIndexNewest(http.DefaultClient, &catalogResolve{
		Kind: "index-newest", URL: srv.URL, Pattern: `blender-4\.5\.[0-9]+-windows-x64\.zip`})
	if err != nil {
		t.Fatal(err)
	}
	// 4.5.18 ist neuer als 4.5.9 - Zahlenvergleich, keine Textsortierung.
	if f != "blender-4.5.18-windows-x64.zip" || !strings.HasSuffix(u, f) {
		t.Fatalf("falscher neuester Stand: %s %s", u, f)
	}
}

// Schlaegt die Aufloesung fehl, bleibt die feste Adresse der Notnagel.
func TestResolveFallsBackToPinned(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()

	in := catalogInstall{
		Kind: "zip", URL: "https://fest/blender-4.5.18.zip", File: "blender.zip",
		Resolve: &catalogResolve{Kind: "index-newest", URL: srv.URL, Pattern: `\.zip`},
	}
	u, f, note := resolveInstallURL(in)
	if u != in.URL || f != in.File {
		t.Fatalf("Notnagel greift nicht: %s %s", u, f)
	}
	if !strings.Contains(note, "feste Adresse") {
		t.Fatalf("Hinweis fehlt: %q", note)
	}
}
