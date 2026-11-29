package main

// Wire types for the System One decisions protocol — the request/answer
// shapes late's DecisionClient (late/internal/compaction/client.go) puts on
// the wire, pinned byte-for-byte by testdata/request_score.json and
// testdata/request_profile.json (generated from late's own client, see
// README.md). The shim is a standalone module and cannot import late, so
// these mirror its structs; the golden fixtures are the compatibility lock.

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Request is one decisions call: the model id, the shared state (task
// digest + the batch's items, in request order), and the questions keyed by
// item ref — or, for profiled batches, "<ref>:<dimension>".
type Request struct {
	Model     string              `json:"model"`
	State     State               `json:"state"`
	Questions map[string]Question `json:"questions"`
}

// State is the batch-shared context: the task text and the scored items.
// items is an ARRAY of {ref, text} pairs, never a map (a pinned property of
// the protocol).
type State struct {
	Task  string `json:"task"`
	Items []Item `json:"items"`
}

// Item is one scored entry: its ref (the question/answer key prefix) and
// the text being judged.
type Item struct {
	Ref  string `json:"ref"`
	Text string `json:"text"`
}

// Question is one asked question. Criteria is type-dependent: the noul
// encoding is {"true": …, "false": …}, the choice encoding is a map of
// option name → criterion description.
type Question struct {
	Type         string          `json:"type"`
	Instructions string          `json:"instructions"`
	Criteria     json.RawMessage `json:"criteria"`
}

// Noul criteria keys.
const (
	TypeNoul   = "noul"
	TypeChoice = "choice"
)

// NoulCriteria decodes a noul question's true/false criterion descriptions.
func (q Question) NoulCriteria() (trueDesc, falseDesc string, err error) {
	var c struct {
		True  string `json:"true"`
		False string `json:"false"`
	}
	if err := json.Unmarshal(q.Criteria, &c); err != nil {
		return "", "", fmt.Errorf("noul criteria: %w", err)
	}
	if c.True == "" || c.False == "" {
		return "", "", fmt.Errorf("noul criteria missing true or false")
	}
	return c.True, c.False, nil
}

// Option is one choice-question option with its criterion description.
type Option struct {
	Name      string
	Criterion string
}

// ChoiceOptions decodes a choice question's options, sorted by name so the
// prompt layout is deterministic (the wire carries a JSON object; late's
// own encoder emits sorted keys, but the shim must not depend on that).
func (q Question) ChoiceOptions() ([]Option, error) {
	var m map[string]string
	if err := json.Unmarshal(q.Criteria, &m); err != nil {
		return nil, fmt.Errorf("choice criteria: %w", err)
	}
	if len(m) == 0 {
		return nil, fmt.Errorf("choice criteria with no options")
	}
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Option, 0, len(names))
	for _, name := range names {
		out = append(out, Option{Name: name, Criterion: m[name]})
	}
	return out, nil
}

// NoulAnswer is {"type":"noul","noul":<float>} — a probability in [0,1].
type NoulAnswer struct {
	Type string  `json:"type"`
	Noul float64 `json:"noul"`
}

// ChoiceAnswer is {"type":"choice","choice":<option>,"probabilities":{…}};
// probabilities is optional (late tolerates its absence, profile_client.go
// parseChoiceAnswer).
type ChoiceAnswer struct {
	Type          string             `json:"type"`
	Choice        string             `json:"choice"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
}

// Usage is the billed-token envelope late tallies (its P6 accounting).
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

// Response is the 200 body: answers keyed exactly like the request's
// questions (a key with no entry is late's per-item failure path), plus
// usage.
type Response struct {
	Answers map[string]json.RawMessage `json:"answers"`
	Usage   Usage                      `json:"usage"`
}

// Unit is one (question, item) pair to answer — the request's question key,
// the resolved item, and the dimension suffix ("" for plain keep questions).
type Unit struct {
	Key  string
	Dim  string
	Item Item
	Q    Question
}

// ResolveUnits validates a decoded request and pairs every question with
// its state item. Refs themselves contain ':' (content ids like "s:ab12cd"
// and "o:ab12cd34"), so a key "<ref>:<dim>" is matched by the LONGEST item
// ref that is a prefix of the key; an exact ref match is the plain
// (score-batch) form. Every question must resolve, types must be noul or
// choice, and neither questions nor items may be empty — anything else is
// a malformed call (HTTP 400 territory), not a per-key failure.
func ResolveUnits(req *Request) ([]Unit, error) {
	if len(req.Questions) == 0 {
		return nil, fmt.Errorf("request asks no questions")
	}
	if len(req.State.Items) == 0 {
		return nil, fmt.Errorf("request carries no state items")
	}
	byRef := make(map[string]*Item, len(req.State.Items))
	for i := range req.State.Items {
		it := &req.State.Items[i]
		if it.Ref == "" {
			return nil, fmt.Errorf("state item %d has an empty ref", i)
		}
		byRef[it.Ref] = it
	}
	keys := make([]string, 0, len(req.Questions))
	for k := range req.Questions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	units := make([]Unit, 0, len(keys))
	for _, key := range keys {
		q := req.Questions[key]
		if q.Type != TypeNoul && q.Type != TypeChoice {
			return nil, fmt.Errorf("question %q has unknown type %q", key, q.Type)
		}
		item, dim := longestItemMatch(key, byRef)
		if item == nil {
			return nil, fmt.Errorf("question %q matches no state item", key)
		}
		units = append(units, Unit{Key: key, Dim: dim, Item: *item, Q: q})
	}
	return units, nil
}

// longestItemMatch finds the longest item ref that is the key itself or a
// "key-so-far" prefix (so "o:cafe:keep" resolves to ref "o:cafe" — and a
// hypothetical nested ref "o:cafe:keep" itself wins over the shorter
// prefix). Returns nil when nothing matches.
func longestItemMatch(key string, byRef map[string]*Item) (*Item, string) {
	var best *Item
	bestLen := -1
	for ref := range byRef {
		if key == ref {
			return byRef[ref], ""
		}
		if strings.HasPrefix(key, ref+":") && len(ref) > bestLen {
			best, bestLen = byRef[ref], len(ref)
		}
	}
	if best == nil {
		return nil, ""
	}
	return best, key[bestLen+1:]
}
