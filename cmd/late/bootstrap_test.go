package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"late/internal/configenv"
	"late/internal/tui"
)

// TestInitialBootstrapStatus guards the pre-program status-bar decision:
// a failed app-config load surfaces as a "config error: ..." warning (Step 1
// wraps the error with the exact config path, so the path must survive
// verbatim), while a clean load of a healthy setup returns "" so main() falls
// back to the plain "Starting..." text — and so the same value handed to
// finalBootstrapStatus raises no warning toast (see
// TestHealthyConfigProducesNoWarningToast). The environments come from the
// DetectAt fixtures in bootstrap_provenance_test.go: the wrapped-error case
// deliberately runs against a throwaway container copy to pin the precedence —
// a doomed config file outranks any provenance note.
func TestInitialBootstrapStatus(t *testing.T) {
	tests := []struct {
		name    string
		loadErr error
		env     configenv.Environment
		want    string
	}{
		{
			name:    "clean load of a healthy config returns no warning text",
			loadErr: nil,
			env:     durableBootstrapEnv(t),
			want:    "",
		},
		{
			name:    "load error becomes a config error warning",
			loadErr: errors.New("/Users/u/Library/Application Support/late/config.json: trailing comma at line 3"),
			env:     durableBootstrapEnv(t),
			want:    "config error: /Users/u/Library/Application Support/late/config.json: trailing comma at line 3",
		},
		{
			name:    "wrapped error keeps its full cause text",
			loadErr: fmt.Errorf("reading config %s: %w", "/Users/u/Library/Application Support/late/config.json", errors.New("invalid character '}' looking for beginning of value")),
			env:     ephemeralCopyBootstrapEnv(t),
			want:    "config error: reading config /Users/u/Library/Application Support/late/config.json: invalid character '}' looking for beginning of value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := initialBootstrapStatus(tt.loadErr, tt.env)
			if got != tt.want {
				t.Fatalf("initialBootstrapStatus(%v) = %q, want %q", tt.loadErr, got, tt.want)
			}
			// The status bar paints one line, so no branch may emit a newline.
			assertBootstrapLine(t, got)
			if tt.loadErr != nil {
				if !strings.HasPrefix(got, "config error: ") {
					t.Fatalf("warning must be prefixed with %q, got %q", "config error: ", got)
				}
				if !strings.Contains(got, "config.json") {
					t.Fatalf("warning must retain the config path, got %q", got)
				}
			}
		})
	}

	// A healthy environment must produce the EMPTY string, not merely "not a
	// config error": "" is the only value that keeps finalBootstrapStatus from
	// raising a warning toast at the end of discovery.
	if got := initialBootstrapStatus(nil, durableBootstrapEnv(t)); got != "" {
		t.Fatalf("healthy environment = %q, want %q (no warning text at all)", got, "")
	}
	if got := initialBootstrapStatus(nil, configenv.Environment{}); got != "" {
		t.Fatalf("zero-value environment = %q, want %q", got, "")
	}
}

func TestFinalBootstrapStatus(t *testing.T) {
	const warning = "config error: /tmp/late/config.json: invalid character 'a'"
	logitBiasToast := &tui.ToastMsg{Text: "Applied logit biases"}
	failedLogitBiasToast := &tui.ToastMsg{Text: "Logit bias failed: tokenize error", Warning: true}
	tests := []struct {
		name    string
		warning string
		logit   *tui.ToastMsg
		want    *tui.ToastMsg
	}{
		{name: "no warnings"},
		{name: "logit bias only", logit: logitBiasToast, want: logitBiasToast},
		{name: "logit bias failure only", logit: failedLogitBiasToast, want: failedLogitBiasToast},
		{name: "config warning", warning: warning, want: &tui.ToastMsg{Text: warning, Warning: true, Duration: 10 * time.Second}},
		{name: "both messages", warning: warning, logit: logitBiasToast, want: &tui.ToastMsg{Text: warning + " • " + logitBiasToast.Text, Warning: true, Duration: 10 * time.Second}},
		{name: "both warnings", warning: warning, logit: failedLogitBiasToast, want: &tui.ToastMsg{Text: warning + " • " + failedLogitBiasToast.Text, Warning: true, Duration: 10 * time.Second}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := finalBootstrapStatus("Backend: llama.cpp", true, tt.warning, tt.logit)
			if got.Active || !got.RefreshView || !got.Warning || got.Text != "Backend: llama.cpp" {
				t.Fatalf("unexpected final bootstrap status: %#v", got)
			}
			if tt.want == nil {
				if got.NextToast != nil {
					t.Fatalf("unexpected next toast: %#v", got.NextToast)
				}
			} else if got.NextToast == nil || *got.NextToast != *tt.want {
				t.Fatalf("next toast = %#v, want %#v", got.NextToast, tt.want)
			}
		})
	}
	if logitBiasToast.Text != "Applied logit biases" || logitBiasToast.Warning || logitBiasToast.Duration != 0 {
		t.Fatalf("logit bias toast was modified: %#v", logitBiasToast)
	}
}

