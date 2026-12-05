package main

// The chat-model-backed answerer: one decisions question becomes one
// OpenAI-compatible chat call against a local server (llama.cpp, vLLM,
// Ollama…), forced to a constrained answer from which the noul probability
// is extracted two ways:
//
//   - logprob mode — constrain the reply to "yes"/"no", read the first
//     position's top_logprobs, and softmax: p = sigmoid(lpYes − lpNo). This
//     is the honest probability; it is what makes a chat model an
//     acceptable noul stand-in.
//   - json mode — the model self-reports {"p": 0..100}. Less calibrated by
//     nature, so it exists for servers without usable logprobs, and the
//     README sends such deployments through late's -calibrate-compaction
//     before trusting thresholds.
//
// Choice questions pick one option; probabilities come from the option
// tokens' logprobs when the options appear in top_logprobs, and are
// omitted (nil — a shape late explicitly supports) when the forced option
// spans tokens and only its text is observable.
//
// Safety direction on unparseable answers: they FAIL the key (late omits
// it, which keeps the segment) — a confused reply must never read as
// "false" on a keep question.
//
// Degradation, mirroring the plan's constraint ladder: constrained-decoding
// fields (llama.cpp's top-level "grammar", the OpenAI "response_format") and
// the thinking-off pair (every scoring call wants a one-token verdict; a
// reasoning model would spend the whole token budget on its chain of
// thought and return empty content) are offered, and a server that rejects
// them with 400/422 is retried once without them — the refusal latches, so
// the probe costs one call per process, not per question. A server that
// answers but sends no logprobs at all degrades to a clamped verdict
// (yes→0.95 / no→0.05): coarse, labelled, never silently fabricated
// mid-scale.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// chatConfig configures the chat-backed answerer.
type chatConfig struct {
	// BaseURL is an OpenAI-compatible base (…/v1); calls hit <base>/chat/completions.
	BaseURL string
	// Model is the served model name.
	Model string
	// APIKey optionally sets Authorization: Bearer <key> on requests to chatURL
	// (scrubbed from any returned error text).
	APIKey string
	// JSON selects self-reported-confidence mode over logprob mode.
	JSON bool
	// BatchJSON packs an entire decisions request into one cache-aware
	// template-catalog JSON call when JSON mode is enabled.
	BatchJSON bool
	// HTTPClient is optional (tests inject their own).
	HTTPClient *http.Client
}

type chatAnswerer struct {
	cfg  chatConfig
	http *http.Client
	// noConstraints latches after a server rejects the structured-output
	// /grammar fields; every later call goes unconstrained.
	noConstraints atomic.Bool
}

const (
	chatAttemptTimeout = 20 * time.Second
	chatProbeTimeout   = 10 * time.Second
	chatBodyLimit      = 8 << 20
	// Degraded no-logprobs verdicts: coarse but honest.
	degradedYes, degradedNo = 0.95, 0.05
	// missingSideLogprob approximates "the other token had no mass" when
	// only one side appears in top_logprobs.
	missingSideLogprob = -40.0
	// topLogprobK sizes the first-position sweep for yes/no and options.
	topLogprobK = 20
)

func newChatAnswerer(cfg chatConfig) (*chatAnswerer, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		return nil, fmt.Errorf("--chat-url is required for chat modes")
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, fmt.Errorf("--chat-model is required for chat modes")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: chatAttemptTimeout}
	}
	return &chatAnswerer{
		cfg: chatConfig{
			BaseURL:   strings.TrimRight(cfg.BaseURL, "/"),
			Model:     cfg.Model,
			APIKey:    cfg.APIKey,
			JSON:      cfg.JSON,
			BatchJSON: cfg.BatchJSON,
		},
		http: client,
	}, nil
}

func (a *chatAnswerer) Answer(ctx context.Context, in AnswerInput) (AnswerResult, error) {
	switch in.Unit.Q.Type {
	case TypeNoul:
		return a.answerNoul(ctx, in)
	case TypeChoice:
		return a.answerChoice(ctx, in)
	default:
		return AnswerResult{}, fmt.Errorf("chat mode: unknown question type %q", in.Unit.Q.Type)
	}
}

