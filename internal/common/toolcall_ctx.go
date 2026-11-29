package common

import "context"

// Tool-call id context plumbing: the executor tags the context of a tool
// call's compaction with the call id, and the compaction record writers
// attribute their records to it (the supersession index keys relations by
// call id, and expand looks its staleness note up by it). Lives in common
// so the executor and the compaction package share the key without one
// importing the other.

type toolCallIDKey struct{}

// WithToolCallID returns ctx carrying the tool-call id whose result is
// being produced; an empty id leaves ctx unchanged.
func WithToolCallID(ctx context.Context, callID string) context.Context {
	if callID == "" {
		return ctx
	}
	return context.WithValue(ctx, toolCallIDKey{}, callID)
}

// ToolCallIDFromContext reads the tool-call id WithToolCallID stored (""
// when absent).
func ToolCallIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	s, _ := ctx.Value(toolCallIDKey{}).(string)
	return s
}
