package config

import "fmt"

// UpsertModel returns a staged copy of cfg carrying an entry for
// setting.URL/setting.Model, plus that entry as it now exists in the copy. It
// is the one collision policy shared by `late config add-model` and the TUI
// /model picker (plan decision D5), so a model added from either surface
// lands in models[] the same way.
//
// cfg is NEVER mutated and cfg.Models is never aliased by the result. The
// picker stages its save with a shallow Config copy that deep-copies only
// AgentModels (internal/tui/update.go:1122-1126), so an append onto a shared
// models[] slice would write the new entry into the live config even when the
// save is then refused. The copy comes from Config.Clone() (config.go:444-468)
// and Clone's Models slice is a fresh slices.Clone, so the returned Config is
// independently mutable: stage it, commit only after the save succeeds. Every
// other field of cfg is carried over untouched, and a nil cfg is treated as
// the empty config.
//
// Which entry a setting lands on, in order:
//
//  1. An entry that already describes the SAME url AND the SAME model is
//     updated in place: slice order and length are preserved, and only the
//     fields setting actually supplies are filled in (see mergeModelEntry), so
//     a re-run cannot blank a stored key or a declared context window. The
//     entry's id is never rewritten, which is what keeps an entry created with
//     `--id` — or one that already carries a suffixed id from rule 2 —
//     answering the same reference across re-runs instead of accumulating
//     duplicates.
//  2. Otherwise, when the reference this setting would introduce —
//     ModelSetting.Reference() (config.go:87-92): its id, else its model name —
//     is already how another entry answers, a NEW id `name-2`, `name-3`, …
//     (the smallest unused) is allocated for it. That is the
//     different-provider-serves-the-same-model-name collision: agent_models
//     resolves an entry by id first and by model name second (see
//     GetModelForAgent, config.go:1223-1245), so two entries answering one
//     reference would silently route an agent to whichever came first. The
//     suffixed id becomes the new entry's Reference().
//  3. Otherwise the entry is appended with its ID left as the caller passed
//     it — empty for a plain add — so Reference() is the model name, which
//     GetModelForAgent accepts through its legacy model-name pass
//     (config.go:1239-1243). Keeping ids out of the common case leaves
//     hand-written and CLI-created configs as clean as the ones users write by
//     hand.
//
// Only keys ModelSetting already declares are written (config.go:43-71), so
// the strict models[] key walk (models_entry_keys.go:31-38) keeps accepting
// what is saved and no documented config key changes.
func UpsertModel(cfg *Config, setting ModelSetting) (*Config, ModelSetting) {
	staged := cfg.Clone()

	if i := sameEndpointEntry(staged.Models, setting); i >= 0 {
		mergeModelEntry(&staged.Models[i], setting)
		return staged, staged.Models[i]
	}

	next := setting
	if ref := setting.Reference(); modelRefTaken(staged.Models, ref) {
		next.ID = freeModelID(staged.Models, ref)
	}
	staged.Models = append(staged.Models, next)
	return staged, next
}

// ModelForRef resolves one reference — an agent_models value, a picker
// selection, a `late config remove-model` argument — against cfg.Models with
// the same matching order GetModelForAgent uses for its entry lookup: an
// entry's ID first, then its Model as the fallback for name-based configs
// (config.go:1233-1243). GetModelForAgent cannot serve these callers: it takes
// an agent ROLE and bails out when AgentModels is nil (config.go:1224-1230),
// and a caller that already holds the reference has no role in mind. An empty
// ref never matches — there is nothing to disambiguate, and matching it would
// hand back an entry that names no model at all. A nil config has no entries.
func ModelForRef(cfg *Config, ref string) (ModelSetting, bool) {
	if cfg == nil || ref == "" {
		return ModelSetting{}, false
	}
	// Prefer stable IDs so providers exposing the same model name remain
	// distinguishable (the same reason UpsertModel allocates suffixed ids).
	for _, m := range cfg.Models {
		if m.ID != "" && m.ID == ref {
			return m, true
		}
	}
	// Backward compatibility for name-based agent_models entries.
	for _, m := range cfg.Models {
		if m.Model == ref {
			return m, true
		}
	}
	return ModelSetting{}, false
}

// sameEndpointEntry returns the index of the models[] entry that already
// describes setting's endpoint and model, or -1 when there is none. It matches
// on url+model rather than on the reference alone so an entry that carries an
// id keeps being found by the very setting that created it: matching on
// Reference() only would append a second entry for the same provider+model
// every time an `--id` entry is re-added, and the bare name appended beside an
// id-bearing entry is exactly the ambiguous reference rule 2 exists to
// prevent. An entry with no model name is never a match — it identifies
// nothing.
func sameEndpointEntry(models []ModelSetting, setting ModelSetting) int {
	if setting.Model == "" {
		return -1
	}
	for i, m := range models {
		if m.Model == setting.Model && m.URL == setting.URL {
			return i
		}
	}
	return -1
}

// mergeModelEntry fills in what setting supplies onto an existing entry and
// leaves the rest alone: an upsert declares "this endpoint serves this model,
// plus whatever else the caller knows", it is not a replacement. A re-add
// without --key must not erase the stored key, and 0 means "unset" for both
// per-model knobs — jev-autocompact-percent falls back to the global
// (config.go:49-57) and context-size-tokens means "unknown, discovery only"
// with a non-positive value ignored outright (config.go:59-83) — so zeros
// carry nothing to write. The ID stays as it is: it is the value agent_models
// already points at.
func mergeModelEntry(dst *ModelSetting, setting ModelSetting) {
	if setting.URL != "" {
		dst.URL = setting.URL
	}
	if setting.Model != "" {
		dst.Model = setting.Model
	}
	if setting.Key != "" {
		dst.Key = setting.Key
	}
	if setting.JevAutocompactPercent != 0 {
		dst.JevAutocompactPercent = setting.JevAutocompactPercent
	}
	if setting.ContextSizeTokens > 0 {
		dst.ContextSizeTokens = setting.ContextSizeTokens
	}
}

// modelRefTaken reports whether ref is already how one of the models[] entries
// answers: as its Reference(), or as its bare model name — the reference
// GetModelForAgent falls back to (config.go:1239-1243). Both count because
// agent_models values are resolved through both passes: a fresh id colliding
// with another entry's name is exactly as ambiguous as two equal ids. The
// empty ref is never taken, since there is nothing to disambiguate.
func modelRefTaken(models []ModelSetting, ref string) bool {
	if ref == "" {
		return false
	}
	for _, m := range models {
		if m.Reference() == ref || m.Model == ref {
			return true
		}
	}
	return false
}

// freeModelID allocates the smallest unused "<base>-N" id, numbering from 2
// (D5's name-2, name-3, …) so the base name itself stays free for the entry
// that legitimately has it.
func freeModelID(models []ModelSetting, base string) string {
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s-%d", base, n)
		if !modelRefTaken(models, candidate) {
			return candidate
		}
	}
}