// ProbeLogprobs is the startup feature probe (plan §6: logprobs support
// varies by server and version). One logprobs request with no grammar — the
// thinking-off pair still ships, since a thinking reply would answer nothing
// — and a server that answers without logprobs will run logprob mode's ladder
// down to the clamped 0.95/0.05 verdicts, which is worth saying out loud.
// Never fatal: the chat server may still be loading, and the per-key
// failure path classifies everything anyway.
func (a *chatAnswerer) ProbeLogprobs() {
	if a.cfg.JSON {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), chatProbeTimeout)
	defer cancel()
	res, err := a.call(ctx, "Reply with the single word yes.", 4, "", nil)
	switch {
	case err != nil:
		log.Printf("jev-gateway: logprobs probe failed (%v); continuing — failures classify per key", err)
	case res.firstTopLogprobs() == nil:
		log.Printf("jev-gateway: chat server sends NO logprobs — logprob mode will emit clamped 0.95/0.05 verdicts; consider --mode json")
	default:
		log.Printf("jev-gateway: chat server supports logprobs")
	}
}

// -- noul -------------------------------------------------------------------

func (a *chatAnswerer) answerNoul(ctx context.Context, in AnswerInput) (AnswerResult, error) {
	trueDesc, falseDesc, err := in.Unit.Q.NoulCriteria()
	if err != nil {
		return AnswerResult{}, err
	}
	prompt := noulPrompt(in.Task, in.Unit, trueDesc, falseDesc)

	if a.cfg.JSON {
		schema := json.RawMessage(`{"type":"object","properties":{"p":{"type":"integer","minimum":0,"maximum":100}},"required":["p"],"additionalProperties":false}`)
		res, err := a.call(ctx, prompt, 16, "", schema)
		if err != nil {
			return AnswerResult{}, err
		}
		p, ok := parseSelfReported(res.Content())
		if !ok {
			return AnswerResult{}, fmt.Errorf("json mode: no {\"p\":…} in %q", truncateForLog(res.Content(), 80))
		}
		return result(NoulAnswer{Type: TypeNoul, Noul: p}, res)
	}

	res, err := a.call(ctx, prompt, 4, `root: "[yY][eE][sS]" | "[nN][oO]";`, nil)
	if err != nil {
		return AnswerResult{}, err
	}
	top := res.firstTopLogprobs()
	content := strings.ToLower(strings.TrimSpace(res.Content()))
	if top == nil {
		// The server answers but sends no logprobs: the clamped verdict —
		// coarse, honest, and a loud hint to switch to --mode json.
		v := degradedNo
		switch content {
		case "yes":
			v = degradedYes
		case "no":
		default:
			return AnswerResult{}, fmt.Errorf("unparseable noul answer %q (keeping the item)", truncateForLog(content, 60))
		}
		return result(NoulAnswer{Type: TypeNoul, Noul: v}, res)
	}
	yesLP, yesOK := matchLogprobToken(top, "yes")
	noLP, noOK := matchLogprobToken(top, "no")
	switch {
	case yesOK && noOK:
		// plain softmax of the two token logprobs
	case content == "yes":
		if !yesOK {
			yesLP = res.emittedLogprob()
		}
		noLP = missingSideLogprob
	case content == "no":
		if !noOK {
			noLP = res.emittedLogprob()
		}
		yesLP = missingSideLogprob
	case yesOK:
		// The emitted word is unreadable but "yes" had real mass.
		noLP = missingSideLogprob
	case noOK:
		yesLP = missingSideLogprob
	default:
		// Nothing decodable: fail the key — late keeps the segment. A
		// confused reply must never read as "false" on a keep question.
		return AnswerResult{}, fmt.Errorf("unparseable noul answer %q (keeping the item)", truncateForLog(content, 60))
	}
	return result(NoulAnswer{Type: TypeNoul, Noul: round6(sigmoid(yesLP - noLP))}, res)
}

