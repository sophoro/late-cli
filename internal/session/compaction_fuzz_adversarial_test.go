package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"late/internal/client"
	"late/internal/compaction"
	"late/internal/tool"
)

type advFuzzHarness struct {
	sess       *Session
	store      *CompactStore
	scorerMode byte
	pendingIDs []string
	nextCallID int
}

func newAdvFuzzHarness(t *testing.T) *advFuzzHarness {
	t.Helper()
	return &advFuzzHarness{
		sess:  New(nil, "", nil, "You are a helpful coding assistant.", false),
		store: NewCompactStore(),
	}
}

func advFuzzString(arg byte, allowInvalidUTF8 bool) string {
	switch arg % 6 {
	case 0:
		return "short ascii message"
	case 1:
		return strings.Repeat("alpha paragraph with details about functions and tests. ", 25)
	case 2:
		return strings.Repeat("日本語テスト🚀🔥", 80)
	case 3:
		return `{"status":"ok","items":[1,2,3],"nested":{"a":"` + strings.Repeat("x", 1500) + `"}}`
	case 4:
		if allowInvalidUTF8 {
			return "prefix\xff\xfe\xfd" + strings.Repeat("valid ", 220) + "\x80\x81suffix"
		}
		return strings.Repeat("log line ERROR timeout at worker.go:42\n", 40)
	default:
		return strings.Repeat("goroutine 1 [running]:\nmain.go:10 +0x20\n", 35)
	}
}

func advFuzzBudget(arg byte) int {
	switch arg % 6 {
	case 0:
		return 0
	case 1:
		return 1
	case 2:
		return 64
	case 3:
		return 512
	case 4:
		return 4096
	default:
		return 32768
	}
}

func (h *advFuzzHarness) scorer() HistoryScorer {
	mode := h.scorerMode % 5
	return advFuncScorer{fn: func(_ context.Context, _ string, items map[string]compaction.Item) (map[string]float64, error) {
		out := make(map[string]float64, len(items))
		i := 0
		for id := range items {
			switch mode {
			case 0:
				out[id] = 0.05
			case 1:
				out[id] = 0.95
			case 2:
				if i%2 == 0 {
					out[id] = 0.1
				} else {
					out[id] = 0.9
				}
			case 3:
				if i == 0 {
					return map[string]float64{id: 0.1}, fmt.Errorf("partial error")
				}
			default:
				return nil, fmt.Errorf("scorer unavailable")
			}
			i++
		}
		if mode == 3 {
			return out, fmt.Errorf("fail-open scorer warning")
		}
		return out, nil
	}}
}

func (h *advFuzzHarness) deepCloneHistory() []client.ChatMessage {
	out := make([]client.ChatMessage, len(h.sess.History))
	for i, m := range h.sess.History {
		c := m
		if len(m.ToolCalls) > 0 {
			c.ToolCalls = append([]client.ToolCall(nil), m.ToolCalls...)
		}
		if len(m.Content.Parts) > 0 {
			c.Content.Parts = append([]client.ContentPart(nil), m.Content.Parts...)
		}
		out[i] = c
	}
	return out
}

func (h *advFuzzHarness) serializedPayload() []byte {
	msgs := make([]client.ChatMessage, 0, len(h.sess.History)+1)
	if h.sess.systemPrompt != "" {
		msgs = append(msgs, client.ChatMessage{Role: "system", Content: client.TextContent(h.sess.systemPrompt)})
	}
	msgs = append(msgs, SanitizeForRequest(h.sess.History)...)
	b, _ := json.Marshal(msgs)
	return b
}

func advFuzzAssertNoAliasing(t *testing.T, preSnap, cur []client.ChatMessage) {
	t.Helper()
	if len(preSnap) == 0 || len(cur) == 0 {
		return
	}
	if &preSnap[0] == &cur[0] {
		t.Fatalf("INV-GO-03 violated: snapshot shares backing array with s.History")
	}
}