// TestHealthyConfigProducesNoWarningToast pins the coupling between the TWO
// consumers of the value initialBootstrapStatus returns: main() paints it as
// the initial status-bar text AND passes the very same string through
// runBootstrap to finalBootstrapStatus, which treats ANY non-empty text as a
// problem and raises a 10-second warning toast with it (prefixing that text
// onto the logit-bias toast). So the status-bar placeholder must never move
// inside initialBootstrapStatus: if it does, every healthy session ends backend
// discovery with a spurious "⚠ Starting..." toast, and the assertion below on
// finalBootstrapStatus("Ready", false, "", nil) is what fails first.
func TestHealthyConfigProducesNoWarningToast(t *testing.T) {
	healthy := initialBootstrapStatus(nil, durableBootstrapEnv(t))
	if healthy != "" {
		t.Fatalf("a healthy config must produce no warning text, got %q", healthy)
	}

	// The contract at the other end: no text in, no toast out.
	msg := finalBootstrapStatus("Ready", false, healthy, nil)
	if msg.NextToast != nil {
		t.Fatalf("healthy config must end discovery with NO toast, got %#v", msg.NextToast)
	}
	if msg.Warning || msg.Text != "Ready" {
		t.Fatalf("healthy config must end discovery with a plain Ready status, got %#v", msg)
	}

	// A real provenance warning must still reach the toast verbatim, as a
	// warning, with the 10s dwell — the "" above is the exception, not the
	// silencing of the whole channel.
	readOnly := initialBootstrapStatus(nil, readOnlyBootstrapEnv(t))
	if !strings.HasPrefix(readOnly, "config is read-only here") {
		t.Fatalf("read-only fixture must produce the provenance warning, got %q", readOnly)
	}
	warnMsg := finalBootstrapStatus("Ready", false, readOnly, nil)
	if warnMsg.NextToast == nil {
		t.Fatalf("a provenance warning must still raise a toast, got %#v", warnMsg)
	}
	if !warnMsg.NextToast.Warning {
		t.Fatalf("the toast must be a warning toast, got %#v", warnMsg.NextToast)
	}
	if warnMsg.NextToast.Duration != 10*time.Second {
		t.Fatalf("warning toast duration = %v, want %v", warnMsg.NextToast.Duration, 10*time.Second)
	}
	if !strings.Contains(warnMsg.NextToast.Text, readOnly) {
		t.Fatalf("toast must carry the warning text %q, got %q", readOnly, warnMsg.NextToast.Text)
	}
	if strings.Contains(warnMsg.NextToast.Text, "Starting") {
		t.Fatalf("the startup placeholder must never reach a toast: %q", warnMsg.NextToast.Text)
	}

	// With nothing to warn about, a queued logit-bias toast is delivered
	// as-is instead of being replaced by a config warning.
	logit := &tui.ToastMsg{Text: "Applied logit biases"}
	if got := finalBootstrapStatus("Ready", false, healthy, logit); got.NextToast != logit {
		t.Fatalf("healthy config must leave the logit-bias toast alone, got %#v", got.NextToast)
	}
}