// sigmoid is the two-way softmax: p(yes) = 1/(1+e^-(lpYes-lpNo)).
func sigmoid(d float64) float64 { return 1 / (1 + math.Exp(-d)) }

// matchLogprobToken finds the strongest entry whose token text normalizes
// to want (case- and whitespace-insensitive: servers emit " yes", "Yes", …).
func matchLogprobToken(entries []logprobEntry, want string) (float64, bool) {
	best := math.Inf(-1)
	found := false
	for _, e := range entries {
		if strings.ToLower(strings.TrimSpace(e.Token)) == want && e.Logprob > best {
			best, found = e.Logprob, true
		}
	}
	return best, found
}

// -- choice -------------------------------------------------------------------

func (a *chatAnswerer) answerChoice(ctx context.Context, in AnswerInput) (AnswerResult, error) {
	opts, err := in.Unit.Q.ChoiceOptions()
	if err != nil {
		return AnswerResult{}, err
	}
	prompt := choicePrompt(in.Task, in.Unit, opts)

	if a.cfg.JSON {
		names := make([]string, 0, len(opts))
		for _, o := range opts {
			names = append(names, o.Name)
		}
		namesJSON, _ := json.Marshal(names)
		schema := json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string","enum":` + string(namesJSON) +
			`}},"required":["answer"],"additionalProperties":false}`)
		res, err := a.call(ctx, prompt, 16, "", schema)
		if err != nil {
			return AnswerResult{}, err
		}
		picked, ok := parseChoiceJSON(res.Content(), names)
		if !ok {
			return AnswerResult{}, fmt.Errorf("json mode: no listed option in %q", truncateForLog(res.Content(), 80))
		}
		return result(ChoiceAnswer{Type: TypeChoice, Choice: picked}, res)
	}

	literals := make([]string, 0, len(opts))
	for _, o := range opts {
		literals = append(literals, `"`+gbnfEscape(o.Name)+`"`)
	}
	res, err := a.call(ctx, prompt, 12, "root: "+strings.Join(literals, " | ")+";", nil)
	if err != nil {
		return AnswerResult{}, err
	}
	content := strings.TrimSpace(res.Content())

	// Probabilities from the first position when option names appear in
	// top_logprobs; nil (a shape late supports) when the forced option
	// spans tokens and only its text is observable.
	var probs map[string]float64
	top := res.firstTopLogprobs()
	total := 0.0
	for _, o := range opts {
		if lp, ok := matchLogprobToken(top, strings.ToLower(o.Name)); ok {
			if probs == nil {
				probs = map[string]float64{}
			}
			p := math.Exp(lp)
			probs[o.Name] = p
			total += p
		}
	}
	if len(probs) >= 2 && total > 0 {
		for k := range probs {
			probs[k] = round6(probs[k] / total)
		}
	} else if len(probs) == 1 {
		probs = nil // a lone option says nothing; omit rather than fake 1.0
	}

	// The pick itself: highest probability when available, else the emitted
	// text must name an option exactly (the grammar guarantees the full
	// string even when logprobs cannot resolve it).
	picked := ""
	bestP := math.Inf(-1)
	for name, p := range probs {
		if p > bestP {
			picked, bestP = name, p
		}
	}
	if picked == "" {
		for _, o := range opts {
			if strings.EqualFold(content, o.Name) {
				picked = o.Name
				break
			}
		}
	}
	if picked == "" {
		return AnswerResult{}, fmt.Errorf("choice answer %q matches no option (keeping the item)", truncateForLog(content, 60))
	}
	return result(ChoiceAnswer{Type: TypeChoice, Choice: picked, Probabilities: probs}, res)
}

func result(payload any, res *chatResponse) (AnswerResult, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return AnswerResult{}, err
	}
	return AnswerResult{Payload: b, PromptTokens: res.Usage.PromptTokens, CompletionTokens: res.Usage.CompletionTokens}, nil
}

// -- the chat call -------------------------------------------------------------

