package compaction

// Supersession, part 1 — footprints (reference jevctx/supersede.py): what
// one tool call VIEWED, WROTE, RAN or SEARCHED, derived from the call's
// tool and arguments, never from its output text. Part 2 (the index) turns
// footprints into superseded/stale relations between call ids.

import (
	"encoding/json"
	"fmt"
	"math"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"late/internal/common"
)

// Footprint kinds — what one tool call did.
const (
	FootprintView   = "view"
	FootprintWrite  = "write"
	FootprintRun    = "run"
	FootprintSearch = "search"
)

// AnyFile is the write footprint meaning "the write could have changed
// anything" (git stash, patch, git reset …).
const AnyFile = "*"

// wholeFile is the reference's float infinity: a span reaching it covers
// the rest of the file.
var wholeFile = math.Inf(1)

// Footprint is one fact a tool call printed: a view of a file (with its
// 1-based inclusive line span), a write to a file, a run of a normalised
// command, or a search call.
type Footprint struct {
	Kind string
	// Key is the file (view, write), "workdir$ normalised command" (run)
	// or "tool{canonical args}" (search).
	Key string
	// Span is the viewed line range (view only); nil for the other kinds.
	Span *[2]float64
}

// Tool-name classes: the reference's sets PLUS late's registry names
// (read_file and write_file already match; target_edit, search_content
// and find_files are late additions).
var (
	viewTools  = map[string]bool{"read": true, "view": true, "cat": true, "read_file": true, "view_file": true}
	writeTools = map[string]bool{"edit": true, "write": true, "multiedit": true, "patch": true, "apply_patch": true,
		"str_replace": true, "edit_file": true, "write_file": true, "target_edit": true}
	searchTools = map[string]bool{"grep": true, "glob": true, "list": true, "ls": true, "find": true, "search": true,
		"search_content": true, "find_files": true}
	runTools = map[string]bool{"bash": true, "shell": true, "powershell": true}
)

// IsWriteTool reports whether toolName belongs to the write/edit tool class.
func IsWriteTool(toolName string) bool {
	return writeTools[strings.ToLower(toolName)]
}

var actionPathArgKeys = []string{"filePath", "file_path", "path", "filename"}

// ActionRecord turns an observed write/edit tool call into a verbatim memory
// Record (reference serve.py action_record) so recall can recover the agent's
// own earlier edits after history compaction or turn eviction.
func ActionRecord(toolName, callID string, args map[string]any, turn int) (*Record, bool) {
	if !IsWriteTool(toolName) || callID == "" || len(args) == 0 {
		return nil, false
	}
	filePath := ""
	for _, k := range actionPathArgKeys {
		if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
			filePath = strings.TrimSpace(s)
			break
		}
	}
	isPathKey := func(k string) bool {
		for _, pk := range actionPathArgKeys {
			if k == pk {
				return true
			}
		}
		return false
	}
	keys := make([]string, 0, len(args))
	for k := range args {
		if isPathKey(k) {
			continue
		}
		if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil, false
	}
	sort.Strings(keys)
	body := make([]string, 0, len(keys))
	for _, k := range keys {
		body = append(body, fmt.Sprintf("%s:\n%s", k, args[k].(string)))
	}
	header := strings.TrimSpace(toolName + " " + filePath)
	text := header + "\n" + strings.Join(body, "\n")

	seenNames := map[string]bool{}
	var names []string
	addName := func(n string) {
		n = strings.TrimSpace(n)
		if n == "" || seenNames[n] {
			return
		}
		seenNames[n] = true
		names = append(names, n)
	}
	if filePath != "" {
		addName(filePath)
		addName(path.Base(filePath))
	}
	for _, n := range ExtractNames(text, DefaultNameLimit) {
		addName(n)
	}

	target := filePath
	if target == "" {
		target = "a file"
	}
	id := ContentID(text, callID, "a")
	return &Record{
		ID:          id,
		Text:        text,
		Kind:        RecordKindAction,
		Origin:      Origin{Source: OriginSourceToolPrefix + strings.ToLower(toolName), Ref: callID, Turn: turn},
		Tokens:      common.EstimateTokenCount(text),
		CreatedTurn: turn,
		Summary:     fmt.Sprintf("your own %s of %s", toolName, target),
		Names:       names,
	}, true
}

