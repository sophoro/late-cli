package compaction

// The DecisionClient side of profile-at-admission: ProfileBatch asks the
// five profile dimensions per item on one request (reference profile.py
// _plan/_questions/_profile_batch), including the per-item batch SPLIT
// when the firewall refuses to read a request (KindRejected /
// JevRejectedError), and the parse of noul + choice answers back into
// Profiles. It shares every transport/retry/rate-limit mechanism with
// ScoreBatch via attemptRaw.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"late/internal/common"
)

// Profiler is the optional multi-question extension of Scorer: score the
// gate's keep question AND the profile dimensions (injection, type, role,
// lifetime) in one request per batch. *DecisionClient implements it
// against the decisions endpoint; ScriptedScorer implements it
// deterministically offline. Callers fall back to Scorer (keep-only)
// when the scorer implements neither the profiles nor the gate needs them.
type Profiler interface {
	// ProfileBatch returns one Profile per input item id — never a partial
	// map, so a failed item is a Failed profile (Keep=1), not a missing
	// key. The returned error joins *ItemScoreError values for items whose
	// profile failed UNRESOLVED; firewall refusals are resolved into
	// Profile.Rejected (the quarantine signal) and stay out of the error,
	// so the caller's fail-open path never discards a quarantine.
	ProfileBatch(ctx context.Context, task string, items map[string]Item) (map[string]Profile, error)
}

var _ Profiler = (*DecisionClient)(nil)

// Protocol packing numbers for the profile request (profile.py): five
// questions per item divide the 32-question ceiling by five; the packing
// runs at 90% headroom on both state budgets, matching profile.py's
// _HEADROOM.
const (
	// profileHeadroomPercent scales both token budgets (profile.py
	// _HEADROOM = 0.9).
	profileHeadroomPercent = 90
	// MaxLongestQuestionStateTokens is the protocol's
	// STATE_PLUS_LONGEST_QUESTION_TOKENS ceiling: state + the single
	// longest question must fit it, whatever the batch.
	MaxLongestQuestionStateTokens = 32_000
	// maxProfileItemsPerRequest: 32 questions / 5 dimensions = 6 items.
	// (numProfileDimensions mirrors len(ProfileDimensions); the init assert
	// below keeps them honest — a len() of a slice is not a constant.)
	maxProfileItemsPerRequest = MaxItemsPerRequest / numProfileDimensions
)

// numProfileDimensions is len(ProfileDimensions) as a constant.
const numProfileDimensions = 5

func init() {
	if len(ProfileDimensions) != numProfileDimensions {
		panic("compaction: ProfileDimensions/numProfileDimensions drifted")
	}
}

// profileBudgetTokens estimates (sum, longest) of the five per-ref
// question payloads from the representative "i0" stand-in — the same
// planner trick as budgetQuestionTokens, extended to the whole dimension
// set (profile.py _plan).
func profileBudgetTokens() (sum int, longest int) {
	for _, q := range profileQuestionsFor("i0") {
		b, err := json.Marshal(q)
		if err != nil {
			// Cannot fail on plain-string structs; the fallback keeps the
			// budget estimate conservative.
			b = []byte(`{"type":"choice","instructions":"placeholder for the profile dimension budget estimate","criteria":{"a":"desc","b":"desc"}}`)
		}
		n := common.EstimateTokenCount(string(b))
		sum += n
		if n > longest {
			longest = n
		}
	}
	return sum, longest
}

// isRejectedErr reports whether err (anywhere in the chain) is the
// firewall's content refusal.
func isRejectedErr(err error) bool {
	var ce *Error
	return errors.As(err, &ce) && ce.Kind == KindRejected
}

