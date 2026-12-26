package main

import (
	"path/filepath"
	"testing"
	"time"
)

// Der Hub muss Auskunft geben können, ohne die ganze Liste zu verlangen:
// letzter Abschluss, was gerade wartet, und wie lange es her ist.
func TestIdleSummary(t *testing.T) {
	store := openJobs(filepath.Join(t.TempDir(), "jobs.json"))

	// Noch nie etwas gelaufen.
	got := idleSummary(store, "worker")
	if got["since_seconds"].(int) != -1 {
		t.Fatalf("ohne Aufträge muss since_seconds -1 sein: %v", got)
	}

	// Ein erledigter Auftrag vor zwei Stunden.
	j, err := store.submit(job{Title: "alt", Command: "echo alt", Tags: []string{"worker"}})
	if err != nil {
		t.Fatal(err)
	}
	_, _, _ = store.claim("worker", nil, []string{"worker"})
	if _, err := store.finish(j.ID, "worker", 0, "ok", ""); err != nil {
		t.Fatal(err)
	}
	store.jobs[len(store.jobs)-1].Finished = time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)

	got = idleSummary(store, "worker")
	if got["last_finished"].(string) == "" {
		t.Fatal("letzter Abschluss fehlt")
	}
	if s := got["since_seconds"].(int); s < 7100 || s > 7300 {
		t.Fatalf("since_seconds = %d, erwartet ~7200", s)
	}

	// Ein wartender Auftrag zählt als Arbeit.
	if _, err := store.submit(job{Title: "neu", Command: "echo neu", Tags: []string{"worker"}}); err != nil {
		t.Fatal(err)
	}
	got = idleSummary(store, "worker")
	if got["queued"].(int) != 1 {
		t.Fatalf("queued = %v, erwartet 1", got["queued"])
	}

	// Ein anderer Rechner darf nicht mitzählen.
	other := idleSummary(store, "pc3")
	if other["queued"].(int) != 0 || other["since_seconds"].(int) != -1 {
		t.Fatalf("fremder Rechner beeinflusst die Auskunft: %v", other)
	}
}