// Footprints reports what one tool call viewed, wrote, ran or searched.
// args is the decoded tool-call argument object (nil when absent); cwd is
// the session's working directory used to absolutise relative paths.
func Footprints(tool string, args map[string]any, cwd string) []Footprint {
	tool = strings.ToLower(tool)
	if viewTools[tool] {
		p := argPath(args, cwd)
		if p == "" {
			return nil
		}
		return []Footprint{{Kind: FootprintView, Key: p, Span: readSpan(args)}}
	}
	if writeTools[tool] {
		p := argPath(args, cwd)
		if p == "" {
			p = AnyFile
		}
		return []Footprint{{Kind: FootprintWrite, Key: p}}
	}
	if searchTools[tool] {
		return []Footprint{{Kind: FootprintSearch, Key: tool + canonicalJSON(args)}}
	}
	if runTools[tool] {
		return bashFootprints(args, cwd)
	}
	return nil
}

// argPath pulls the file argument (filePath / path / file_path — the
// reference's accepted keys, which already cover late's "path") and
// absolutises it against cwd.
func argPath(args map[string]any, cwd string) string {
	for _, key := range []string{"filePath", "path", "file_path"} {
		if s, ok := args[key].(string); ok && strings.TrimSpace(s) != "" {
			return normalizePath(strings.TrimSpace(s), cwd)
		}
	}
	return ""
}

func normalizePath(p, cwd string) string {
	if !strings.HasPrefix(p, "/") && cwd != "" {
		p = path.Join(cwd, p)
	}
	return path.Clean(p)
}

// readSpan is the reference's _read_span extended to late's read_file
// arguments: OpenCode-style 1-based offset/limit, or late's
// start_line/end_line (both inclusive; absent end means "to the cap",
// treated as the start of the file's remainder).
func readSpan(args map[string]any) *[2]float64 {
	start := 1
	if v := argInt(args, "offset"); v != nil && *v > 1 {
		start = *v
	}
	if v := argInt(args, "start_line"); v != nil && *v > 1 {
		start = *v
	}
	if v := argInt(args, "end_line"); v != nil && *v >= start {
		return &[2]float64{float64(start), float64(*v)}
	}
	if limit := argInt(args, "limit"); limit != nil && *limit > 0 {
		return &[2]float64{float64(start), float64(start) + float64(*limit) - 1}
	}
	return &[2]float64{float64(start), wholeFile}
}

// argInt reads an integer argument that may arrive as a JSON number, a
// string (models do it), or be absent.
func argInt(args map[string]any, key string) *int {
	switch v := args[key].(type) {
	case float64:
		n := int(v)
		return &n
	case int:
		return &v
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return &n
		}
	}
	return nil
}

// canonicalJSON is json.dumps(args, sort_keys=True, default=str): Go's
// encoding/json already sorts map keys; an unencodable value (it cannot
// happen from JSON-decoded args, but callers may hand anything) falls
// back to its Sprint rendering.
func canonicalJSON(args map[string]any) string {
	if args == nil {
		args = map[string]any{}
	}
	b, err := json.Marshal(args)
	if err != nil {
		return fmt.Sprint(args)
	}
	return string(b)
}

var (
	cdPrefix = regexp.MustCompile(`^\s*cd\s+(\S+)\s*(?:&&|;)\s*`)
	sedRange = regexp.MustCompile(`^(\d+)(?:,(\d+))?p$`)
	// stderrTok drops stderr merges ("2>&1", "2> /dev/null"). Go's RE2
	// has no lookahead, so the pattern consumes a following space (or
	// end) and the replacement restores one; normaliseCommand iterates to
	// catch adjacent tokens the consumption would otherwise hide.
	stderrTok  = regexp.MustCompile(`\s(?:2>&1|2>\s*/dev/null)(?:\s|$)`)
	filterTail = regexp.MustCompile(`\s*\|\s*(?:head|tail|grep|sed|sort|uniq|wc|cat|less)\b[^|\n]*$`)
	headCount  = regexp.MustCompile(`^-n?\d+$`)
)

// normaliseCommand collapses whitespace and drops the parts that change
// HOW MUCH of a check is shown, not WHICH check it is: stderr merges and
// trailing output filters (| tail -20, | grep FAIL). A heredoc's body is
// kept whole.
func normaliseCommand(command string) string {
	head, sep, body := cutOnce(command, "\n")
	if !strings.Contains(head, "<<") {
		head, sep, body = command, "", ""
	}
	head = " " + head
	for stderrTok.MatchString(head) {
		head = stderrTok.ReplaceAllString(head, " ")
	}
	for filterTail.MatchString(head) {
		head = filterTail.ReplaceAllString(head, "")
	}
	joined := strings.Join(strings.Fields(head+sep+body), " ")
	return joined
}

func cutOnce(s, sep string) (pre, sepOut, post string) {
	i := strings.Index(s, sep)
	if i < 0 {
		return s, "", ""
	}
	return s[:i], sep, s[i+len(sep):]
}

// firstCommandLine is the reference's _first_line: a heredoc's body is
// data, not shell, so when the head opens one only the head parses.
func firstCommandLine(command string) string {
	head, _, _ := cutOnce(command, "\n")
	if strings.Contains(head, "<<") {
		return head
	}
	return command
}

