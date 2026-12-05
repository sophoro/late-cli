package main

// The Answerer interface is the seam between the HTTP plumbing and the
// model: one question about one item in, one answer (or a classified error)
// out. The chat-backed modes (logprob, json) implement it in chat.go; the
// static mode provides a model-free path that makes the whole wiring — and
// late's -check-compaction through the gateway — testable with no model at
// all.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// ErrUnavailable marks transport-class failures (chat server down, refused,
// timed out mid-call). The request handler counts them: when NOTHING was
// answered and at least one unit failed this way, the shim replies 503 so
// late retries the batch — while partial success stays a 200 with the
// answered keys (late's per-item keep-open covers the rest).
var ErrUnavailable = errors.New("chat backend unavailable")

// AnswerResult is one answered unit. Payload is the marshaled NoulAnswer or
// ChoiceAnswer; the token counts feed the response's usage envelope.
type AnswerResult struct {
	Payload          json.RawMessage
	PromptTokens     int
	CompletionTokens int
}

// AnswerInput is one unit plus the batch-shared task text.
type AnswerInput struct {
	Task string
	Unit Unit
}

// Answerer answers one unit. Errors other than ErrUnavailable are
// per-key failures (the key is simply omitted from the answers map).
type Answerer interface {
	Answer(ctx context.Context, in AnswerInput) (AnswerResult, error)
}

// BatchAnswerer optionally answers multiple units in a single chat call (used
// by --mode json --batch-json with a cached template-catalog system prompt).
type BatchAnswerer interface {
	SupportsBatch() bool
	AnswerBatch(ctx context.Context, task string, units []Unit) ([]AnswerResult, []error)
}

// StaticAnswerer is the model-free mode: every noul question answers 0.5
// and every choice question picks the alphabetically-first option. 0.5 is
// deliberately mid-scale — above late's 0.35 elision default (so ordinary
// enabled-mode runs keep everything) yet below the preflight's pinned
// 1.0 threshold (so -check-compaction passes through the gateway with no
// model). Probabilities are omitted (nil): nothing here measures anything,
// exactly like the scripted scorer, and the nil-probs path is one late
// explicitly supports.
type StaticAnswerer struct{}

func (StaticAnswerer) Answer(_ context.Context, in AnswerInput) (AnswerResult, error) {
	switch in.Unit.Q.Type {
	case TypeNoul:
		if _, _, err := in.Unit.Q.NoulCriteria(); err != nil {
			return AnswerResult{}, err
		}
		b, err := json.Marshal(NoulAnswer{Type: TypeNoul, Noul: 0.5})
		return AnswerResult{Payload: b}, err
	case TypeChoice:
		opts, err := in.Unit.Q.ChoiceOptions()
		if err != nil {
			return AnswerResult{}, err
		}
		b, err := json.Marshal(ChoiceAnswer{Type: TypeChoice, Choice: opts[0].Name})
		return AnswerResult{Payload: b}, err
	default:
		return AnswerResult{}, fmt.Errorf("static mode: unknown question type %q", in.Unit.Q.Type)
	}
}