// chatMessage/chatRequest/chatResponse are the OpenAI-compatible subset.
// Grammar is the llama.cpp extension (top level); ResponseFormat is the
// OpenAI structured-output field; the answerer drops both (latched) when a
// server rejects them.
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model          string          `json:"model"`
	Messages       []chatMessage   `json:"messages"`
	Temperature    float64         `json:"temperature"`
	MaxTokens      int             `json:"max_tokens"`
	LogProbs       bool            `json:"logprobs,omitempty"`
	TopLogProbs    int             `json:"top_logprobs,omitempty"`
	Grammar        string          `json:"grammar,omitempty"`
	ResponseFormat json.RawMessage `json:"response_format,omitempty"`
	// The thinking-off pair: reasoning models spend the shim's few-token
	// budget entirely on the chain of thought and return empty content
	// (reasoning lands in reasoning_content), so every scoring call asks
	// the server to answer directly. Servers honor one idiom and ignore
	// the other, so both ship; a server that REJECTS them is stripped by
	// the same latch as grammar/response_format. (A server that silently
	// ignores them AND cannot be stopped from thinking — a
	// thinking-mandatory model — degrades per key: empty answers are
	// unparseable, the keys are omitted, late keeps the segment.)
	Thinking           json.RawMessage `json:"thinking,omitempty"`
	ChatTemplateKwargs json.RawMessage `json:"chat_template_kwargs,omitempty"`
}

// noThinking is the OpenAI-style thinking off-switch;
// noThinkingTemplate is the vLLM/SGLang chat-template spelling.
var (
	noThinking         = json.RawMessage(`{"type":"disabled"}`)
	noThinkingTemplate = json.RawMessage(`{"enable_thinking":false}`)
)

type logprobEntry struct {
	Token   string  `json:"token"`
	Logprob float64 `json:"logprob"`
}

// contentLogprob is one generated-token position: the emitted token plus,
// when the server provides them, its top_logprobs alternatives.
type contentLogprob struct {
	Token       string         `json:"token"`
	Logprob     float64        `json:"logprob"`
	TopLogprobs []logprobEntry `json:"top_logprobs"`
}

type chatChoice struct {
	Message  chatMessage `json:"message"`
	LogProbs *struct {
		Content []contentLogprob `json:"content"`
	} `json:"logprobs"`
}

