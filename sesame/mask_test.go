package main

import "testing"

// Ein IPv6-Präfix darf keinen Panic auslösen: /128 hat hier schon einmal den
// Tunnelstart abgebrochen, weil die Verschiebung negativ wurde.
func TestPrefixToMaskNeverPanics(t *testing.T) {
	cases := map[int]string{
		0:   "0.0.0.0",
		24:  "255.255.255.0",
		32:  "255.255.255.255",
		64:  "255.255.255.255",
		128: "255.255.255.255",
		-1:  "0.0.0.0",
	}
	for prefix, want := range cases {
		if got := prefixToMask(prefix); got != want {
			t.Errorf("prefixToMask(%d) = %s, want %s", prefix, got, want)
		}
	}
}
