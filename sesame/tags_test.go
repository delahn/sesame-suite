package main

// Tags sind kleine Dateisache - sie muss trotzdem sitzen: leere Eingaben,
// Doppelte und die Speicher-Runde.

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestNormTags(t *testing.T) {
	got := normTags(" GPU , gpu,Buero ", "worker")
	want := []string{"gpu", "buero", "worker"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normTags = %v, will %v", got, want)
	}
	if len(normTags(" , , ")) != 0 {
		t.Fatal("nur Trennzeichen muss leer ergeben")
	}
}

func TestTagFileRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "tags.json")
	if err := writeTags(p, []string{"gpu", "buero"}); err != nil {
		t.Fatal(err)
	}
	got := readTags(p)
	if !reflect.DeepEqual(got, []string{"gpu", "buero"}) {
		t.Fatalf("Runde ergab %v", got)
	}
	if err := writeTags(p, nil); err != nil {
		t.Fatal(err)
	}
	if len(readTags(p)) != 0 {
		t.Fatal("clear muss leer speichern")
	}
}