type chatResponse struct {
	Choices []chatChoice `json:"choices"`
	Usage   struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

func (r *chatResponse) Content() string {
	if len(r.Choices) == 0 {
		return ""
	}
	return r.Choices[0].Message.Content
}

// firstTopLogprobs returns the alternatives at the first generated position,
// synthesized from the emitted token when the server reports no
// alternatives. Returns nil when there are no logprobs at all.
func (r *chatResponse) firstTopLogprobs() []logprobEntry {
	if len(r.Choices) == 0 || r.Choices[0].LogProbs == nil || len(r.Choices[0].LogProbs.Content) == 0 {
		return nil
	}
	first := r.Choices[0].LogProbs.Content[0]
	if len(first.TopLogprobs) > 0 {
		return first.TopLogprobs
	}
	return []logprobEntry{{Token: first.Token, Logprob: first.Logprob}}
}

// emittedLogprob is the emitted first token's logprob (the fallback when
// the side we wanted is absent from top_logprobs).
func (r *chatResponse) emittedLogprob() float64 {
	if len(r.Choices) == 0 || r.Choices[0].LogProbs == nil || len(r.Choices[0].LogProbs.Content) == 0 {
		return missingSideLogprob
	}
	return r.Choices[0].LogProbs.Content[0].Logprob
}

func (a *chatAnswerer) call(ctx context.Context, prompt string, maxTokens int, grammar string, format json.RawMessage) (*chatResponse, error) {
	return a.callMessages(ctx, []chatMessage{{Role: "user", Content: prompt}}, maxTokens, grammar, format)
}

func (a *chatAnswerer) callMessages(ctx context.Context, messages []chatMessage, maxTokens int, grammar string, format json.RawMessage) (*chatResponse, error) {
	constrained := !a.noConstraints.Load()
	if !constrained {
		grammar, format = "", nil
	}
	reqBody := chatRequest{
		Model:          a.cfg.Model,
		Messages:       messages,
		Temperature:    0,
		MaxTokens:      maxTokens,
		Grammar:        grammar,
		ResponseFormat: format,
	}
	if constrained {
		reqBody.Thinking = noThinking
		reqBody.ChatTemplateKwargs = noThinkingTemplate
	}
	if !a.cfg.JSON {
		reqBody.LogProbs = true
		reqBody.TopLogProbs = topLogprobK
	}
	outcome, err := a.post(ctx, reqBody)
	if err != nil {
		return nil, a.scrubError(err)
	}
	// Structured-constraint rejection: strip the constraint fields
	// (grammar, response_format, and the thinking-off pair) once (latched)
	// and retry — the prompt itself already demands the shape and a direct
	// answer.
	if (outcome.status == http.StatusBadRequest || outcome.status == http.StatusUnprocessableEntity) && constrained {
		a.noConstraints.Store(true)
		return a.callMessages(ctx, messages, maxTokens, "", nil)
	}
	if outcome.status >= 500 || outcome.status == http.StatusTooManyRequests {
		return nil, fmt.Errorf("chat server %d: %w", outcome.status, ErrUnavailable)
	}
	if outcome.status != http.StatusOK {
		return nil, fmt.Errorf("chat server %d: %s", outcome.status, a.scrubSecret(truncateForLog(string(outcome.body), 120)))
	}
	var cr chatResponse
	if err := json.Unmarshal(outcome.body, &cr); err != nil {
		return nil, fmt.Errorf("chat response decode: %w (body %s)", err, a.scrubSecret(truncateForLog(string(outcome.body), 120)))
	}
	if len(cr.Choices) == 0 {
		return nil, fmt.Errorf("chat response carried no choices")
	}
	return &cr, nil
}

func (a *chatAnswerer) scrubSecret(s string) string {
	if a.cfg.APIKey == "" {
		return s
	}
	return strings.ReplaceAll(s, a.cfg.APIKey, "[REDACTED]")
}

func (a *chatAnswerer) scrubError(err error) error {
	if err == nil || a.cfg.APIKey == "" {
		return err
	}
	msg := err.Error()
	clean := a.scrubSecret(msg)
	if clean == msg {
		return err
	}
	if errorsIsUnavailable(err) {
		return fmt.Errorf("%s: %w", clean, ErrUnavailable)
	}
	return fmt.Errorf("%s", clean)
}

func errorsIsUnavailable(err error) bool {
	return err != nil && strings.Contains(err.Error(), ErrUnavailable.Error())
}

func (a *chatAnswerer) post(ctx context.Context, body chatRequest) (callOutcome, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return callOutcome{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.BaseURL+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return callOutcome{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if a.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.APIKey)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		// Cancellation/deadline propagates as-is (per-key omission); any
		// other transport failure is availability-class.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return callOutcome{}, ctxErr
		}
		return callOutcome{}, fmt.Errorf("chat request: %v: %w", err, ErrUnavailable)
	}
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, chatBodyLimit))
	if err != nil {
		return callOutcome{}, fmt.Errorf("reading chat response: %v: %w", err, ErrUnavailable)
	}
	return callOutcome{status: resp.StatusCode, body: bodyBytes}, nil
}

// callOutcome is one raw HTTP exchange.
type callOutcome struct {
	status int
	body   []byte
}

// -- prompts and parsers ---------------------------------------------------------

// noulPrompt keeps the question's instruction and criterion wording
// VERBATIM (the port's central discipline); the yes/no framing maps the
// noul true/false onto a single-token answer. The task+item prefix is
// byte-stable across an item's five profiled dimensions so a prefix-caching
// server reuses the prefill.
func noulPrompt(task string, u Unit, trueDesc, falseDesc string) string {
	var b strings.Builder
	b.WriteString("Judge the question about the item. Answer with exactly one word: yes or no.\n\nTask:\n")
	b.WriteString(task)
	b.WriteString("\n\nItem (")
	b.WriteString(u.Item.Ref)
	b.WriteString("):\n")
	b.WriteString(u.Item.Text)
	b.WriteString("\n\nQuestion: ")
	b.WriteString(u.Q.Instructions)
	b.WriteString("\n\"yes\" means: ")
	b.WriteString(trueDesc)
	b.WriteString("\n\"no\" means: ")
	b.WriteString(falseDesc)
	b.WriteString("\n\nAnswer:")
	return b.String()
}