// simpleCommands splits a command on &&, ||, ;, |, & and ;; and tokenises
// each piece POSIX-style (quotes resolved). ok=false when it does not
// tokenise (unbalanced quotes) — the reference's shlex ValueError.
func simpleCommands(command string) (parts [][]string, ok bool) {
	tokens, ok := shlexTokens(firstCommandLine(command))
	if !ok {
		return nil, false
	}
	parts = [][]string{{}}
	current := 0
	for _, tok := range tokens {
		if tok == "&&" || tok == "||" || tok == ";" || tok == "|" || tok == "&" || tok == ";;" {
			parts = append(parts, []string{})
			current++
		} else {
			parts[current] = append(parts[current], tok)
		}
	}
	out := make([][]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			out = append(out, p)
		}
	}
	return out, true
}

// bashFootprints: the run footprint (normalised command, workdir-qualified)
// plus any view/write footprints its simple commands imply.
func bashFootprints(args map[string]any, cwd string) []Footprint {
	command, _ := args["command"].(string)
	if strings.TrimSpace(command) == "" {
		return nil
	}
	workdir := cwd
	if v := firstStringArg(args, "workdir", "cwd"); v != "" {
		workdir = normalizePath(v, cwd)
	}
	body := command
	if m := cdPrefix.FindStringSubmatch(command); m != nil {
		workdir = normalizePath(m[1], workdir)
		body = command[len(m[0]):]
	}
	found := []Footprint{{Kind: FootprintRun, Key: fmt.Sprintf("%s$ %s", workdir, normaliseCommand(body))}}

	parts, ok := simpleCommands(body)
	if !ok {
		return found
	}
	if len(parts) == 1 {
		if v := viewOf(parts[0], workdir); v != nil {
			found = append(found, *v)
		}
	}
	// "git stash && run the tests && git stash pop" checks the old code and
	// puts the change back: no file ends up different.
	var stashParts [][]string
	for _, w := range parts {
		if len(w) >= 2 && w[0] == "git" && w[1] == "stash" {
			stashParts = append(stashParts, w)
		}
	}
	restored := false
	if len(stashParts) > 0 {
		last := stashParts[len(stashParts)-1]
		restored = argAt(last, 2) == "pop" || argAt(last, 2) == "apply"
		if restored {
			anySave := false
			for _, w := range stashParts {
				switch argAt(w, 2) {
				case "", "push", "-q", "save":
					anySave = true
				}
			}
			restored = anySave
		}
	}
	for _, words := range parts {
		if restored && len(words) >= 2 && words[0] == "git" && words[1] == "stash" {
			continue
		}
		for _, p := range writesOf(words, workdir) {
			found = append(found, Footprint{Kind: FootprintWrite, Key: p})
		}
	}
	return found
}