// ProfileBatch profiles every item against the task with the five
// reference dimensions, batched under the protocol ceilings (6 items,
// 90% of the 64k state+all-questions budget, 90% of the 32k
// state+longest-question budget; items in lexicographic id order, so the
// split is deterministic). A batch the service refuses to read (403) is
// retried ITEM BY ITEM so one hostile segment does not leave its batch
// unscored; an item still refused alone comes back Rejected (the gate's
// quarantine trigger) without poisoning the client.
//
// Every item gets a Profile; nothing fails hard. The error joins
// *ItemScoreError for failed/rejected items; a Failed profile carries
// Keep=1 so the downstream decision keeps the content (fail-open).
func (c *DecisionClient) ProfileBatch(ctx context.Context, task string, items map[string]Item) (map[string]Profile, error) {
	profiles := make(map[string]Profile, len(items))
	if len(items) == 0 {
		return profiles, nil
	}
	if strings.TrimSpace(task) == "" {
		task = defaultTask
	}
	ids := make([]string, 0, len(items))
	for id := range items {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	if c.Unavailable() {
		errs := make([]error, 0, len(ids))
		for _, id := range ids {
			profiles[id] = failedProfile(id, errScoringDisabled.Error())
			errs = append(errs, &ItemScoreError{ItemID: id, Err: authError(0, opProfileBatch, errScoringDisabled)})
		}
		return profiles, errors.Join(errs...)
	}

	qSum, qLongest := profileBudgetTokens()
	envelope := requestOverheadTokens + common.EstimateTokenCount(task)
	allBudget := MaxStateTokens * profileHeadroomPercent / 100
	longestBudget := MaxLongestQuestionStateTokens * profileHeadroomPercent / 100

	// stateCost counts only what enters the STATE (item text + ref + the
	// JSON around them); the questions are budgeted per item on top, the
	// reference's fits(state_tokens, count) shape.
	stateCost := func(itemTokens int, ref string) int {
		return itemTokens + common.EstimateTokenCount(ref) + perItemWireTokens
	}
	fits := func(stateTokens, count int) bool {
		return count <= maxProfileItemsPerRequest &&
			stateTokens+qSum*count <= allBudget &&
			stateTokens+qLongest <= longestBudget
	}

	var (
		errs       []error
		batch      []packed
		batchState = envelope
		batchIndex int
	)
	record := func(id string, p Profile, perr error) {
		profiles[id] = p
		if perr != nil {
			errs = append(errs, &ItemScoreError{ItemID: id, Err: perr})
		}
	}
	failBatch := func(reqErr error) {
		for _, p := range batch {
			if isRejectedErr(reqErr) {
				// A single-item batch that is refused (or the split's
				// residue): the verdict belongs in the profile, not the
				// error — the gate quarantines it.
				record(p.id, rejectedProfile(p.id, reqErr.Error()), nil)
				continue
			}
			record(p.id, failedProfile(p.id, reqErr.Error()), reqErr)
		}
	}
	flush := func() {
		if len(batch) == 0 {
			return
		}
		got, reqErr := c.profileBatchRequest(ctx, task, batch, batchIndex)
		switch {
		case reqErr != nil && isRejectedErr(reqErr) && len(batch) > 1:
			// The firewall refused to read the batch: split and retry item
			// by item, so one hostile segment does not leave every other
			// segment unscored (profile.py _profile_batch's recursion).
			for _, p := range batch {
				single, serr := c.profileBatchRequest(ctx, task, []packed{p}, batchIndex)
				if serr != nil {
					if isRejectedErr(serr) {
						// Resolved into the profile: the gate quarantines.
						// Not an error (see profileItemErr).
						record(p.id, rejectedProfile(p.id, serr.Error()), nil)
					} else {
						record(p.id, failedProfile(p.id, serr.Error()), serr)
					}
					continue
				}
				pr, ok := single[p.id]
				if !ok {
					record(p.id, failedProfile(p.id, "profile response missing answers"),
						fmt.Errorf("profile response missing answers for %q", p.id))
					continue
				}
				record(p.id, pr, profileItemErr(p.id, pr))
			}
		case reqErr != nil:
			failBatch(reqErr)
		default:
			for _, p := range batch {
				pr, ok := got[p.id]
				if !ok {
					record(p.id, failedProfile(p.id, "profile response missing answers"),
						fmt.Errorf("profile response missing answers for %q", p.id))
					continue
				}
				record(p.id, pr, profileItemErr(p.id, pr))
			}
		}
		batch = nil
		batchState = envelope
		batchIndex++
	}

	for _, id := range ids {
		it := items[id]
		tok := it.Tokens
		if tok <= 0 {
			tok = common.EstimateTokenCount(it.Text)
		}
		if !fits(envelope+stateCost(tok, id), 1) {
			// The reference's planner marks an item that cannot fit alone
			// ("oversized"): a failed profile keeps the content; the rest
			// of the batch still scores.
			reason := fmt.Sprintf("item too large to profile: %d estimated tokens exceeds the profile budgets (%d all-questions / %d longest-question)",
				tok, allBudget, longestBudget)
			record(id, failedProfile(id, "oversized"), budgetError(opProfileBatch, fmt.Errorf("%s", reason)))
			continue
		}
		if !fits(batchState+stateCost(tok, id), len(batch)+1) {
			flush()
		}
		batch = append(batch, packed{id: id, it: it, tok: tok})
		batchState += stateCost(tok, id)
	}
	flush()

	return profiles, errors.Join(errs...)
}

// profileItemErr renders the per-item error for a Failed profile (nil for
// usable ones AND for rejected ones — a firewall refusal is fully resolved
// into Profile.Rejected, which the gate turns into quarantine; surfacing
// it as an error would make CompactToolOutput fail open and lose the
// quarantine, the opposite of safety).
func profileItemErr(id string, p Profile) error {
	if !p.Failed || p.Rejected {
		return nil
	}
	return fmt.Errorf("profile item %q: %s", id, p.Error)
}

// profileBatchRequest sends one profile batch (5 questions per item) and
// parses the answers; the retry loop mirrors scoreBatchRequest (auth and
// validation return on the first attempt; KindRejected is NOT retried —
// the caller resolves it by splitting). batchIndex is bookkeeping for
// diagnostics only.
func (c *DecisionClient) profileBatchRequest(ctx context.Context, task string, batch []packed, batchIndex int) (map[string]Profile, error) {
	if c.Unavailable() {
		return nil, authError(0, opProfileBatch, errScoringDisabled)
	}
	items := make([]stateItem, len(batch))
	questions := make(map[string]decisionQuestion, len(batch)*len(ProfileDimensions))
	for i, p := range batch {
		items[i] = stateItem{Ref: p.id, Text: p.it.Text}
		for k, q := range profileQuestionsFor(p.id) {
			questions[k] = q
		}
	}
	body, err := json.Marshal(decisionRequest{
		Model:     c.backend.Backend.Model,
		State:     decisionState{Task: task, Items: items},
		Questions: questions,
	})
	if err != nil {
		return nil, fmt.Errorf("encode decisions profile request: %w", err)
	}
	_ = batchIndex // diagnostics bookkeeping; the wire does not carry it

	var lastErr error
	for attempt := 1; attempt <= c.maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("decisions request canceled: %w", err)
		}
		raw, _, err := c.attemptRaw(ctx, body, opProfileBatch)
		if err == nil {
			return profilesFromAnswers(batch, raw), nil
		}
		lastErr = err
		if !isRetryableDecisionError(err) {
			break
		}
		if attempt == c.maxAttempts {
			break
		}
		if err := sleepCtx(ctx, c.retryDelay(attempt, retryAfterFrom(err))); err != nil {
			return nil, fmt.Errorf("decisions request canceled during backoff: %w", err)
		}
	}
	return nil, lastErr
}