func choicePrompt(task string, u Unit, opts []Option) string {
	var b strings.Builder
	b.WriteString("Pick exactly one option for the question about the item. Answer with only the option name.\n\nTask:\n")
	b.WriteString(task)
	b.WriteString("\n\nItem (")
	b.WriteString(u.Item.Ref)
	b.WriteString("):\n")
	b.WriteString(u.Item.Text)
	b.WriteString("\n\nQuestion: ")
	b.WriteString(u.Q.Instructions)
	b.WriteString("\nOptions:\n")
	for _, o := range opts {
		b.WriteString("- ")
		b.WriteString(o.Name)
		if o.Criterion != "" {
			b.WriteString(": ")
			b.WriteString(o.Criterion)
		}
		b.WriteString("\n")
	}
	b.WriteString("\nAnswer:")
	return b.String()
}

var selfReportedRe = regexp.MustCompile(`"?p"?\s*[:=]\s*(\d{1,3})`)

// parseSelfReported extracts p ∈ [0,100] → [0,1], tolerating prose around
// the JSON (servers that ignore response_format).
func parseSelfReported(s string) (float64, bool) {
	m := selfReportedRe.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	n = min(max(n, 0), 100)
	return float64(n) / 100, true
}

// parseChoiceJSON reads {"answer": "<option>"} (or bare prose), requiring
// the pick to be one of the offered options.
func parseChoiceJSON(s string, names []string) (string, bool) {
	var v struct {
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(s)), &v); err == nil {
		for _, n := range names {
			if v.Answer == n {
				return n, true
			}
		}
	}
	for _, n := range names {
		if strings.Contains(s, n) {
			return n, true
		}
	}
	return "", false
}

