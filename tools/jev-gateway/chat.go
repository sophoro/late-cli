package main

// chat.go — the chat-model-backed answerers. Phase G1 ships only the
// wiring surface; the logprob and json implementations land in the very
// next phase (G2), so the modes fail loudly rather than silently.

// chatConfig configures the chat-backed answerer.
type chatConfig struct {
	// BaseURL is an OpenAI-compatible base (…/v1).
	BaseURL string
	// Model is the served model name.
	Model string
	// JSON selects self-reported-confidence mode over logprob mode.
	JSON bool
}

func newChatAnswerer(cfg chatConfig) (Answerer, error) {
	return nil, errChatModesPending
}

var errChatModesPending = &chatPendingError{}

type chatPendingError struct{}

func (e *chatPendingError) Error() string {
	return "chat-backed modes (logprob, json) arrive with the next phase; use --mode static for now"
}
