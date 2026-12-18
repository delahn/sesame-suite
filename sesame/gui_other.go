//go:build !windows

package main

// Auf Linux und macOS gibt es kein eingebettetes Fenster: sesame öffnet die
// Oberfläche im Standardbrowser. Der Rückgabewert sagt dem Aufrufer, dass er
// selbst öffnen muss.

import "errors"

func openWindow(string) error {
	return errors.New("kein eingebettetes Fenster auf dieser Plattform")
}