// gbnfEscape quotes a literal for the GBNF grammar llama.cpp expects.
func gbnfEscape(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`)
	return r.Replace(s)
}

func round6(f float64) float64 { return math.Round(f*1e6) / 1e6 }

// -- batch JSON (cache-aware template-catalog layout) -------------------------

var _ BatchAnswerer = (*chatAnswerer)(nil)

func (a *chatAnswerer) SupportsBatch() bool {
	return a.cfg.JSON && a.cfg.BatchJSON
}

type templateSpec struct {
	sig          string
	qType        string
	instructions string
	trueDesc     string
	falseDesc    string
	options      []Option
}

func buildBatchPrompts(task string, units []Unit) (sysPrompt, userPrompt string, unitErrs []error) {
	unitErrs = make([]error, len(units))

	specBySig := map[string]templateSpec{}
	sigs := make([]string, 0)
	unitSig := make([]string, len(units))

	for i, u := range units {
		// Strip DecisionClient's per-item scoping prefix so identical questions
		// across multiple items deduplicate onto one shared template T<n>.
		instructions := strings.TrimPrefix(u.Q.Instructions, "Considering item "+u.Item.Ref+" only: ")
		switch u.Q.Type {
		case TypeNoul:
			tDesc, fDesc, err := u.Q.NoulCriteria()
			if err != nil {
				unitErrs[i] = err
				continue
			}
			sig := TypeNoul + "\x00" + instructions + "\x00" + tDesc + "\x00" + fDesc
			if _, ok := specBySig[sig]; !ok {
				specBySig[sig] = templateSpec{
					sig:          sig,
					qType:        TypeNoul,
					instructions: instructions,
					trueDesc:     tDesc,
					falseDesc:    fDesc,
				}
				sigs = append(sigs, sig)
			}
			unitSig[i] = sig
		case TypeChoice:
			opts, err := u.Q.ChoiceOptions()
			if err != nil {
				unitErrs[i] = err
				continue
			}
			var optSig strings.Builder
			for _, o := range opts {
				optSig.WriteString(o.Name)
				optSig.WriteByte('\x01')
				optSig.WriteString(o.Criterion)
				optSig.WriteByte('\x02')
			}
			sig := TypeChoice + "\x00" + instructions + "\x00" + optSig.String()
			if _, ok := specBySig[sig]; !ok {
				specBySig[sig] = templateSpec{
					sig:          sig,
					qType:        TypeChoice,
					instructions: instructions,
					options:      opts,
				}
				sigs = append(sigs, sig)
			}
			unitSig[i] = sig
		default:
			unitErrs[i] = fmt.Errorf("batch json mode: unknown question type %q", u.Q.Type)
		}
	}

	sort.Strings(sigs)
	tidBySig := make(map[string]string, len(sigs))
	var sbSys strings.Builder
	sbSys.WriteString("You answer batched judgment questions about items in a task.\n")
	sbSys.WriteString("Reply with ONLY a single JSON object mapping each question key to its verdict:\n")
	sbSys.WriteString(`- For noul templates: {"p": <integer 0..100 probability of true>}` + "\n")
	sbSys.WriteString(`- For choice templates: {"answer": "<exact option name>"}` + "\n\nTEMPLATES:\n")
	for idx, sig := range sigs {
		tid := fmt.Sprintf("T%d", idx+1)
		tidBySig[sig] = tid
		sp := specBySig[sig]
		sbSys.WriteString(fmt.Sprintf("%s [%s]: %s\n", tid, sp.qType, sp.instructions))
		if sp.qType == TypeNoul {
			sbSys.WriteString(fmt.Sprintf("  \"true\" means: %s\n", sp.trueDesc))
			sbSys.WriteString(fmt.Sprintf("  \"false\" means: %s\n", sp.falseDesc))
		} else {
			sbSys.WriteString("  Options:\n")
			for _, o := range sp.options {
				if o.Criterion != "" {
					sbSys.WriteString(fmt.Sprintf("  - %s: %s\n", o.Name, o.Criterion))
				} else {
					sbSys.WriteString(fmt.Sprintf("  - %s\n", o.Name))
				}
			}
		}
	}

	itemTextByRef := map[string]string{}
	var refs []string
	type qLine struct {
		key string
		tid string
		ref string
	}
	var qLines []qLine
	for i, u := range units {
		if unitErrs[i] != nil {
			continue
		}
		if _, ok := itemTextByRef[u.Item.Ref]; !ok {
			itemTextByRef[u.Item.Ref] = u.Item.Text
			refs = append(refs, u.Item.Ref)
		}
		qLines = append(qLines, qLine{key: u.Key, tid: tidBySig[unitSig[i]], ref: u.Item.Ref})
	}
	sort.Strings(refs)
	sort.Slice(qLines, func(i, j int) bool { return qLines[i].key < qLines[j].key })

	var sbUser strings.Builder
	sbUser.WriteString("TASK:\n")
	sbUser.WriteString(task)
	sbUser.WriteString("\n\nITEMS:\n")
	for _, ref := range refs {
		sbUser.WriteString(fmt.Sprintf("--- item %s ---\n%s\n", ref, itemTextByRef[ref]))
	}
	sbUser.WriteString("\nQUESTIONS:\n")
	for _, ql := range qLines {
		sbUser.WriteString(fmt.Sprintf("%q: %s on item %s\n", ql.key, ql.tid, ql.ref))
	}
	return sbSys.String(), sbUser.String(), unitErrs
}

func stripJSONCodeFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	if nl := strings.IndexByte(trimmed, '\n'); nl >= 0 {
		trimmed = trimmed[nl+1:]
	} else {
		return trimmed
	}
	if end := strings.LastIndex(trimmed, "```"); end >= 0 {
		trimmed = trimmed[:end]
	}
	return strings.TrimSpace(trimmed)
}

