package compaction

// recall(): find earlier tool output from a loose description (port of
// jevctx/recall.py). expand serves an agent that knows the pointer id it
// wants; late in a long task the agent more often half-remembers — "the
// traceback from when the date tests first failed" — and the output it
// means may have been elided or compacted out of context altogether.
// Three steps, exactly as the reference:
//
//  1. Filter by structure: profiled records carry type/role distributions,
//     the names they mention and where they came from. Filters are soft —
//     role="evidence" keeps a record in which some segment is evidence
//     with probability at least min_prob (PRESENCE, not the token-weighted
//     share, so a long log with a short traceback still counts) — and
//     exact on names.
//  2. Shortlist lexically: BM25 (Store.Search), plus a bonus for each name
//     the query mentions, plus recency; at most `shortlist` (default 90 —
//     the reference's replay: widening 30→90 took top-3 on
//     identifier-free queries from 53% to 69%).
//  3. Rerank with the scorer: each candidate becomes a CARD (labels,
//     source, names, the lines around the query terms, staleness note),
//     all cards score against the query in one batched request.
//
// What comes back is original text: whole records while they fit the
// budget, otherwise the excerpt around the matching lines with the record
// id so expand can fetch the rest. Every rerank decision logs as a
// kind=retrieve shadow line; returned records count as hits.
//
// Wire note (the documented Retrieve convention): this port's client asks
// one fixed noul question, so RECALL_QUESTION's wording travels in the
// task slot via RecallTask.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"late/internal/common"
)

// RECALL_QUESTION, verbatim from recall.py.
const (
	RecallQuestionInstructions = "`task` holds what the agent is looking for, and the work " +
		"it is doing. Is this stored item the thing it is looking for, or does it contain " +
		"it? Answer true only if the item would answer the request; related but different " +
		"output is false."
	RecallQuestionTrue  = "The item is, or contains, what the agent is looking for."
	RecallQuestionFalse = "The item is not what the agent is looking for."
)

// RecallTask composes the scoring task for one recall (same fixed-question
// envelope workaround as RetrieveTask): the reference question text, then
// "Looking for: <query>" and the current task digest (2000-char cap).
func RecallTask(query, task string) string {
	var b strings.Builder
	b.WriteString(RecallQuestionInstructions)
	b.WriteString(" (true: ")
	b.WriteString(RecallQuestionTrue)
	b.WriteString(" false: ")
	b.WriteString(RecallQuestionFalse)
	b.WriteString(") Looking for: ")
	b.WriteString(query)
	if task != "" {
		truncated := task
		if r := []rune(truncated); len(r) > 2000 {
			truncated = string(r[:2000])
		}
		b.WriteString("\n\nCurrent task: ")
		b.WriteString(truncated)
	}
	return b.String()
}

// Defaults from the reference recall() signature.
const (
	DefaultRecallK            = 3
	DefaultRecallBudgetTokens = 4000
	DefaultRecallMinProb      = 0.3
	DefaultRecallThreshold    = 0.4
	DefaultRecallShortlist    = 90
	DefaultRecallCardTokens   = 250
)

// RecallHit is one recalled record with the text the agent receives.
type RecallHit struct {
	Record    Record
	Score     float64
	Text      string
	Truncated bool
	// Relaxed marks that the name filter matched nothing and was dropped
	// to find these.
	Relaxed bool
	// Outdated is why a later action made the record stale ("" if not).
	Outdated string
}

var recallWordRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]{2,}`)

// recallTerms: words, and the parts of identifiers — parse_month and
// parseMonth both also yield parse and month, so a plain-language query
// meets code. (recall.py's _WORD drops the [A-Z]? single-letter stems at
// length < 3; the parts filter keeps parity.)
func recallTerms(query string) map[string]bool {
	terms := map[string]bool{}
	for _, word := range recallWordRe.FindAllString(query, -1) {
		terms[strings.ToLower(word)] = true
		for _, part := range identParts(word) {
			if len(part) >= 3 {
				terms[strings.ToLower(part)] = true
			}
		}
	}
	return terms
}

// identParts splits an identifier the way the reference's
// `[A-Z]?[a-z0-9]+|[A-Z]+(?![a-z])` does (Go's RE2 lacks the lookahead):
// camel/acronym runs — HTTPStatus yields HTTP and Status, parseMonth
// yields parse and Month, ABCdef yields AB and Cdef (the reference's
// backtracking quirk included).
func identParts(word string) []string {
	var parts []string
	rs := []rune(word)
	alnum := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	i := 0
	for i < len(rs) {
		if !alnum(rs[i]) {
			i++ // separators (_ and .) split parts, exactly like the regex
			continue
		}
		if !unicode.IsUpper(rs[i]) {
			k := i
			for k < len(rs) && alnum(rs[k]) && !unicode.IsUpper(rs[k]) {
				k++
			}
			parts = append(parts, string(rs[i:k]))
			i = k
			continue
		}
		j := i
		for j < len(rs) && unicode.IsUpper(rs[j]) {
			j++
		}
		switch {
		case j >= len(rs) || !alnum(rs[j]):
			parts = append(parts, string(rs[i:j]))
			i = j
		case j > i+1:
			// Acronym before a camel word: HTTPStatus -> HTTP, then the
			// shared S starts "Status".
			parts = append(parts, string(rs[i:j-1]))
			i = j - 1
		default:
			k := j
			for k < len(rs) && alnum(rs[k]) && !unicode.IsUpper(rs[k]) {
				k++
			}
			parts = append(parts, string(rs[i:k]))
			i = k
		}
	}
	return parts
}

// recallExcerpt is recall.py's excerpt(): whole text when it fits; else
// windows of `context` lines around the lines mentioning the most query
// terms, best first, emitted in original order with "... [line N]" between
// gaps. Deterministic, verbatim, never rewritten.
func recallExcerpt(text, query string, budgetTokens, contextLines int) (string, bool) {
	if budgetTokens <= 0 {
		budgetTokens = 1
	}
	if common.EstimateTokenCount(text) <= budgetTokens {
		return text, false
	}
	lines := strings.Split(text, "\n")
	terms := recallTerms(query)
	lineTerms := make([]map[string]bool, len(lines))
	for i, line := range lines {
		lineTerms[i] = recallTerms(line)
	}
	ranked := make([]int, len(lines))
	for i := range lines {
		ranked[i] = i
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		pi, pj := ranked[i], ranked[j]
		hi, hj := overlap(lineTerms[pi], terms), overlap(lineTerms[pj], terms)
		if hi != hj {
			return hi > hj
		}
		return pi < pj
	})
	chosen := map[int]bool{}
	for _, index := range ranked {
		if len(chosen) > 0 && overlap(lineTerms[index], terms) == 0 {
			break
		}
		trial := map[int]bool{}
		for i := max(0, index-contextLines); i < min(len(lines), index+contextLines+1); i++ {
			trial[i] = true
		}
		for i := range chosen {
			trial[i] = true
		}
		joined := joinLines(lines, trial)
		if common.EstimateTokenCount(joined) > budgetTokens {
			if len(chosen) == 0 {
				// Even one window is too big: take the head of it.
				head := min(len(lines), index+contextLines+1) - max(0, index-contextLines)
				keep := budgetTokens / 20
				if keep < 1 {
					keep = 1
				}
				if keep > head {
					keep = head
				}
				for i := max(0, index-contextLines); i < max(0, index-contextLines)+keep; i++ {
					chosen[i] = true
				}
			}
			break
		}
		for i := range trial {
			chosen[i] = true
		}
	}
	var out []string
	previous := -2
	for _, i := range sortedKeys(chosen) {
		if i != previous+1 {
			out = append(out, fmt.Sprintf("... [line %d]", i+1))
		}
		out = append(out, lines[i])
		previous = i
	}
	return strings.Join(out, "\n"), true
}

func overlap(a, b map[string]bool) int {
	if len(a) > len(b) {
		a, b = b, a
	}
	n := 0
	for t := range a {
		if b[t] {
			n++
		}
	}
	return n
}

func joinLines(lines []string, idx map[int]bool) string {
	picked := sortedKeys(idx)
	out := make([]string, 0, len(picked))
	for _, i := range picked {
		out = append(out, lines[i])
	}
	return strings.Join(out, "\n")
}

func sortedKeys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

// recallCardText: what the reranker sees of one record — labels,
// provenance, names, best lines, and whether a later action made it out
// of date (the reference's card()).
func recallCardText(rec *Record, query string, budget int, outdated string) string {
	names := ""
	if len(rec.Names) > 0 {
		shown := rec.Names
		if len(shown) > 12 {
			shown = shown[:12]
		}
		names = "; mentions " + strings.Join(shown, ", ")
	}
	role, typ := "?", "?"
	if rec.Profile != nil {
		if rec.Profile.Role != "" {
			role = rec.Profile.Role
		}
		if rec.Profile.Type != "" {
			typ = rec.Profile.Type
		}
	}
	label := fmt.Sprintf("%s, %s", role, typ)
	if rec.Kind == RecordKindAction {
		label = "the agent's own edit"
	}
	header := fmt.Sprintf("[%s] %s turn %d", label, rec.Origin.Source, rec.CreatedTurn)
	if names != "" {
		header += names
	}
	if outdated != "" {
		header += "; OUT OF DATE: " + outdated
	}
	body, _ := recallExcerpt(rec.Text, query, budget, 2)
	return header + "\n" + body
}

// recallMatches: the structural filters (presence-first distributions,
// substring name match against the extracted names OR the text).
func recallMatches(rec *Record, type_, role, name, source string, minProb float64) bool {
	if type_ == "" && role == "" && name == "" && source == "" {
		return true
	}
	if rec.Kind == RecordKindAction && (type_ != "" || role != "") {
		return false
	}
	types, roles := map[string]float64{}, map[string]float64{}
	if rec.Profile != nil {
		types = rec.Profile.TypePresence
		if len(types) == 0 {
			types = rec.Profile.TypeProbs
		}
		roles = rec.Profile.RolePresence
		if len(roles) == 0 {
			roles = rec.Profile.RoleProbs
		}
	}
	if type_ != "" && types[type_] < minProb {
		return false
	}
	if role != "" && roles[role] < minProb {
		return false
	}
	if source != "" && rec.Origin.Source != source {
		return false
	}
	if name != "" {
		lowered := strings.ToLower(name)
		found := false
		for _, n := range rec.Names {
			if strings.Contains(strings.ToLower(n), lowered) {
				found = true
				break
			}
		}
		if !found && !strings.Contains(strings.ToLower(rec.Text), lowered) {
			return false
		}
	}
	return true
}

// RecallParams carries one recall() call (zero fields take the reference
// defaults; Outdated may be nil).
type RecallParams struct {
	Query        string
	Type         string
	Role         string
	Name         string
	Source       string
	Task         string
	K            int
	BudgetTokens int
	MinProb      float64
	Threshold    float64
	Shortlist    int
	// Store optionally overrides the pipeline's armed store (used by
	// tests and ProactiveRecall).
	Store *Store
	// Outdated explains why a record is out of date ('' when it is not);
	// the reranker sees it on the card so a current copy can win, and the
	// agent sees it on the hit. nil = no staleness signal.
	Outdated func(rec *Record) string
}

// Recall is the agent-facing search (reference recall()): filter, lexical
// shortlist, scorer rerank, budgeted original text. Errors: empty query;
// scoring failures abort the read side with no records (the retrieve.go
// deviation note applies identically here). Auth-class failures also
// disable session scoring (the shared one-warning policy).
func (p *Pipeline) Recall(ctx context.Context, params RecallParams) ([]RecallHit, error) {
	if p == nil || (p.client == nil && !p.IsStaleOnly()) {
		return nil, fmt.Errorf("compaction: pipeline has no decision client")
	}
	if strings.TrimSpace(params.Query) == "" {
		return nil, errors.New("recall: query must be nonempty")
	}
	k := params.K
	if k == 0 {
		k = DefaultRecallK
	}
	budget := params.BudgetTokens
	if budget == 0 {
		budget = DefaultRecallBudgetTokens
	}
	if k < 1 || k > 10 || budget < 200 || budget > 16000 {
		return nil, errors.New("recall: k must be 1-10 and budget_tokens 200-16000")
	}
	minProb := params.MinProb
	if minProb == 0 {
		minProb = DefaultRecallMinProb
	}
	threshold := params.Threshold
	if threshold == 0 {
		threshold = DefaultRecallThreshold
	}
	shortlist := params.Shortlist
	if shortlist == 0 {
		shortlist = DefaultRecallShortlist
	}
	store := params.Store
	if store == nil {
		store, _ = p.relocationArmed()
	}
	if store == nil {
		return nil, nil
	}
	if dead, _ := p.authDisabled(); dead {
		return nil, nil
	}

	records := store.Records()

	// Fragment filter: an elided run whose whole-output record still exists
	// is redundant — the whole output is the better answer. (An unprofiled
	// gate stores no whole-output record, and then the fragment is all
	// there is.)
	hasFull := map[string]bool{}
	for _, r := range records {
		if r.Kind == RecordKindToolOutput {
			hasFull[r.ID] = true
		}
	}
	usable := func(r *Record) bool {
		return r.FullOutputID == "" || !hasFull[r.FullOutputID]
	}

	var candidates []*Record
	for _, r := range records {
		if usable(r) && recallMatches(r, params.Type, params.Role, params.Name, params.Source, minProb) {
			candidates = append(candidates, r)
		}
	}
	relaxed := false
	name := params.Name
	if len(candidates) == 0 && name != "" {
		// A name the agent misremembers should narrow the search, not end
		// it. Drop it and say so.
		for _, r := range records {
			if usable(r) && recallMatches(r, params.Type, params.Role, "", params.Source, minProb) {
				candidates = append(candidates, r)
			}
		}
		relaxed, name = true, ""
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	ranked := store.Search(params.Query, len(records))
	lexical := map[string]int{}
	for i, r := range ranked {
		lexical[r.ID] = len(ranked) - i
	}
	terms := recallTerms(params.Query)
	newest := 1
	for _, r := range candidates {
		if r.CreatedTurn > newest {
			newest = r.CreatedTurn
		}
	}
	prior := func(r *Record) float64 {
		named := 0
		queryLower := strings.ToLower(params.Query)
		for _, n := range r.Names {
			if strings.Contains(queryLower, strings.ToLower(n)) || overlap(recallTerms(n), terms) > 0 {
				named++
			}
		}
		return float64(lexical[r.ID]) + 5*float64(named) + float64(r.CreatedTurn)/float64(newest)
	}
	shortlisted := append([]*Record{}, candidates...)
	sort.SliceStable(shortlisted, func(i, j int) bool {
		pi, pj := prior(shortlisted[i]), prior(shortlisted[j])
		if pi != pj {
			return pi > pj
		}
		return shortlisted[i].ID < shortlisted[j].ID
	})
	if len(shortlisted) > shortlist {
		shortlisted = shortlisted[:shortlist]
	}

	// A name filter is part of what the agent is looking for.
	focus := params.Query
	if name != "" {
		focus = params.Query + " " + name
	}
	stale := map[string]string{}
	if params.Outdated != nil {
		for _, r := range shortlisted {
			if note := params.Outdated(r); note != "" {
				stale[r.ID] = note
			}
		}
	}
	var scores map[string]float64
	if p.IsStaleOnly() {
		// Judge-free mode: score purely from lexical BM25 + name-overlap +
		// recency signal instead of calling an LLM reranker. Require at least
		// some lexical or name match when the query contains searchable terms.
		scores = make(map[string]float64, len(shortlisted))
		rawScores := make(map[string]float64, len(shortlisted))
		maxRaw := 0.0
		queryLower := strings.ToLower(params.Query)
		for _, r := range shortlisted {
			matched := lexical[r.ID] > 0
			if !matched {
				for _, n := range r.Names {
					if strings.Contains(queryLower, strings.ToLower(n)) || overlap(recallTerms(n), terms) > 0 {
						matched = true
						break
					}
				}
			}
			if len(terms) > 0 && !matched {
				rawScores[r.ID] = 0
				continue
			}
			v := prior(r)
			rawScores[r.ID] = v
			if v > maxRaw {
				maxRaw = v
			}
		}
		if maxRaw > 0 {
			for _, r := range shortlisted {
				if rawScores[r.ID] > 0 {
					scores[r.ID] = rawScores[r.ID] / maxRaw
				}
			}
		}
	} else {
		items := make(map[string]Item, len(shortlisted))
		for _, r := range shortlisted {
			cardText := recallCardText(r, focus, DefaultRecallCardTokens, stale[r.ID])
			items[r.ID] = Item{Text: cardText, Tokens: common.EstimateTokenCount(cardText)}
		}
		var err error
		scores, err = p.client.ScoreBatch(ctx, RecallTask(params.Query, params.Task), items)
		if err != nil {
			var ce *Error
			if errors.As(err, &ce) && ce.Kind == KindAuth {
				p.noteAuthFailure(ce.Error())
			}
			return nil, err // read side aborts on unreliable ranking (retrieve.go note)
		}
	}

	byID := map[string]*Record{}
	for _, r := range shortlisted {
		byID[r.ID] = r
	}
	type scored struct {
		id    string
		score float64
	}
	order := make([]scored, 0, len(shortlisted))
	for _, r := range shortlisted {
		s, ok := scores[r.ID]
		if !ok {
			s = 0 // no answer is not an endorsement
		}
		order = append(order, scored{id: r.ID, score: s})
	}
	// Score desc, id asc for determinism; failed items (score 1.0 from the
	// scorer's fail-open) cannot be distinguished here, so ScoreBatch's
	// error contract governs: an all-failed batch errored out above.
	sort.Slice(order, func(i, j int) bool {
		if order[i].score != order[j].score {
			return order[i].score > order[j].score
		}
		return order[i].id < order[j].id
	})

	var hits []RecallHit
	spent := 0
	chosen := map[string]bool{}
	for _, item := range order {
		if item.score < threshold || len(hits) == k {
			continue
		}
		remaining := budget - spent
		if remaining < 100 {
			break
		}
		rec := byID[item.id]
		text, truncated := recallExcerpt(rec.Text, focus, min(remaining, budget/k*2), 6)
		spent += common.EstimateTokenCount(text)
		hits = append(hits, RecallHit{
			Record:    *rec,
			Score:     item.score,
			Text:      text,
			Truncated: truncated,
			Relaxed:   relaxed,
			Outdated:  stale[rec.ID],
		})
		chosen[rec.ID] = true
		store.Touch(rec.ID, false, true)
		// The outcome line is what turns this hit into a "used" sample for
		// calibration: like expand, both the record id and every segment id
		// (the admit decision lines name segments).
		if p.shadow != nil {
			_ = p.shadow.AppendOutcome(EntryTypeHit, rec.ID, 0)
			for _, segID := range rec.SegmentIDs {
				if segID != "" {
					_ = p.shadow.AppendOutcome(EntryTypeHit, segID, 0)
				}
			}
		}
	}

	// One kind=retrieve decision per reranked card — the same shape the
	// step-17 Retrieve logs (record id in SegmentID, the action word in
	// Decision), so replay tooling sees one retrieve vocabulary.
	if p.shadow != nil {
		now := p.now()
		taskHash := HashTask(RecallTask(params.Query, params.Task))
		for _, item := range order {
			action := RetrieveActionSkipped
			if chosen[item.id] {
				action = RetrieveActionInjected
			}
			_ = p.shadow.Append(ShadowEntry{
				TS:        now,
				TaskHash:  taskHash,
				SegmentID: item.id,
				Tokens:    byID[item.id].Tokens,
				Score:     item.score,
				Decision:  action,
				Type:      EntryTypeDecision,
				Kind:      DecisionKindRetrieve,
				Action:    action,
				Threshold: threshold,
			})
		}
	}
	return hits, nil
}

// RenderHits is the text the agent sees (recall.py render_hits): headers
// are metadata; everything else is verbatim.
func RenderHits(hits []RecallHit) string {
	if len(hits) == 0 {
		return "No stored output matched. Try a broader query or fewer filters."
	}
	var parts []string
	if hits[0].Relaxed {
		parts = append(parts, "(No stored output mentions that name; showing the best matches without it.)")
	}
	for _, h := range hits {
		role, typ := "?", "?"
		if h.Record.Profile != nil {
			if h.Record.Profile.Role != "" {
				role = h.Record.Profile.Role
			}
			if h.Record.Profile.Type != "" {
				typ = h.Record.Profile.Type
			}
		}
		note := ""
		if h.Truncated {
			note = fmt.Sprintf("; excerpt of %d tokens, expand id=%s for all", h.Record.Tokens, h.Record.ID)
		}
		warning := ""
		if h.Outdated != "" {
			warning = "; out of date: " + h.Outdated
		}
		label := fmt.Sprintf("%s, %s", role, typ)
		if h.Record.Kind == RecordKindAction {
			label = "your own edit"
		}
		parts = append(parts, fmt.Sprintf("[[record id=%s from %s turn %d; %s; match %.2f%s%s]]\n%s",
			h.Record.ID, h.Record.Origin.Source, h.Record.CreatedTurn, label, h.Score, warning, note, h.Text))
	}
	return strings.Join(parts, "\n\n")
}

// RecallForAgent is the recall tool's entry point: the pipeline supplies
// the staleness callback (its supersession index, keyed by the producing
// call id) and renders the hits. A store-less pipeline (relocation not
// armed) reports the empty-store line rather than an error.
func (p *Pipeline) RecallForAgent(ctx context.Context, query, name, typ, role, task string) (string, error) {
	store, _ := p.relocationArmed()
	if store == nil {
		return RenderHits(nil), nil
	}
	hits, err := p.Recall(ctx, RecallParams{
		Query: query,
		Name:  name,
		Type:  typ,
		Role:  role,
		Task:  task,
		Outdated: func(rec *Record) string {
			return p.SupersedeNote(rec.Origin.Ref)
		},
	})
	if err != nil {
		return "", err
	}
	return RenderHits(hits), nil
}

// Defaults for proactive recall on new user messages (matching
// integrations/opencode/jev.ts JEV_PROACTIVE=1).
const (
	DefaultProactiveRecallK            = 3
	DefaultProactiveRecallThreshold    = 0.6
	DefaultProactiveRecallBudgetTokens = 3000
	DefaultProactiveRecallQueryChars   = 2000
)

// ProactiveRecallBlock renders recalled hits inside a tagged block for
// request-scoped injection alongside the new user message ("" when empty).
func ProactiveRecallBlock(hits []RecallHit) string {
	if len(hits) == 0 {
		return ""
	}
	return `<recalled note="verbatim from earlier in this session, found for this message">` + "\n" +
		RenderHits(hits) + "\n</recalled>"
}

// ProactiveRecall searches store on the agent's behalf when a new user
// message arrives, judging shortlist candidates against the new user message
// itself at the higher proactive threshold.
func (p *Pipeline) ProactiveRecall(ctx context.Context, userMessage string, store *Store) ([]RecallHit, error) {
	if p == nil || store == nil || store.Len() == 0 {
		return nil, nil
	}
	trimmed := strings.TrimSpace(userMessage)
	if trimmed == "" {
		return nil, nil
	}
	query := trimmed
	if r := []rune(query); len(r) > DefaultProactiveRecallQueryChars {
		query = string(r[:DefaultProactiveRecallQueryChars])
	}
	return p.Recall(ctx, RecallParams{
		Query:        query,
		Task:         trimmed,
		K:            DefaultProactiveRecallK,
		Threshold:    DefaultProactiveRecallThreshold,
		BudgetTokens: DefaultProactiveRecallBudgetTokens,
		Shortlist:    DefaultRecallShortlist,
		Store:        store,
		Outdated: func(rec *Record) string {
			return p.SupersedeNote(rec.Origin.Ref)
		},
	})
}
