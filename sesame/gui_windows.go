//go:build windows

package main

// Fenster über WebView2: dieselbe Oberfläche wie `sesame ui`, aber als
// eigenes Programmfenster statt als Browser-Tab. Braucht kein CGO — die
// Bindung spricht COM direkt an. Fehlt die WebView2-Runtime, meldet es das
// und `sesame gui` fällt auf den Browser zurück.

import (
	"errors"
	"strings"

	webview2 "github.com/jchv/go-webview2"
)

func openWindow(url string) error {
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		Debug:     false,
		AutoFocus: true,
		WindowOptions: webview2.WindowOptions{
			Title:  "sesame",
			Width:  1080,
			Height: 820,
			Center: true,
		},
	})
	if w == nil {
		return errors.New("WebView2-Runtime nicht gefunden")
	}
	defer w.Destroy()
	w.Navigate(url)
	w.Run()

	// Der Nutzer hat das Fenster geschlossen: der Prozess soll enden, statt
	// still weiterzulaufen und Port und Tunnel zu halten.
	_ = strings.TrimSpace("")
	return nil
}