func parseBatchJSONObject(content string) (map[string]json.RawMessage, error) {
	cleaned := stripJSONCodeFence(content)
	var out map[string]json.RawMessage
	if err := json.Unmarshal([]byte(cleaned), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (a *chatAnswerer) AnswerBatch(ctx context.Context, task string, units []Unit) ([]AnswerResult, []error) {
	outs := make([]AnswerResult, len(units))
	sysPrompt, userPrompt, errs := buildBatchPrompts(task, units)

	validCount := 0
	for _, e := range errs {
		if e == nil {
			validCount++
		}
	}
	if validCount == 0 {
		return outs, errs
	}

	maxTokens := validCount * 28
	if maxTokens < 256 {
		maxTokens = 256
	}
	if maxTokens > 4096 {
		maxTokens = 4096
	}

	msgs := []chatMessage{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: userPrompt},
	}
	jsonObjFormat := json.RawMessage(`{"type":"json_object"}`)

	res, err := a.callMessages(ctx, msgs, maxTokens, "", jsonObjFormat)
	if err != nil {
		for i := range units {
			if errs[i] == nil {
				errs[i] = err
			}
		}
		return outs, errs
	}

	verdicts, parseErr := parseBatchJSONObject(res.Content())
	if parseErr != nil && !a.noConstraints.Load() {
		// Retry once without response_format in case JSON mode mangled output
		// (mirroring upstream LLMJudgeClient).
		if retryRes, retryErr := a.callMessages(ctx, msgs, maxTokens, "", nil); retryErr == nil {
			if v2, err2 := parseBatchJSONObject(retryRes.Content()); err2 == nil {
				verdicts = v2
				parseErr = nil
				res = retryRes
			}
		}
	}
	if parseErr != nil {
		for i := range units {
			if errs[i] == nil {
				errs[i] = fmt.Errorf("batch json decode: %w", parseErr)
			}
		}
		return outs, errs
	}

	usageAttached := false
	for i, u := range units {
		if errs[i] != nil {
			continue
		}
		raw, ok := verdicts[u.Key]
		if !ok {
			errs[i] = fmt.Errorf("batch json missing key %q", u.Key)
			continue
		}
		var payload []byte
		switch u.Q.Type {
		case TypeNoul:
			var pVal *float64
			var obj struct {
				P *float64 `json:"p"`
			}
			if err := json.Unmarshal(raw, &obj); err == nil && obj.P != nil {
				pVal = obj.P
			} else {
				var bare float64
				if err := json.Unmarshal(raw, &bare); err == nil {
					pVal = &bare
				}
			}
			if pVal == nil {
				errs[i] = fmt.Errorf("batch json: no numeric p for key %q", u.Key)
				continue
			}
			pct := *pVal
			if pct < 0 {
				pct = 0
			} else if pct > 100 {
				pct = 100
			}
			b, mErr := json.Marshal(NoulAnswer{Type: TypeNoul, Noul: pct / 100.0})
			if mErr != nil {
				errs[i] = mErr
				continue
			}
			payload = b
		case TypeChoice:
			opts, _ := u.Q.ChoiceOptions()
			var picked string
			var obj struct {
				Answer string `json:"answer"`
			}
			if err := json.Unmarshal(raw, &obj); err == nil && obj.Answer != "" {
				picked = obj.Answer
			} else {
				var bare string
				if err := json.Unmarshal(raw, &bare); err == nil {
					picked = bare
				}
			}
			matched := ""
			for _, o := range opts {
				if picked == o.Name {
					matched = o.Name
					break
				}
			}
			if matched == "" {
				for _, o := range opts {
					if strings.EqualFold(picked, o.Name) {
						matched = o.Name
						break
					}
				}
			}
			if matched == "" {
				errs[i] = fmt.Errorf("batch json: choice %q matches no option for key %q", picked, u.Key)
				continue
			}
			b, mErr := json.Marshal(ChoiceAnswer{Type: TypeChoice, Choice: matched})
			if mErr != nil {
				errs[i] = mErr
				continue
			}
			payload = b
		}
		ar := AnswerResult{Payload: payload}
		if !usageAttached {
			ar.PromptTokens = res.Usage.PromptTokens
			ar.CompletionTokens = res.Usage.CompletionTokens
			usageAttached = true
		}
		outs[i] = ar
	}
	return outs, errs
}