func advFuzzAssertProtocolInvariants(t *testing.T, sysPrompt string, history []client.ChatMessage, payload []byte) {
	t.Helper()
	if !utf8.Valid(payload) {
		t.Fatalf("INV-LLM-04 violated: serialized payload contains invalid UTF-8")
	}
	var decoded []client.ChatMessage
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("INV-LLM-04 violated: serialized payload is invalid JSON: %v", err)
	}
	if sysPrompt != "" {
		if len(decoded) == 0 || decoded[0].Role != "system" || decoded[0].Content.String() != sysPrompt {
			t.Fatalf("INV-LLM-03 violated: system prompt missing or altered at index 0")
		}
	}
	for i := 1; i < len(decoded); i++ {
		if decoded[i].Role == "system" {
			t.Fatalf("INV-LLM-01/03 violated: unexpected system role at index %d", i)
		}
		if decoded[i-1].Role == "user" && decoded[i].Role == "user" {
			t.Fatalf("INV-LLM-01 violated: consecutive user messages at indices %d and %d", i-1, i)
		}
	}

	// INV-LLM-02: strict 1:1 tool_use <-> tool_result bijection.
	pending := make(map[string]bool)
	for i, m := range decoded {
		switch m.Role {
		case "assistant":
			if len(pending) > 0 {
				t.Fatalf("INV-LLM-02 violated: unclosed tool_calls before assistant at index %d", i)
			}
			for _, tc := range m.ToolCalls {
				if tc.ID == "" {
					t.Fatalf("INV-LLM-02 violated: empty ToolCall ID at index %d", i)
				}
				pending[tc.ID] = true
			}
		case "tool":
			if !pending[m.ToolCallID] {
				t.Fatalf("INV-LLM-02 violated: orphaned tool result %q at index %d", m.ToolCallID, i)
			}
			delete(pending, m.ToolCallID)
		default:
			if len(pending) > 0 {
				t.Fatalf("INV-LLM-02 violated: unclosed tool_calls before %q at index %d", m.Role, i)
			}
		}
	}
	if len(pending) > 0 {
		t.Fatalf("INV-LLM-02 violated: trailing unclosed tool_calls: %v", pending)
	}
	_ = history
}

func FuzzCompactionProtocolInvariants(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 5, 0, 2, 5, 6})
	f.Add([]byte{0, 2, 2, 2, 5, 3, 3, 3, 6})
	f.Add([]byte{5, 6, 5})
	f.Add([]byte{0, 2, 6, 3, 7, 5, 0, 1, 6})

	f.Fuzz(func(t *testing.T, tape []byte) {
		h := newAdvFuzzHarness(t)
		for i := 0; i < len(tape); i++ {
			op := tape[i] % 8
			arg := byte(0)
			if i+1 < len(tape) {
				arg = tape[i+1]
			}
			switch op {
			case 0:
				_ = h.sess.AddUserMessage(advFuzzString(arg, arg%7 == 0))
			case 1:
				_ = h.sess.AddAssistantMessage(advFuzzString(arg, false), "reasoning "+advFuzzString(arg, false))
			case 2:
				k := int(arg%5) + 1
				calls := make([]client.ToolCall, 0, k)
				for j := 0; j < k; j++ {
					h.nextCallID++
					id := fmt.Sprintf("call_%d", h.nextCallID)
					name := "dump"
					args := `{"path":"."}`
					if j%3 == 1 {
						name = "write_file"
						args = fmt.Sprintf(`{"path":"f.txt","content":%q}`, strings.Repeat("data", 400))
					} else if j%3 == 2 {
						name = tool.ExpandToolName
					}
					calls = append(calls, client.ToolCall{
						Index: j, ID: id, Type: "function",
						Function: client.FunctionCall{Name: name, Arguments: args},
					})
					h.pendingIDs = append(h.pendingIDs, id)
				}
				_ = h.sess.AddAssistantMessageWithTools(advFuzzString(arg, false), "thinking", calls)
			case 3:
				if len(h.pendingIDs) > 0 {
					for _, id := range h.pendingIDs {
						_ = h.sess.AddToolResultMessage(id, advFuzzString(arg, arg%5 == 0))
					}
					h.pendingIDs = nil
				}
			case 4:
				if arg%2 == 0 && len(h.sess.History) > 0 {
					h.sess.SetCompactionHighWater(int(arg) % (len(h.sess.History) + 1))
				}
			case 5:
				pre := h.deepCloneHistory()
				gate := compaction.DefaultGateConfig()
				_, _ = h.sess.CompactContext(context.Background(), h.scorer(), h.store, CompactionOptions{
					FrozenPercent:     int(arg%100) + 1,
					Gate:              &gate,
					StripOldReasoning: arg%2 == 0,
					ElideOldWriteArgs: arg%3 == 0,
					BypassTripwire:    arg%4 == 0,
				})
				advFuzzAssertNoAliasing(t, pre, h.sess.History)
				advFuzzAssertProtocolInvariants(t, h.sess.systemPrompt, h.sess.History, h.serializedPayload())
			case 6:
				pre := h.deepCloneHistory()
				_, _ = h.sess.EvictOldestTurns(h.store, advFuzzBudget(arg))
				advFuzzAssertNoAliasing(t, pre, h.sess.History)
				advFuzzAssertProtocolInvariants(t, h.sess.systemPrompt, h.sess.History, h.serializedPayload())
			case 7:
				h.scorerMode = arg
			}
		}
	})
}
