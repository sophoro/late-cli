package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appconfig "late/internal/config"
)

// captureStdout runs fn with os.Stdout redirected to a pipe and returns
// everything it printed.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stdout
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				break
			}
		}
		done <- b.String()
	}()
	fn()
	os.Stdout = saved
	w.Close()
	out := <-done
	r.Close()
	return out
}

// TestRunCalibrateFromSamplesFile pins the -calibrate-compaction output
// shape: header, a JSON object whose keep_threshold/thresholds pair reloads
// as config (ResolveCompactionThresholds accepts the overrides), and the
// paste hint.
func TestRunCalibrateFromSamplesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "samples.jsonl")
	var body strings.Builder
	for i := 0; i < 20; i++ {
		body.WriteString(`{"source":"tool:read","kind":"code","score":0.6,"tokens":100,"used":true}` + "\n")
	}
	for i := 0; i < 40; i++ {
		body.WriteString(`{"source":"tool:read","kind":"code","score":0.1,"tokens":100,"used":false}` + "\n")
	}
	if err := os.WriteFile(path, []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	var runErr error
	out := captureStdout(t, func() {
		runErr = runCalibrate(path, 0.1, 10, false)
	})
	if runErr != nil {
		t.Fatalf("runCalibrate: %v", runErr)
	}
	if !strings.Contains(out, "Usage samples: 60 segments, 20 used") {
		t.Errorf("header missing from output:\n%s", out)
	}
	start := strings.Index(out, "{")
	end := strings.LastIndex(out, "}")
	if start < 0 || end < start {
		t.Fatalf("no JSON object in output:\n%s", out)
	}
	var fitted struct {
		KeepThreshold float64            `json:"keep_threshold"`
		Thresholds    map[string]float64 `json:"thresholds"`
	}
	if err := json.Unmarshal([]byte(out[start:end+1]), &fitted); err != nil {
		t.Fatalf("parse fitted JSON: %v\n%s", err, out)
	}
	if fitted.KeepThreshold <= 0 || fitted.KeepThreshold > 0.6 {
		t.Errorf("keep_threshold = %v, want (0, 0.6]", fitted.KeepThreshold)
	}
	thresholds, warning := appconfig.ResolveCompactionThresholds(&appconfig.Config{CompactionThresholds: fitted.Thresholds})
	if warning != "" {
		t.Errorf("fitted thresholds must reload as config without warnings: %q", warning)
	}
	if len(thresholds) != len(fitted.Thresholds) {
		t.Errorf("resolver dropped entries: %v vs %v", thresholds, fitted.Thresholds)
	}
	if !strings.Contains(out, "compaction-thresholds") {
		t.Error("paste hint missing")
	}
	// Curve mode adds per-group rows.
	out = captureStdout(t, func() {
		runErr = runCalibrate(path, 0.1, 10, true)
	})
	if runErr != nil || !strings.Contains(out, "used segments lost") {
		t.Errorf("curve output missing (err %v):\n%s", runErr, out)
	}
	// A missing samples file is an error, not a silent zero.
	if err := runCalibrate(filepath.Join(t.TempDir(), "absent.jsonl"), 0.1, 10, false); err == nil {
		t.Error("want an error for a missing samples file")
	}
}
