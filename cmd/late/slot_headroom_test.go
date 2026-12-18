package main

import (
	"strings"
	"testing"
)

// TestSlotHeadroomNotice pins when the startup slot-headroom notice fires.
// The rule is "children can claim every slot": a notice only when the server's
// slot count is known (> 0) AND the concurrent-subagent ceiling reaches it.
// Equal counts is the notice case — with 2 slots and 2 allowed children a full
// batch already leaves the orchestrator nothing of its own.
func TestSlotHeadroomNotice(t *testing.T) {
	tests := []struct {
		name           string
		inferenceSlots int
		maxAsync       int
		wantNotice     bool
	}{
		{
			name:           "slot count unknown says nothing",
			inferenceSlots: 0,
			maxAsync:       4,
			wantNotice:     false,
		},
		{
			name:           "batch fills every slot",
			inferenceSlots: 2,
			maxAsync:       2,
			wantNotice:     true,
		},
		{
			name:           "headroom left for the orchestrator",
			inferenceSlots: 4,
			maxAsync:       2,
			wantNotice:     false,
		},
		{
			name:           "one child on two slots",
			inferenceSlots: 2,
			maxAsync:       1,
			wantNotice:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := slotHeadroomNotice(tt.inferenceSlots, tt.maxAsync)

			if !tt.wantNotice {
				if got != "" {
					t.Fatalf("slotHeadroomNotice(%d, %d) = %q, want no notice", tt.inferenceSlots, tt.maxAsync, got)
				}
				return
			}

			if got == "" {
				t.Fatalf("slotHeadroomNotice(%d, %d) = \"\", want a notice", tt.inferenceSlots, tt.maxAsync)
			}
			for _, want := range []string{"max-async-subagents", "/cache"} {
				if !strings.Contains(got, want) {
					t.Errorf("notice = %q, want it to mention %q", got, want)
				}
			}
			if strings.ContainsAny(got, "\n") {
				t.Errorf("notice = %q, want one paragraph with no line breaks", got)
			}
		})
	}
}
