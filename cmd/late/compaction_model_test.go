package main

import (
	"strings"
	"testing"
)

// TestCompactionModelPinningWarning pins the two operator-confusion cases a
// pinned decisions model id creates. The legitimate combination — a pinned
// ~typesafe/... alias on the openrouter scorer — must stay SILENT, or the
// warning becomes noise operators learn to ignore.
func TestCompactionModelPinningWarning(t *testing.T) {
	for _, tc := range []struct {
		name       string
		model      string
		configured string
		resolved   string
		wants      []string
	}{
		{"no pin says nothing", "", "", "openrouter", nil},
		{"no pin with offline says nothing", "", "offline", "", nil},
		{
			name:       "pin with the offline scripted scorer",
			model:      "~typesafe/jev-lts",
			configured: "offline",
			wants:      []string{"compaction-model", "~typesafe/jev-lts", "offline", "unused"},
		},
		{
			name:       "pin with the stale backend",
			model:      "jev-2.5",
			configured: "stale",
			wants:      []string{"compaction-model", "jev-2.5", "stale", "unused"},
		},
		{
			name:     "scoped pin on openrouter is the point of the knob",
			model:    "~typesafe/jev-lts",
			resolved: "openrouter",
		},
		{
			name:     "scoped pin on a different scorer",
			model:    "~typesafe/jev-lts",
			resolved: "typesafe",
			wants:    []string{"compaction-model", "~typesafe/jev-lts", "typesafe", "fail open"},
		},
		{
			name:     "plain id on the gateway is unremarkable",
			model:    "jev-2.5",
			resolved: "gateway",
		},
		{
			name:     "unresolved backend cannot be judged",
			model:    "~typesafe/jev-lts",
			resolved: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := compactionModelPinningWarning(tc.model, tc.configured, tc.resolved)
			if len(tc.wants) == 0 {
				if got != "" {
					t.Errorf("compactionModelPinningWarning(%q, %q, %q) = %q, want no warning",
						tc.model, tc.configured, tc.resolved, got)
				}
				return
			}
			if got == "" {
				t.Fatalf("compactionModelPinningWarning(%q, %q, %q) = \"\", want a warning",
					tc.model, tc.configured, tc.resolved)
			}
			for _, w := range tc.wants {
				if !strings.Contains(got, w) {
					t.Errorf("warning %q does not mention %q", got, w)
				}
			}
		})
	}
}
