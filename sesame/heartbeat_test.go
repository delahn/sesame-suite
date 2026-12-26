package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// Der erste Beat muss rausgehen, bevor die Rollen ermittelt werden. Die
// Ermittlung startet fremde Programme (powershell, nvidia-smi) und kann auf
// Windows lange hängen — genau daran ist der Heartbeat schon einmal
// stillschweigend gestorben. Sie liest seit 0.15.0 auch die Software-Liste
// (/tools) — das ist Erkennungsverkehr und zaehlt nicht als Beat.
func TestHeartbeatSendsBeforeCapabilities(t *testing.T) {
	var beats atomic.Int32
	var lastBody atomic.Value
	var sawDetect atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tools" {
			sawDetect.Store(true)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"tools":[]}`))
			return
		}
		if r.URL.Path != "/beat" {
			t.Errorf("unerwarteter Pfad %s", r.URL.Path)
			return
		}
		if sawDetect.Load() {
			t.Errorf("Erkennung lief vor dem ersten Beat")
		}
		beats.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	cfg := testConfig(t)
	stop := startHeartbeat(cfg, srv.URL, time.Hour)
	defer stop()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if beats.Load() > 0 {
			if st := currentBeatStatus(); !st.OK || st.URL != srv.URL {
				t.Fatalf("Status nach erstem Beat: %+v", st)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = lastBody
	t.Fatal("kein Beat innerhalb von 2 s")
}

// Ohne Hub darf startHeartbeat nichts senden und nichts behaupten.
func TestHeartbeatWithoutHub(t *testing.T) {
	cfg := testConfig(t)
	stop := startHeartbeat(cfg, "", time.Minute)
	defer stop()
	time.Sleep(100 * time.Millisecond)
	if st := currentBeatStatus(); st.URL != "" || st.OK {
		t.Fatalf("Status ohne Hub: %+v", st)
	}
}