func firstStringArg(args map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func argAt(words []string, i int) string {
	if i < len(words) {
		return words[i]
	}
	return ""
}

// viewOf: cat f, nl -ba f, head -n N f, sed -n 'A,Bp' f — a view of one file.
func viewOf(words []string, cwd string) *Footprint {
	if len(words) == 0 {
		return nil
	}
	name, rest := words[0], words[1:]
	var files []string
	for _, w := range rest {
		if !strings.HasPrefix(w, "-") {
			files = append(files, w)
		}
	}
	switch name {
	case "cat":
		if len(files) == 1 {
			allFlags := true
			for _, w := range rest {
				if strings.HasPrefix(w, "-") && w != "-n" && w != "-A" {
					allFlags = false
				}
			}
			if allFlags {
				if p := normalizePath(files[0], cwd); p != "" {
					return &Footprint{Kind: FootprintView, Key: p, Span: &[2]float64{1, wholeFile}}
				}
			}
		}
	case "nl":
		if len(files) == 1 {
			if p := normalizePath(files[0], cwd); p != "" {
				return &Footprint{Kind: FootprintView, Key: p, Span: &[2]float64{1, wholeFile}}
			}
		}
	case "head":
		count := 10
		var targets []string
		for i := 0; i < len(rest); i++ {
			word := rest[i]
			if word == "-n" && i+1 < len(rest) {
				if n := atoiSafe(rest[i+1]); n != nil {
					count = *n
					i++
					continue
				}
			}
			if headCount.MatchString(word) {
				n := atoiSafe(strings.TrimLeft(word, "-n"))
				if n != nil {
					count = *n
				}
			} else if !strings.HasPrefix(word, "-") {
				targets = append(targets, word)
			}
		}
		if len(targets) == 1 {
			if p := normalizePath(targets[0], cwd); p != "" {
				return &Footprint{Kind: FootprintView, Key: p, Span: &[2]float64{1, float64(count)}}
			}
		}
	case "sed":
		if len(rest) == 2 && rest[0] == "-n" {
			return nil
		}
		if len(rest) == 3 && rest[0] == "-n" {
			m := sedRange.FindStringSubmatch(rest[1])
			p := normalizePath(rest[2], cwd)
			if m != nil && p != "" {
				start := atoiDefault(m[1], 1)
				end := start
				if m[2] != "" {
					end = atoiDefault(m[2], start)
				}
				return &Footprint{Kind: FootprintView, Key: p, Span: &[2]float64{float64(start), float64(end)}}
			}
		}
	}
	return nil
}

func atoiSafe(s string) *int {
	s = strings.TrimSpace(s)
	if n, err := strconv.Atoi(s); err == nil {
		return &n
	}
	return nil
}

func atoiDefault(s string, fallback int) int {
	if n := atoiSafe(s); n != nil {
		return *n
	}
	return fallback
}

// writesOf: the files one simple command may have changed.
func writesOf(words []string, cwd string) []string {
	if len(words) == 0 {
		return nil
	}
	name, rest := words[0], words[1:]
	var paths []string
	switch {
	case name == "sed" && hasAnyPrefix(rest, "-i", "--in-place"):
		operands := nonFlags(rest)
		scriptGiven := hasAny(rest, "-e", "-f")
		if !scriptGiven && len(operands) > 0 {
			operands = operands[1:] // the first operand is the script
		}
		paths = appendPaths(paths, operands, cwd)
	case name == "tee":
		paths = appendPaths(paths, nonFlags(rest), cwd)
	case name == "cp" || name == "mv" || name == "install":
		operands := nonFlags(rest)
		if len(operands) >= 2 {
			paths = append(paths, normalizePath(operands[len(operands)-1], cwd))
			if name == "mv" {
				paths = appendPaths(paths, operands[:len(operands)-1], cwd)
			}
		}
	case name == "rm" || name == "touch" || name == "truncate":
		paths = appendPaths(paths, nonFlags(rest), cwd)
	case name == "git" && (firstEq(rest, "checkout") || firstEq(rest, "restore")):
		operands := nonFlags(rest[1:])
		if i := indexOf(rest, "--"); i >= 0 {
			operands = nonFlags(rest[i+1:])
		}
		if len(operands) == 0 || (len(operands) == 1 && operands[0] == ".") {
			return []string{AnyFile}
		}
		paths = appendPaths(paths, operands, cwd)
	case name == "git" && firstEq(rest, "stash") && emptyOr(rest[1:], "", "push", "pop", "apply", "-q", "save"):
		return []string{AnyFile}
	case (name == "git" && emptyOr(rest[:1], "reset", "apply", "am", "pull", "merge", "rebase", "cherry-pick")) || name == "patch":
		// Dry runs and reports apply nothing.
		if !intersects(rest, "--stat", "--numstat", "--summary", "--check", "--dry-run") {
			return []string{AnyFile}
		}
	}
	// Redirections: > and >> followed by a target that is not a descriptor.
	for i := 0; i+1 < len(words); i++ {
		if (words[i] == ">" || words[i] == ">>") && !strings.HasPrefix(words[i+1], "&") {
			paths = append(paths, normalizePath(words[i+1], cwd))
		}
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p != "" && p != "/dev/null" {
			out = append(out, p)
		}
	}
	return out
}

func nonFlags(words []string) []string {
	var out []string
	for _, w := range words {
		if !strings.HasPrefix(w, "-") {
			out = append(out, w)
		}
	}
	return out
}

func appendPaths(dst []string, words []string, cwd string) []string {
	for _, w := range words {
		if p := normalizePath(w, cwd); p != "" {
			dst = append(dst, p)
		}
	}
	return dst
}

func hasAny(words []string, want ...string) bool {
	for _, w := range words {
		for _, x := range want {
			if w == x {
				return true
			}
		}
	}
	return false
}

func hasAnyPrefix(words []string, want ...string) bool {
	for _, w := range words {
		for _, x := range want {
			if strings.HasPrefix(w, x) {
				return true
			}
		}
	}
	return false
}

func firstEq(words []string, want string) bool {
	return len(words) > 0 && words[0] == want
}

func emptyOr(words []string, want ...string) bool {
	w := ""
	if len(words) > 0 {
		w = words[0]
	}
	if len(want) == 0 {
		return w == ""
	}
	return hasAny([]string{w}, want...)
}

func intersects(words []string, want ...string) bool { return hasAny(words, want...) }

func indexOf(words []string, want string) int {
	for i, w := range words {
		if w == want {
			return i
		}
	}
	return -1
}