// profilesFromAnswers rebuilds one Profile per batch item from the raw
// answer map keyed "<ref>:<dimension>" (profile.py _from_answers): both
// noul answers and all three valid choice picks must be present, or the
// item's whole profile fails (conservative defaults, keep=1).
func profilesFromAnswers(batch []packed, raw map[string]json.RawMessage) map[string]Profile {
	out := make(map[string]Profile, len(batch))
	get := func(id, dim string) (json.RawMessage, bool) {
		v, ok := raw[id+":"+dim]
		return v, ok && len(v) > 0
	}
	for _, p := range batch {
		keepRaw, okK := get(p.id, DimKeep)
		injRaw, okI := get(p.id, DimInjection)
		if !okK || !okI {
			out[p.id] = failedProfile(p.id, "missing keep/injection answer")
			continue
		}
		keep, errK := parseScore(keepRaw)
		injection, errI := parseScore(injRaw)
		if errK != nil || errI != nil {
			out[p.id] = failedProfile(p.id, "missing keep/injection answer")
			continue
		}
		typ, typProbs, errT := parseChoiceAnswer(p.id+"."+DimType, mustGet(get(p.id, DimType)))
		if errT != nil || !inOptions(typ, TypeOptions) {
			out[p.id] = failedProfile(p.id, "missing or invalid choice answer")
			continue
		}
		role, roleProbs, errR := parseChoiceAnswer(p.id+"."+DimRole, mustGet(get(p.id, DimRole)))
		if errR != nil || !inOptions(role, RoleOptions) {
			out[p.id] = failedProfile(p.id, "missing or invalid choice answer")
			continue
		}
		life, _, errL := parseChoiceAnswer(p.id+"."+DimLifetime, mustGet(get(p.id, DimLifetime)))
		if errL != nil || !inOptions(life, LifetimeOptions) {
			out[p.id] = failedProfile(p.id, "missing or invalid choice answer")
			continue
		}
		out[p.id] = Profile{
			Keep: keep, Injection: injection,
			Type: typ, Role: role, Lifetime: life,
			TypeProbs: typProbs, RoleProbs: roleProbs,
		}
	}
	return out
}

func mustGet(v json.RawMessage, ok bool) json.RawMessage {
	if !ok {
		return nil
	}
	return v
}

func inOptions(name string, options []string) bool {
	for _, o := range options {
		if o == name {
			return true
		}
	}
	return false
}

// parseChoiceAnswer parses one choice answer (types.py ChoiceAnswer):
// {"type":"choice","choice":"<option>","probabilities":{…},"confidence":…}.
// A bare JSON string is also accepted (the same local-gateway leniety
// parseScore carries for numbers), with no probabilities.
func parseChoiceAnswer(name string, v json.RawMessage) (string, map[string]float64, error) {
	trimmed := strings.TrimSpace(string(v))
	if trimmed == "" {
		return "", nil, fmt.Errorf("empty %s answer", name)
	}
	var ca struct {
		Type          string             `json:"type"`
		Choice        string             `json:"choice"`
		Probabilities map[string]float64 `json:"probabilities"`
	}
	if err := json.Unmarshal([]byte(trimmed), &ca); err == nil && ca.Type == "choice" && ca.Choice != "" {
		return ca.Choice, ca.Probabilities, nil
	}
	var s string
	if err := json.Unmarshal([]byte(trimmed), &s); err == nil && s != "" {
		return s, nil, nil
	}
	payload := trimmed
	if len(payload) > 64 {
		payload = payload[:64] + "…"
	}
	return "", nil, fmt.Errorf("unexpected %s answer payload %s", name, payload)
}
