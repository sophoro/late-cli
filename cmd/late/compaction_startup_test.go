package main

import (
	"testing"

	"late/internal/compaction"
	appconfig "late/internal/config"
	"late/internal/tui"
)

// TestSeedCompactionFacts pins pre-program footer fact seeding so main() sets
// model.Compaction directly before tea.NewProgram without any synchronous
// p.Send before p.Run().
func TestSeedCompactionFacts(t *testing.T) {
	t.Run("off mode stays zero even with pipeline and store", func(t *testing.T) {
		store := compaction.NewStore()
		store.Put("r:1", "kept text")
		p := compaction.NewOfflinePipeline(compaction.PipelineOptions{})

		if got := seedCompactionFacts(appconfig.CompactionModeOff, "openrouter", 0.35, store, p); got != (tui.CompactionFacts{}) {
			t.Fatalf("off mode = %+v, want zero CompactionFacts", got)
		}
		if got := seedCompactionFacts("", "openrouter", 0.35, store, p); got != (tui.CompactionFacts{}) {
			t.Fatalf("empty mode = %+v, want zero CompactionFacts", got)
		}
	})

	t.Run("unwired pipeline preserves mode for no-backend warning chip", func(t *testing.T) {
		got := seedCompactionFacts(appconfig.CompactionModeShadow, "openrouter", 0.35, nil, nil)
		want := tui.CompactionFacts{Mode: appconfig.CompactionModeShadow}
		if got != want {
			t.Fatalf("unwired shadow = %+v, want %+v", got, want)
		}
	})

	t.Run("offline shadow pipeline reports offline backend and display threshold", func(t *testing.T) {
		p := compaction.NewOfflinePipeline(compaction.PipelineOptions{})
		store := compaction.NewStore()

		got := seedCompactionFacts(appconfig.CompactionModeShadow, "", 0.35, store, p)
		want := tui.CompactionFacts{
			Mode:      appconfig.CompactionModeShadow,
			Backend:   compaction.OfflineBackendName,
			Threshold: 0.35,
		}
		if got != want {
			t.Fatalf("offline shadow = %+v, want %+v", got, want)
		}
	})

	t.Run("enabled armed pipeline reports store size and armed threshold", func(t *testing.T) {
		store := compaction.NewStore()
		store.Put("r:1", "first relocated run")
		store.Put("r:2", "second relocated run")
		p := compaction.NewOfflinePipeline(compaction.PipelineOptions{})
		p.EnableRelocation(store, 0.45)

		got := seedCompactionFacts(appconfig.CompactionModeEnabled, "", 0.35, store, p)
		want := tui.CompactionFacts{
			Mode:      appconfig.CompactionModeEnabled,
			Backend:   compaction.OfflineBackendName,
			Threshold: 0.45,
			StoreSize: 2,
			// The byte total rides in with the record count: the exact size of the
			// two originals ("first relocated run" + "second relocated run"),
			// read from the live store rather than accumulated.
			StoreBytes: 39,
		}
		if got != want {
			t.Fatalf("armed enabled = %+v, want %+v", got, want)
		}
	})

	t.Run("pre-poisoned pipeline surfaces degraded state on frame 1", func(t *testing.T) {
		p := compaction.NewOfflinePipeline(compaction.PipelineOptions{})
		p.SetWarningSink(func(string) {})
		p.DisableAuth("401 unauthorized")

		got := seedCompactionFacts(appconfig.CompactionModeEnabled, "openrouter", 0.35, compaction.NewStore(), p)
		if !got.Degraded || got.Reason != "401 unauthorized" || got.Backend != compaction.OfflineBackendName {
			t.Fatalf("pre-poisoned = %+v, want Degraded=true with reason and backend", got)
		}
	})
}

func TestApplyAdmissionEvent(t *testing.T) {
	f := tui.CompactionFacts{
		Mode:         appconfig.CompactionModeEnabled,
		Runs:         1,
		FrozenPrefix: 12,
		StoreSize:    3,
		TokensSaved:  500,
	}

	applyAdmissionEvent(&f, compaction.AdmissionEvent{
		ToolName:       "bash",
		TokensSaved:    1200,
		SegmentsElided: 4,
		StoreSize:      5,
	})
	if f.TokensSaved != 1700 || f.SegmentsElided != 4 || f.StoreSize != 5 || f.Tripwires != 0 {
		t.Fatalf("after savings event = %+v", f)
	}
	if f.Runs != 1 || f.FrozenPrefix != 12 {
		t.Fatalf("admission must not alter history run counters: %+v", f)
	}

	applyAdmissionEvent(&f, compaction.AdmissionEvent{
		ToolName:  "read_file",
		StoreSize: 6,
		Tripwire:  true,
	})
	if f.Tripwires != 1 || f.StoreSize != 6 || f.TokensSaved != 1700 || f.SegmentsElided != 4 {
		t.Fatalf("after tripwire event = %+v", f)
	}
}
