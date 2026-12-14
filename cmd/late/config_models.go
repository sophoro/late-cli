// config_models.go implements the three verbs that answer "what does this
// endpoint serve?" and "put that model in config.json":
//
//	late config list-models    read-only: GET /v1/models, print it, write nothing
//	late config add-model      stage a models[] entry (dry run unless --apply)
//	late config remove-model   drop a models[] entry (dry run unless --apply)
//
// config_sync.go is the house template, and its rules bind here verbatim:
//
// ONE WRITER. Both writers go through appconfig.SaveConfigTo with a *Config, so
// the consequence stated at config_sync.go:14-23 is inherited: keys the Config
// struct does not declare are deleted by the write. Hence the probe BEFORE every
// write (appconfig.UnknownTopLevelKeysAt through layerValues), reported in the
// human preview AND in --json's dropped_unknown_keys, and never implied "none"
// when the probe failed.
//
// NEVER appconfig.LoadConfig. It CREATES a default config.json when the file is
// missing (internal/config/config.go:515-542), so a verb that "just wants the
// current models" would materialise the file it is about to decide not to write.
// Reads are os.ReadFile plus json.Unmarshal — readConfigModels below — which is
// also what lets `list-models` run on a machine with no config at all.
//
// STRICTER THAN THE LOADER, LOCALLY. A typo'd key inside a models[] entry is fatal
// to `late config load`, and this command does not load. Without the walk
// (appconfig.ValidateModelsEntryKeysAt) `add-model --apply` would be the one tool
// that happily rewrites a file the program itself refuses to read, deleting the
// typo and the intent with it. So the walk runs BEFORE the write and its located
// message is printed verbatim.
//
// DRY RUN BY DEFAULT, --apply opt-in; exit 0 means the verb did what it could
// (including a dry run), exit 1 means nothing was written and the user has to
// act. Both writers are injected and nothing here calls os.Exit
// (config_cmd.go:90-98), because every one of these claims is an assertion a
// test makes on captured bytes.
//
// NETWORK VERBS BOUND EVERY CALL BY CONTEXT; NOTHING WRITES ON A FETCH. The
// shared http.Client is deliberately Timeout: 0 for streaming
// (internal/client/client.go:70-75), so the deadline is a context this file
// creates (--timeout, default 10s). A fetch is read-only by construction:
// list-models touches no file even when it succeeds, and add-model reaches the
// endpoint only after the destination has been read, probed and refused-or-accepted,
// so an unreachable server costs a warning rather than a half-written config.
//
// IDS ARE REMOTE DATA. They are sanitized in internal/client (models.go, D4)
// before anything here sees them, which is what makes it safe both to print a
// name and to persist one from the same slice.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"late/internal/client"
	"late/internal/common"
	appconfig "late/internal/config"
	"late/internal/configenv"
	"late/internal/subagent"
)

const (
	// configModelsDisplayCap is how many rows the human output and the --json
	// array carry before saying "…and N more (use --all)". An OpenRouter-class
	// catalog is hundreds of rows; the terminal gets a screenful and a script
	// asks for --all. 200 is the plan's number and it is applied to BOTH output
	// modes: one cap for one list, so a --json consumer cannot be told the
	// endpoint served more rows than the terminal was shown.
	configModelsDisplayCap = 200

	// configModelsDefaultTimeout is the per-call bound for every endpoint
	// request these verbs make (D3). 10s: long enough for a laptop llama.cpp
	// that spins up on first request, short enough that a wrong --url fails
	// while the user is still reading the command they typed.
	configModelsDefaultTimeout = 10 * time.Second

	// configModelsClientCap re-declares internal/client's unexported
	// maxModelsCount (models.go:31), the cap on what ListModels can hand back.
	// Truncation at that cap is invisible to this package — the contract is
	// "len(models) == maxModelsCount" — and a payload that claimed
	// truncated:false for a catalog cut in the client would be a false report,
	// so the number is mirrored here. It re-declares rather than exports for the
	// same reason configMaxSuggestionDistance does (config_cmd.go:1063-1068):
	// one constant is cheaper than a new exported API.
	configModelsClientCap = 500

	// configModelDefaultRole is the agent --default routes. It is spelled here
	// because it is the role main.go resolves the main client through
	// (GetModelForAgent("orchestrator")), i.e. "the model late runs on".
	configModelDefaultRole = "orchestrator"
)

// configModelWriteFlags are the flags that stage or write a config change, and
// therefore the flags `list-models` refuses BY NAME. They share one parser with
// add-model (parseConfigModelArgs) because the two verbs differ only in this
// vocabulary, and a second copy of the flag table is how --key-env grows a
// different meaning in the two places. Refusing them beats ignoring them: a user
// who typed `list-models --apply` meant to write something, and silence about a
// flag that was dropped is a command that did less than it was told.
var configModelWriteFlags = []string{
	"model", "id", "discover", "pick", "context-size-tokens",
	"jev-autocompact-percent", "default", "for", "replace", "layer", "apply",
}

// configModelOptions is the parsed argument list of `list-models` and
// `add-model`. The zero value is "read the in-force endpoint and print it".
type configModelOptions struct {
	// endpoint and credential (see resolveEndpointCreds for the precedence).
	url      string
	key      string
	keyStdin bool
	keyEnv   string
	modelID  string
	// selection and display.
	model    string
	id       string
	filter   string
	sortBy   string
	all      bool
	timeout  time.Duration
	discover bool
	pick     int
	// entry knobs and routing.
	contextTokens int
	percent       int
	setDefault    bool
	forRoles      configStringList
	replace       bool
	// destination and output.
	layer  string
	apply  bool
	asJSON bool
}

// parseConfigModelArgs reads the shared flag table for one verb. The shape is
// parseConfigSyncArgs' (config_sync.go:103-133): flag.FlagSet so --url=U and
// -url U both work, FlagSet's own output discarded because the verb reports
// failures in its own prose, leftover positionals rejected, and an explicit
// empty value treated as a typo rather than as a request for the default.
func parseConfigModelArgs(args []string, verb string) (configModelOptions, error) {
	var opts configModelOptions
	fs := flag.NewFlagSet("late config "+verb, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.url, "url", "", "endpoint base URL")
	fs.StringVar(&opts.key, "key", "", "endpoint API key (visible in ps; prefer --key-stdin)")
	fs.BoolVar(&opts.keyStdin, "key-stdin", false, "read the endpoint API key from stdin")
	fs.StringVar(&opts.keyEnv, "key-env", "", "read the endpoint API key from this environment variable")
	fs.StringVar(&opts.modelID, "model-id", "", "borrow URL and key from this existing models[] entry")
	fs.StringVar(&opts.model, "model", "", "the model name to add")
	fs.StringVar(&opts.id, "id", "", "the id to store the entry under")
	fs.StringVar(&opts.filter, "filter", "", "keep ids containing this substring")
	fs.StringVar(&opts.sortBy, "sort", "", "sort the list: id | created")
	fs.BoolVar(&opts.all, "all", false, "do not cap the list at 200 rows")
	fs.DurationVar(&opts.timeout, "timeout", configModelsDefaultTimeout, "per-request timeout (e.g. 5s, 1m)")
	fs.BoolVar(&opts.discover, "discover", false, "fetch the endpoint's model list")
	fs.IntVar(&opts.pick, "pick", 0, "choose the Nth advertised model (1-based, with --discover)")
	fs.IntVar(&opts.contextTokens, "context-size-tokens", 0, "declare the model's context window")
	fs.IntVar(&opts.percent, "jev-autocompact-percent", 0, "per-model autocompact trigger, 1-100")
	fs.BoolVar(&opts.setDefault, "default", false, "route the orchestrator to this entry")
	fs.Var(&opts.forRoles, "for", "route this role (or ROLE,ROLE) to this entry (repeatable)")
	fs.BoolVar(&opts.replace, "replace", false, "accept a reference collision instead of refusing")
	fs.StringVar(&opts.layer, "layer", "", "destination layer: user | project")
	fs.BoolVar(&opts.apply, "apply", false, "write the change; without it the verb is a dry run")
	fs.BoolVar(&opts.asJSON, "json", false, "machine-readable output")
	if err := fs.Parse(args); err != nil {
		return opts, fmt.Errorf("late config %s: %v", verb, err)
	}
	if rest := fs.Args(); len(rest) > 0 {
		return opts, fmt.Errorf("late config %s: unexpected argument %q", verb, rest[0])
	}

	// An explicit empty value (`--layer=`, `--key=`) is a typo for a value, not
	// a request for a default — and for --key it is also the one case where
	// accepting "" would silently downgrade a credentialed endpoint to an
	// anonymous one.
	for _, req := range []struct{ name, value, hint string }{
		{"url", opts.url, "a base URL, e.g. http://localhost:9931"},
		{"key", opts.key, "the endpoint's API key (or use --key-stdin)"},
		{"key-env", opts.keyEnv, "an environment variable NAME, e.g. OPENAI_API_KEY"},
		{"model-id", opts.modelID, "an existing entry's id or model name"},
		{"model", opts.model, "the model name the endpoint serves"},
		{"id", opts.id, "the reference to store the entry under"},
		{"filter", opts.filter, "a substring to keep (\"\" would keep everything)"},
		{"sort", opts.sortBy, "id | created"},
		{"layer", opts.layer, strings.Join(configSyncDestinationNames, " | ")},
	} {
		if isConfigFlagSet(fs, req.name) && req.value == "" {
			return opts, fmt.Errorf("late config %s: --%s requires a value (%s)", verb, req.name, req.hint)
		}
	}

	// The write vocabulary belongs to add-model alone.
	if verb != "add-model" {
		for _, name := range configModelWriteFlags {
			if isConfigFlagSet(fs, name) {
				return opts, fmt.Errorf("late config %s: --%s changes a config, and this verb writes nothing — use `late config add-model --%s …`", verb, name, name)
			}
		}
	}
	if verb != "add-model" && opts.keyStdin {
		return opts, fmt.Errorf("late config %s: --key-stdin is not a %s flag (this verb writes nothing)", verb, verb)
	}

	// Value ranges are refused here, before any file or socket is touched, so a
	// typo cannot be discovered after the endpoint call.
	if opts.pick != 0 && !opts.discover && opts.model == "" {
		return opts, fmt.Errorf("late config %s: --pick selects from a fetched list — add --discover (or pass --model)", verb)
	}
	if opts.pick < 0 {
		return opts, fmt.Errorf("late config %s: --pick must be a model number 1 or greater, got %d", verb, opts.pick)
	}
	if opts.contextTokens != 0 && opts.contextTokens < 0 {
		return opts, fmt.Errorf("late config %s: --context-size-tokens must be a positive token count, got %d", verb, opts.contextTokens)
	}
	if opts.percent != 0 && (opts.percent < 1 || opts.percent > 100) {
		return opts, fmt.Errorf("late config %s: --jev-autocompact-percent must be 1-100, got %d (an out-of-range value is ignored by late, so storing one would do nothing)", verb, opts.percent)
	}
	if opts.timeout <= 0 {
		return opts, fmt.Errorf("late config %s: --timeout must be positive (e.g. 10s), got %s", verb, opts.timeout)
	}
	switch opts.sortBy {
	case "", "id", "created":
	default:
		return opts, fmt.Errorf("late config %s: --sort must be id | created, got %q", verb, opts.sortBy)
	}
	return opts, nil
}

// configModelStdin is the stream --key-stdin reads. It is a package var for the
// same reason interactiveTerminalAvailable is (config_menu.go:1752-1766): under
// `go test` os.Stdin is whatever the test binary inherited, and a verb whose
// whole promise is "an empty read is a refusal, never an empty key" has to be
// testable against BOTH an empty and a populated stream without a pty.
var configModelStdin io.Reader = os.Stdin

// readConfigModels reads a config file into the Config the verbs stage from.
// It is os.ReadFile plus json.Unmarshal, never appconfig.LoadConfig (which
// CREATES a default config.json when the file is missing,
// internal/config/config.go:515-542).
//
// A missing or empty file yields an EMPTY, non-nil Config rather than an error:
// `add-model` must be able to create the file, `list-models` must work with no
// config at all, and the Resolve*/Upsert helpers are nil-safe anyway — returning
// one object keeps every caller from writing its own nil dance. A file that
// exists and cannot be parsed IS an error naming its path: staging onto half a
// document would delete the half.
func readConfigModels(path string) (*appconfig.Config, error) {
	if path == "" {
		return &appconfig.Config{}, nil
	}
	content, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &appconfig.Config{}, nil
		}
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	if len(bytes.TrimSpace(content)) == 0 {
		return &appconfig.Config{}, nil
	}
	var cfg appconfig.Config
	if err := json.Unmarshal(content, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", path, err)
	}
	return &cfg, nil
}

// resolveConfigModelTarget answers "which file does this verb write?" — the same
// question appconfig.ResolveSaveTarget answers for the TUI, with a --layer flag
// layered on top. Without the flag the environment's own verdict wins, which
// inside a late-podman run is the workspace file (the loaded copy cannot persist
// a write); with it the user named a file and gets exactly that one.
//
// `effective` is refused with parseConfigSyncDestination's wording, extracted to
// effectiveLayerNotADestination so the two verbs cannot spell the same refusal
// two ways: it names the file this run happens to load, which is a description
// of where you are standing, not a place to write.
func resolveConfigModelTarget(layerFlag string) (string, string, error) {
	env := configenv.Detect()
	if layerFlag == "" {
		target, err := appconfig.ResolveSaveTarget(env)
		if err != nil {
			return "", "", err
		}
		return target.Path, string(target.Layer), nil
	}
	layer, err := parseConfigLayer("--layer", layerFlag)
	if err != nil {
		return "", "", err
	}
	if layer == configLayerEffective {
		return "", "", effectiveLayerNotADestination("--layer")
	}
	switch layer {
	case string(configenv.LayerUser):
		if env.LoadedPath == "" {
			return "", "", fmt.Errorf("--layer user has no file: no config directory could be resolved (set XDG_CONFIG_HOME or HOME)")
		}
		return env.LoadedPath, layer, nil
	case string(configenv.LayerProject):
		if env.ProjectPath == "" {
			return "", "", fmt.Errorf("--layer project has no file: no workspace could be resolved (run inside the project, or set LATE_PODMAN_WORKSPACE)")
		}
		return env.ProjectPath, layer, nil
	default:
		return "", "", unknownConfigLayerError("--layer", layer)
	}
}

// configModelCreds is one endpoint to talk to: the address, the credential to
// send with it, and WHERE each came from. The provenance strings are output, not
// bookkeeping — a key that arrived from $OPENAI_API_KEY is about to be written
// onto disk when it was not before (D7), and the only way the user learns that
// is if the line that prints the key also says where it came from.
type configModelCreds struct {
	url        string
	urlSource  string
	key        string
	keySource  string
	keyFromEnv bool
}

// resolveEndpointCreds turns flags, one existing entry and the in-force config
// into one endpoint. Precedence, highest first:
//
//  1. the flags. Exactly ONE of --key / --key-stdin / --key-env may supply the
//     credential: two of them mean the user is not sure which key this is, and
//     guessing between two credentials is how a request gets out with the wrong
//     one. --key-stdin on an empty stream is an error, never an empty key —
//     "no credential" and "I meant to pipe one" must stay distinguishable.
//  2. --model-id, which BORROWS both URL and key from an existing entry. Borrow
//     both or neither: taking the URL and falling back to the global key would
//     send one provider's credential to another's host, which is the one mistake
//     this precedence must make impossible.
//  3. the in-force config and its environment, through ResolveOpenAISettings, so
//     `add-model --url …` on a machine configured by env vars works the way the
//     program itself already works.
//
// A key is never invented: an endpoint with no credential is reported as such.
func resolveEndpointCreds(opts configModelOptions, inForce *appconfig.Config, inForcePath string) (configModelCreds, error) {
	var creds configModelCreds

	sources := 0
	if opts.key != "" {
		sources++
	}
	if opts.keyEnv != "" {
		sources++
	}
	if configModelStdinFlagSet(opts) {
		sources++
	}
	if sources > 1 {
		return creds, fmt.Errorf("late config: --key, --key-stdin and --key-env are three ways to say the same thing; name one (two of them were given, and picking between credentials is not this command's call)")
	}

	// The entry --model-id names, if any. Missing is an error rather than a
	// silent fall-through: the user pointed at something specific.
	var entry appconfig.ModelSetting
	var entryFound bool
	if opts.modelID != "" {
		entry, entryFound = appconfig.ModelForRef(inForce, opts.modelID)
		if !entryFound {
			return creds, fmt.Errorf("--model-id %q names no entry in %s (configured: %s)", opts.modelID, describeConfigPath(inForcePath), configuredRefs(inForce))
		}
	}

	switch {
	case opts.key != "":
		creds.key = opts.key
		creds.keySource = "--key"
	case opts.keyEnv != "":
		value, ok := os.LookupEnv(opts.keyEnv)
		if !ok || value == "" {
			return creds, fmt.Errorf("--key-env %s: that environment variable is %s, so there is no key to use (pass --key or --key-stdin instead)", opts.keyEnv, map[bool]string{true: "set but empty", false: "not set"}[ok])
		}
		creds.key = value
		creds.keySource = "$" + opts.keyEnv
		creds.keyFromEnv = true
	case configModelStdinFlagSet(opts):
		// The trailing newline a here-string or `echo` always adds is not part
		// of the key; TrimSpace also catches a CRLF pasted from a web console.
		piped, err := io.ReadAll(configModelStdin)
		if err != nil {
			return creds, fmt.Errorf("--key-stdin could not be read: %w", err)
		}
		creds.key = strings.TrimSpace(string(piped))
		if creds.key == "" {
			return creds, fmt.Errorf("--key-stdin read no key (stdin was empty); nothing was used as a credential — pipe one (`echo $KEY | late config … --key-stdin`) or pass --key-env NAME")
		}
		creds.keySource = "--key-stdin"
		creds.keyFromEnv = true
	case entryFound:
		creds.key = entry.Key
		creds.keySource = fmt.Sprintf("the models[] entry %q", opts.modelID)
	default:
		// ResolveOpenAISettings already applies this precedence
		// (config.go:603-625: config value, then $OPENAI_API_KEY wins); the two
		// branches below re-read the same pair ONLY to say which one answered,
		// because "the key came from your shell" is a fact about the write (D7)
		// that the resolved string alone cannot carry.
		if envKey := os.Getenv("OPENAI_API_KEY"); envKey != "" {
			creds.key = envKey
			creds.keySource = "$OPENAI_API_KEY"
			creds.keyFromEnv = true
		} else if inForce != nil && inForce.OpenAIAPIKey != "" {
			creds.key = inForce.OpenAIAPIKey
			creds.keySource = fmt.Sprintf("openai_api_key in %s", describeConfigPath(inForcePath))
		} else {
			creds.keySource = "none"
		}
	}

	switch {
	case opts.url != "":
		creds.url = opts.url
		creds.urlSource = "--url"
	case entryFound:
		creds.url = entry.URL
		creds.urlSource = fmt.Sprintf("the models[] entry %q", opts.modelID)
	default:
		resolved := appconfig.ResolveOpenAISettings(inForce)
		creds.url = resolved.BaseURL
		creds.urlSource = "the in-force endpoint"
	}
	return creds, nil
}

// configModelStdinFlagSet reports whether --key-stdin was asked for. It is a
// function rather than a field read at the call sites so the three-way
// "how many credential sources were given" count below reads as one list.
func configModelStdinFlagSet(opts configModelOptions) bool { return opts.keyStdin }

// maskKey renders a credential for display: never the value, and a dash rather
// than an empty cell when there is none (the same convention configValueUnset
// draws everywhere else). configMaskSecret keeps four characters, which is the
// shortest prefix that tells two "sk-…" keys apart and far too little to leak.
func maskKey(key string) string {
	if key == "" {
		return configValueUnset
	}
	return configMaskSecret(key)
}

// describeConfigPath keeps a message readable when no config directory could be
// resolved at all — the state every read path here must survive, because
// `list-models` works on a machine with no config file.
func describeConfigPath(path string) string {
	if path == "" {
		return "no config file (none could be resolved)"
	}
	return path
}

// configuredRefs lists the references a config already answers, for the error
// that says "no such entry". An empty list is said out loud rather than left as
// "configured: ", because the answer to "which entries exist?" is news when the
// file is missing entirely.
func configuredRefs(cfg *appconfig.Config) string {
	if cfg == nil || len(cfg.Models) == 0 {
		return "none"
	}
	refs := make([]string, 0, len(cfg.Models))
	for _, m := range cfg.Models {
		refs = append(refs, m.Reference())
	}
	return strings.Join(refs, ", ")
}

// endpointModels runs one bounded ListModels call. The deadline is a context and
// never an http.Client timeout (D3): the shared client must stay Timeout: 0 for
// streaming, so a caller that wants a bound has to bring its own.
func endpointModels(creds configModelCreds, timeout time.Duration) ([]client.ModelCard, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := client.NewClient(client.Config{
		BaseURL:    creds.url,
		APIKey:     creds.key,
		AppVersion: common.Version,
	})
	return c.ListModels(ctx)
}

// filterModelCards keeps ids containing substr, case-insensitively. It matches
// the ID only: --filter answers "which of these is the llama one", and matching
// owned_by too would make a filter that selected nothing look like a filter that
// selected the wrong thing.
func filterModelCards(cards []client.ModelCard, substr string) []client.ModelCard {
	if substr == "" {
		return cards
	}
	needle := strings.ToLower(substr)
	kept := make([]client.ModelCard, 0, len(cards))
	for _, card := range cards {
		if strings.Contains(strings.ToLower(card.ID), needle) {
			kept = append(kept, card)
		}
	}
	return kept
}

// sortModelCards orders the list in place for --sort and leaves the endpoint's
// own order alone otherwise (it is a real signal: llama.cpp lists the resident
// model first). "created" is newest-first because the interesting model is the
// one a provider just shipped.
func sortModelCards(cards []client.ModelCard, order string) {
	switch order {
	case "id":
		sort.SliceStable(cards, func(i, j int) bool {
			return strings.ToLower(cards[i].ID) < strings.ToLower(cards[j].ID)
		})
	case "created":
		sort.SliceStable(cards, func(i, j int) bool {
			return cards[i].Created > cards[j].Created
		})
	}
}

// capModelCards applies configModelsDisplayCap. It returns the rows to show and
// whether anything was dropped, which is the flag's whole product.
func capModelCards(cards []client.ModelCard, showAll bool) ([]client.ModelCard, bool) {
	if showAll || len(cards) <= configModelsDisplayCap {
		return cards, false
	}
	return cards[:configModelsDisplayCap], true
}

// configListedModelJSON is one row of `list-models --json`. Field order is
// declaration order, which is what makes the document diffable across releases.
type configListedModelJSON struct {
	ID      string `json:"id"`
	OwnedBy string `json:"owned_by"`
	Created int64  `json:"created"`
	// ContextSizeTokens is the endpoint's advertised n_ctx, and 0 means NOT
	// ADVERTISED (models.go's ModelCard.NCTX contract), not "a zero-token model".
	ContextSizeTokens int `json:"context_size_tokens"`
}

// configListModelsJSON is the machine-readable form of `list-models`. It carries
// no credential in any field: the endpoint URL is safe to print, the key is not,
// and provenance (key_source) is the fact a caller actually needs.
type configListModelsJSON struct {
	SchemaVersion int                     `json:"schema_version"`
	URL           string                  `json:"url"`
	Count         int                     `json:"count"`
	Truncated     bool                    `json:"truncated"`
	KeySource     string                  `json:"key_source"`
	Models        []configListedModelJSON `json:"models"`
}

// runConfigListModels implements
//
//	late config list-models [--url U] [--key|--key-stdin|--key-env NAME] [--model-id ID]
//	                        [--filter SUBSTR] [--sort id|created] [--all] [--timeout D] [--json]
//
// It is READ-ONLY and it never writes, not even when it succeeds: no config file
// is created, no entry is touched. Exit codes: 0 the endpoint answered with at
// least one model; 1 it did not (unreachable, 401, no URL) or the arguments were
// wrong. The credential appears on neither stream — the only place a key could
// ride out is an error body that echoed the Authorization header, which is
// already sanitized inside the client (formatError), and nothing here prints the
// key it was given.
func runConfigListModels(out, errOut io.Writer, args []string) int {
	opts, err := parseConfigModelArgs(args, "list-models")
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	// The in-force file is read for ONE reason: --model-id and the credential
	// fallback need it. It is read raw and it is never created — a fresh home has
	// no config.json, and this verb still has to answer what the endpoint serves.
	env := configenv.Detect()
	inForce, err := readConfigModels(env.LoadedPath)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	creds, err := resolveEndpointCreds(opts, inForce, env.LoadedPath)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	if creds.url == "" {
		fmt.Fprintf(errOut, "Error: late config list-models: no endpoint URL — pass --url U, or --model-id ID naming an entry that carries one\n")
		return 1
	}

	cards, err := endpointModels(creds, opts.timeout)
	if err != nil {
		// The typed text is the answer: "API error (401): …" says the key was
		// refused, a dial error says the URL was wrong, and rewriting either
		// into "could not list models" would throw the diagnosis away.
		fmt.Fprintf(errOut, "Error: listing models at %s: %v\n", creds.url, err)
		return 1
	}

	all := filterModelCards(cards, opts.filter)
	sortModelCards(all, opts.sortBy)
	shown, capped := capModelCards(all, opts.all)

	// One builder for both output modes: a --json consumer must never be told
	// something the terminal was not (see configSyncJSON, config_sync.go:135-161).
	newPayload := func() configListModelsJSON {
		payload := configListModelsJSON{
			SchemaVersion: 1,
			URL:           creds.url,
			Count:         len(shown),
			// Truncated is true when THIS list is short of what the endpoint
			// has: the display cap cut rows, or the client's own cap
			// (configModelsClientCap) already did, which is invisible here
			// except by its exact signature.
			Truncated: capped || len(cards) == configModelsClientCap,
			KeySource: creds.keySource,
			Models:    make([]configListedModelJSON, 0, len(shown)),
		}
		for _, card := range shown {
			payload.Models = append(payload.Models, configListedModelJSON{
				ID:                card.ID,
				OwnedBy:           card.OwnedBy,
				Created:           card.Created,
				ContextSizeTokens: card.NCTX,
			})
		}
		return payload
	}

	if opts.asJSON {
		return writeConfigJSON(out, errOut, newPayload())
	}

	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	for i, card := range shown {
		ctx := configValueUnset
		if card.NCTX > 0 {
			ctx = fmt.Sprintf("%d", card.NCTX)
		}
		owned := card.OwnedBy
		if owned == "" {
			owned = configValueUnset
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", i+1, card.ID, owned, ctx)
	}
	tw.Flush()
	if capped {
		fmt.Fprintf(out, "…and %d more (use --all)\n", len(all)-len(shown))
	}
	fmt.Fprintf(out, "endpoint: %s   models: %d of %d shown   credential: %s\n", creds.url, len(shown), len(all), creds.keySource)
	return 0
}

// configAddModelJSON is the machine-readable form of `add-model`. `changes` is
// deliberately absent: sync's rows are keys moving between two files, and this
// verb has one row of its own (the entry), which is what `action`, `reference`
// and `roles` describe. `key` is always masked, and `backup` is null when there
// was no prior file to copy aside.
type configAddModelJSON struct {
	SchemaVersion int      `json:"schema_version"`
	Layer         string   `json:"layer"`
	Path          string   `json:"path"`
	Applied       bool     `json:"applied"`
	Action        string   `json:"action"`
	URL           string   `json:"url"`
	URLSource     string   `json:"url_source"`
	KeySource     string   `json:"key_source"`
	Key           string   `json:"key"`
	Model         string   `json:"model"`
	ID            string   `json:"id"`
	Reference     string   `json:"reference"`
	Default       bool     `json:"default"`
	Roles         []string `json:"roles"`
	// Backup is <path>.bak once --apply created it, null before that.
	Backup *string `json:"backup"`
	// DroppedUnknownKeys names what the write deletes because the Config struct
	// does not declare it (the ONE-WRITER consequence, stated not hidden).
	DroppedUnknownKeys []string `json:"dropped_unknown_keys"`
	Warnings           []string `json:"warnings"`
}

// The three things add-model can do to the destination. Constants for the same
// reason configAction* is one (config_diff.go:116-122): a typo in a comparison
// against a bare string would silently print the wrong verb, and here the word
// is the difference between "I created an entry" and "I edited yours".
const (
	configModelActionAdd     = "add"
	configModelActionUpdate  = "update"
	configModelActionReplace = "replace"
	configModelActionNone    = "no change"
)

// runConfigAddModel implements
//
//	late config add-model --url U [--model M | --discover [--pick N]] [--id ID]
//	                      [--key|--key-stdin|--key-env NAME] [--filter SUBSTR]
//	                      [--context-size-tokens N] [--jev-autocompact-percent P]
//	                      [--default] [--for ROLE[,ROLE]] [--replace]
//	                      [--layer L] [--apply] [--json]
//
// The order of operations is the safety story, and each block below is one step:
// parse → validate → durability gate BEFORE any file is touched → read the
// destination → refuse a typo'd nested key → endpoint work (best effort) →
// preview → (dry run: print, name --apply, exit 0) → back up → SaveConfigTo →
// the footer naming what did NOT change.
//
// EXIT CODES: 0 a dry run (nothing written, the promise printed) or a successful
// --apply; 1 an unusable argument, a destination that cannot keep a write, a
// destination late refuses to load, a refused reference collision, a declined
// confirm, a failed backup or a failed write.
//
// The endpoint is BEST EFFORT: unreachable means a warning and a write, because
// "add this model" is a statement about config.json, not about the network, and
// the entry may well be for a server that is simply down right now. What is NOT
// best effort is a name that a SUCCESSFUL list does not contain: that warns too
// (unknown providers paginate, and --model is how you record what you know), but
// it warns by name, so a typo is visible instead of silently saved.
func runConfigAddModel(out, errOut io.Writer, args []string) int {
	opts, err := parseConfigModelArgs(args, "add-model")
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}

	env := configenv.Detect()
	path, layer, err := resolveConfigModelTarget(opts.layer)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}

	// Durability gate, BEFORE any file is read (config_sync.go:210-222): the
	// refusal is the whole answer whatever the file says, and in the case the
	// gate exists for the file may be unreadable in a way no message about its
	// contents should stand in for.
	durability, persistent := syncDestinationFate(env, layer)
	if !persistent {
		fmt.Fprint(errOut, notDurableRefusal(env, layer, durability, notDurableWording{
			header:         fmt.Sprintf("Error: refusing to add a model to the %s layer", layer),
			hostCommand:    configModelHostCommand(layer),
			workspaceOptIn: "re-run with --layer project",
		}))
		return 1
	}

	destination, err := readConfigModels(path)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}

	// The nested-key refusal. This is the file the write would rewrite through
	// the Config struct, so a key the strict loader rejects is a key this verb
	// would delete. The message is printed verbatim — it is already located,
	// already has a did-you-mean, and was written to be the whole fix.
	if err := appconfig.ValidateModelsEntryKeysAt(path); err != nil {
		fmt.Fprintf(errOut, "Error: refusing to write %s: %v\n", path, err)
		return 1
	}

	creds, err := resolveEndpointCreds(opts, destination, path)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	if creds.url == "" {
		fmt.Fprintf(errOut, "Error: late config add-model: --url is required (neither --model-id nor the in-force config supplied an endpoint)\n")
		return 1
	}

	var warnings []string
	if isKeyFlagGiven(opts) {
		warnings = append(warnings, "warning: --key is visible in `ps` and in your shell history; prefer --key-stdin or --key-env NAME")
	}

	// Endpoint work. One fetch serves both --discover (pick a name) and the
	// explicit --model case (say whether the name was seen), and its failure is
	// never fatal to an explicit --model.
	var advertised []client.ModelCard
	fetched := false
	if opts.discover || opts.model != "" {
		cards, fetchErr := endpointModels(creds, opts.timeout)
		if fetchErr != nil {
			if opts.model == "" {
				fmt.Fprintf(errOut, "Error: late config add-model: --discover could not read %s: %v\n", creds.url, fetchErr)
				fmt.Fprintf(errOut, "  nothing was written; pass --model M to add a name without asking the endpoint, or fix the URL/key\n")
				return 1
			}
			warnings = append(warnings, fmt.Sprintf("warning: the endpoint %s could not be checked (%v) — the entry is written as given", creds.url, fetchErr))
		} else {
			fetched = true
			advertised = filterModelCards(cards, opts.filter)
		}
	}

	// Choose the model name: --model wins, then --pick, then one prompt on a
	// terminal. Anything else refuses with the flag that would have worked.
	model := opts.model
	switch {
	case model == "" && opts.pick > 0:
		if opts.pick > len(advertised) {
			fmt.Fprintf(errOut, "Error: late config add-model: --pick %d is out of range: the endpoint advertised %d model(s)%s\n", opts.pick, len(advertised), filterNote(opts.filter))
			return 1
		}
		model = advertised[opts.pick-1].ID
	case model == "" && fetched && interactiveTerminalAvailable():
		picked, ok := promptForModel(out, errOut, advertised, opts.filter)
		if !ok {
			return 1
		}
		model = picked
	case model == "":
		fmt.Fprintf(errOut, "Error: late config add-model: no model was named — pass --model M, or --discover --pick N (this run has no terminal to be asked on)\n")
		return 1
	}

	if fetched && !containsModelID(advertised, model) {
		// Warn, by name, and continue. A list can be paginated or filtered to a
		// subset by the gateway; refusing here would make the entry impossible
		// to record for every provider that is not in the list late can see.
		warnings = append(warnings, fmt.Sprintf("warning: %q was not in the %d model(s) %s advertised — adding it anyway", model, len(advertised), creds.url))
	}

	setting := appconfig.ModelSetting{
		URL:                   creds.url,
		Key:                   creds.key,
		Model:                 model,
		ID:                    opts.id,
		JevAutocompactPercent: opts.percent,
		ContextSizeTokens:     opts.contextTokens,
	}

	// The reference collision, refused BEFORE the upsert: an entry that answers
	// this reference but describes a DIFFERENT endpoint would silently share a
	// name with the new one, and agent_models resolves a name to whichever entry
	// came first (GetModelForAgent, config.go:1223-1245). --replace consents to
	// it, which UpsertModel implements by allocating `name-2` — the old entry
	// keeps answering, the new one gets a distinct reference, and the id printed
	// below is the one that was actually allocated.
	action := configModelActionAdd
	if existing, found := appconfig.ModelForRef(destination, setting.Reference()); found && !sameEndpoint(existing, setting) {
		if !opts.replace {
			fmt.Fprintf(errOut, "Error: refusing to add %q: the reference is already how %q answers (url %s), and agent_models would resolve that name to whichever entry comes first.\n", setting.Reference(), existing.Reference(), describeURL(existing.URL))
			fmt.Fprintf(errOut, "  re-run with --replace to keep both (the new entry gets a distinct id), --model to add a different model, or `late config remove-model %s` first.\n", existing.Reference())
			return 1
		}
		action = configModelActionReplace
	}

	staged, entry := appconfig.UpsertModel(destination, setting)
	if opts.id != "" && entry.ID != opts.id {
		// The id the user asked for was already taken; report the one they got
		// instead of letting --json claim the requested spelling.
		warnings = append(warnings, fmt.Sprintf("warning: --id %q was already in use, so the entry was created as %q", opts.id, entry.Reference()))
	}

	// Routing: --default is the orchestrator role spelled the way a human says
	// "make this the model I run on"; --for names roles explicitly.
	roles := splitRoleList([]string(opts.forRoles))
	if opts.setDefault {
		roles = appendUniqueRole(roles, configModelDefaultRole)
	}
	for _, role := range roles {
		if !knownAgentRole(role) {
			warnings = append(warnings, fmt.Sprintf("warning: %q is not a role late ships (known: %s) — agent_models accepts any string, so this entry routes nothing until a role of that name exists", role, strings.Join(knownAgentRoles(), ", ")))
		}
	}
	if len(roles) > 0 {
		if staged.AgentModels == nil {
			staged.AgentModels = map[string]string{}
		}
		for _, role := range roles {
			staged.AgentModels[role] = entry.Reference()
		}
	}

	// In-force credential provenance (D7): the write is about to move a secret
	// that was not on disk into a file, and the only place that can be said is
	// here, before the preview.
	if creds.keyFromEnv && creds.key != "" {
		warnings = append(warnings, fmt.Sprintf("warning: the credential came from %s, so this write puts it in %s (it is on disk now, not only in the environment)", creds.keySource, path))
	}
	if creds.key == "" {
		warnings = append(warnings, fmt.Sprintf("warning: the entry carries no key, so late will send no Authorization header to %s", creds.url))
	}

	// The ONE-WRITER probe, before the write: keys the struct does not declare
	// are deleted by SaveConfigTo, and this verb's probe is often the user's only
	// notice (internal/tui/settings_persist.go exempts the default path from its
	// own warning). Never let a failed probe read as "nothing will be dropped".
	droppedKeys, probeErr := syncDroppedKeys(env, configLayerDocument{path: path, values: destinationValues(env, layer)})
	switch {
	case probeErr != "":
		warnings = append(warnings, fmt.Sprintf("warning: the unknown-key check was unavailable (%s); saving drops any key late does not declare", probeErr))
	case len(droppedKeys) > 0:
		warnings = append(warnings, fmt.Sprintf("warning: saving drops keys late does not know: %s", strings.Join(droppedKeys, ", ")))
	}

	// Secrets / VCS guard, and only for the file that lives in a working tree.
	if layer == string(configenv.LayerProject) {
		if count := configCredentialCount(configDocumentValues(staged)); count > 0 {
			warnings = append(warnings, fmt.Sprintf("this file will contain %d model key(s)", count))
		}
		warnings = append(warnings, syncGitGuard(env, path))
	}

	// Nothing to write? Say so and stop short of a backup: an idempotent re-run
	// that rewrote the file would replace the previous .bak with identical bytes
	// and destroy the copy that made the re-run safe.
	if configDocumentsEqual(destination, staged) {
		action = configModelActionNone
		newPayload := func(applied bool, backup string) configAddModelJSON {
			return addModelPayload(layer, path, applied, action, creds, entry, roles, opts.setDefault, backup, droppedKeys, warnings)
		}
		if opts.asJSON {
			return writeConfigJSON(out, errOut, newPayload(false, ""))
		}
		fmt.Fprintf(out, "no change: %s already has this entry (%s)\n", path, entry.Reference())
		for _, warning := range warnings {
			fmt.Fprintln(out, warning)
		}
		return 0
	}
	if action == configModelActionAdd && hasSameEndpointEntry(destination, setting) {
		action = configModelActionUpdate
	}

	newPayload := func(applied bool, backup string) configAddModelJSON {
		return addModelPayload(layer, path, applied, action, creds, entry, roles, opts.setDefault, backup, droppedKeys, warnings)
	}

	// The preview comes first, always: with --apply the user still sees exactly
	// what would be written, and the write that follows is that block made true.
	printPreview := func() {
		renderAddModelPreview(out, creds, entry, roles, path, layer, durability, action)
		for _, warning := range warnings {
			fmt.Fprintln(out, warning)
		}
	}

	if !opts.apply {
		if opts.asJSON {
			return writeConfigJSON(out, errOut, newPayload(false, ""))
		}
		printPreview()
		fmt.Fprintln(out, "re-run with --apply to write")
		return 0
	}

	// D7: a non-empty key landing in the file that lives inside a repository is
	// confirmed by hand. `--apply --layer project` from a script already IS an
	// explicit instruction, and there is nobody to answer a prompt in one, so the
	// gate is the terminal's: a script gets the credential-count and git lines
	// above and proceeds, a person is asked.
	if layer == string(configenv.LayerProject) && entry.Key != "" && interactiveTerminalAvailable() {
		if !confirmProjectSecret(out, errOut, path) {
			return 1
		}
	}

	if !opts.asJSON {
		printPreview()
	}
	if err := ensureConfigModelParent(path); err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	backup, notes, err := backupSyncDestination(path)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	if err := appconfig.SaveConfigTo(staged, path); err != nil {
		fmt.Fprintf(errOut, "Error: refusing to report success: writing %s failed: %v\n", path, err)
		return 1
	}
	if opts.asJSON {
		return writeConfigJSON(out, errOut, newPayload(true, backup))
	}
	for _, note := range notes {
		fmt.Fprintln(out, note)
	}
	fmt.Fprintf(out, "%s %s in %s\n", pastTenseAction(action), entry.Reference(), path)
	fmt.Fprintln(out, syncWhatDidNotChange(env, layer))
	return 0
}

// addModelPayload is the ONE builder feeding both output modes of add-model, so
// a --json consumer cannot be told something the terminal was not.
func addModelPayload(layer, path string, applied bool, action string, creds configModelCreds, entry appconfig.ModelSetting, roles []string, setDefault bool, backup string, droppedKeys, warnings []string) configAddModelJSON {
	payload := configAddModelJSON{
		SchemaVersion:      1,
		Layer:              layer,
		Path:               path,
		Applied:            applied,
		Action:             action,
		URL:                creds.url,
		URLSource:          creds.urlSource,
		KeySource:          creds.keySource,
		Key:                maskKey(entry.Key),
		Model:              entry.Model,
		ID:                 entry.ID,
		Reference:          entry.Reference(),
		Default:            setDefault,
		Roles:              roles,
		DroppedUnknownKeys: droppedKeys,
		Warnings:           warnings,
	}
	if payload.Roles == nil {
		payload.Roles = []string{}
	}
	if payload.DroppedUnknownKeys == nil {
		payload.DroppedUnknownKeys = []string{}
	}
	if payload.Warnings == nil {
		payload.Warnings = []string{}
	}
	if backup != "" {
		payload.Backup = &backup
	}
	return payload
}

// renderAddModelPreview prints the entry the write would store. The key goes
// through configMaskSecret, and the entry line through the same masking `show`
// uses, so there is no path from a models[] credential to this terminal.
func renderAddModelPreview(out io.Writer, creds configModelCreds, entry appconfig.ModelSetting, roles []string, path, layer string, durability configenv.Durability, action string) {
	fmt.Fprintf(out, "action: %s\n", action)
	fmt.Fprintf(out, "model:  %s\n", entry.Model)
	if entry.ID != "" {
		fmt.Fprintf(out, "id:     %s\n", entry.ID)
	}
	fmt.Fprintf(out, "url:    %s (%s)\n", entry.URL, creds.urlSource)
	fmt.Fprintf(out, "key:    %s (%s)\n", maskKey(entry.Key), creds.keySource)
	if entry.ContextSizeTokens > 0 {
		fmt.Fprintf(out, "ctx:    %d tokens\n", entry.ContextSizeTokens)
	}
	if entry.JevAutocompactPercent > 0 {
		fmt.Fprintf(out, "jev-autocompact-percent: %d\n", entry.JevAutocompactPercent)
	}
	if raw, err := json.Marshal(entry); err == nil {
		fmt.Fprintf(out, "entry:  %s\n", configMaskedValue("models", raw))
	}
	for _, role := range roles {
		fmt.Fprintf(out, "route:  %s -> %s\n", role, entry.Reference())
	}
	fmt.Fprintf(out, "destination: %s (%s, %s)\n", path, layer, durability)
}

// configModelHostCommand is the command echoed under "fix: run the same command
// ON THE HOST" — retypable as printed, which is the point of echoing it
// (syncHostFixLine, config_sync.go:598-603).
func configModelHostCommand(layer string) string {
	suffix := ""
	if layer != string(configenv.LayerUser) {
		suffix = " --layer " + layer
	}
	return "late config add-model --url URL --model MODEL --apply" + suffix
}

// sameEndpoint reports whether two settings describe the same provider and
// model, which is what makes an upsert an update rather than a collision
// (UpsertModel's rule 1, model_upsert.go:104-114).
func sameEndpoint(existing, setting appconfig.ModelSetting) bool {
	return existing.Model != "" && existing.Model == setting.Model && existing.URL == setting.URL
}

// ensureConfigModelParent creates the destination's parent directory before
// SaveConfigTo runs, because the DEFAULT path's writer assumes it exists:
// writeConfigAtomic hardens it (tightenConfigDirPermission, config.go:1397-1400)
// and reports "no such file or directory" when it does not. A normal `late` run
// never notices, because LoadConfig created the directory long before anything
// saved (config.go:515-542) — and this command may not call LoadConfig, so the
// first `add-model --apply` on a fresh machine is precisely the write that has to
// work. MkdirAll never chmods a directory that already exists, which is the
// policy SaveConfigTo states for a file inside a repository; the user layer is
// still tightened by the writer itself afterwards.
//
// A failed write after this point can leave an empty directory behind. That is
// the same residue LoadConfig has always had, and it holds no key.
func ensureConfigModelParent(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("refusing to write %s: could not create %s: %w", path, dir, err)
	}
	return nil
}

// pastTenseAction turns the preview's word into the completion line's, so the
// sentence after a write states what HAPPENED rather than what was planned, and
// states it differently for the three outcomes that differ: a new entry, an edit
// to the user's own entry, and a collision only --replace could accept.
func pastTenseAction(action string) string {
	switch action {
	case configModelActionUpdate:
		return "updated"
	case configModelActionReplace:
		return "replaced"
	case configModelActionNone:
		return "left unchanged"
	default:
		return "added"
	}
}

// hasSameEndpointEntry asks the same question of a whole config. It duplicates
// the predicate rather than exporting UpsertModel's private helper because
// exporting it would advertise an index into a slice the caller must not touch.
func hasSameEndpointEntry(cfg *appconfig.Config, setting appconfig.ModelSetting) bool {
	if cfg == nil || setting.Model == "" {
		return false
	}
	for _, m := range cfg.Models {
		if m.Model == setting.Model && m.URL == setting.URL {
			return true
		}
	}
	return false
}

// configDocumentsEqual compares two configs the way SaveConfigTo would write
// them: by re-marshalling. Both sides are the same struct type, so encoding/json
// emits fields in a fixed order and byte equality is a real equality; unknown
// keys are absent from both (they never reached the struct), which is the right
// answer here — this is a "would the write change anything about what late
// reads" test, and the unknown-key loss it cannot see is warned about
// separately.
func configDocumentsEqual(a, b *appconfig.Config) bool {
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return string(left) == string(right)
}

// destinationValues returns the destination file's raw top-level keys for the
// unknown-key probe. layerValues owns the path resolution and reports an absent
// file as an empty set (config_diff.go:124-164), which is what the probe needs:
// a file that does not exist carries no key to lose.
func destinationValues(env configenv.Environment, layer string) map[string]json.RawMessage {
	values, _, err := layerValues(env, layer)
	if err != nil {
		// syncDroppedKeys must not silently claim "nothing unknown" off a probe
		// that failed, and it takes its failure text from the per-document probe
		// — so a nil map here reads as empty. That is the conservative direction
		// ONLY because a path layerValues could not read was already refused or
		// read above; this is the belt, not the braces.
		return map[string]json.RawMessage{}
	}
	return values
}

// containsModelID reports whether an advertised list names this exact id. Exact,
// not case-folded: the completion request that later carries the name is exact,
// so a case-insensitive match here would hide the typo it exists to catch.
func containsModelID(cards []client.ModelCard, model string) bool {
	for _, card := range cards {
		if card.ID == model {
			return true
		}
	}
	return false
}

// filterNote explains a --filter in an out-of-range message: "the endpoint
// advertised 0 models" is confusing when the endpoint advertised forty and the
// filter kept none.
func filterNote(filter string) string {
	if filter == "" {
		return ""
	}
	return fmt.Sprintf(" after --filter %q", filter)
}

// promptForModel prints the advertised list and asks once. It is only reached
// behind interactiveTerminalAvailable(), and a non-answer (blank, out of range,
// not a number) is a refusal with an exit code rather than a retry loop: a verb
// that prompts until it gets what it wants is a script's hang.
func promptForModel(out, errOut io.Writer, cards []client.ModelCard, filter string) (string, bool) {
	if len(cards) == 0 {
		fmt.Fprintf(errOut, "Error: late config add-model: the endpoint advertised no model%s — nothing to pick from\n", filterNote(filter))
		return "", false
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	for i, card := range cards {
		owned := card.OwnedBy
		if owned == "" {
			owned = configValueUnset
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\n", i+1, card.ID, owned)
	}
	tw.Flush()
	fmt.Fprint(out, "pick a model [1-"+fmt.Sprint(len(cards))+"]: ")
	reader := bufio.NewReader(configModelStdin)
	line, err := reader.ReadString('\n')
	if err != nil && line == "" {
		fmt.Fprintf(errOut, "Error: late config add-model: nothing was read; no model was chosen and nothing was written (%v)\n", err)
		return "", false
	}
	var number int
	if _, err := fmt.Sscanf(strings.TrimSpace(line), "%d", &number); err != nil {
		fmt.Fprintf(errOut, "Error: late config add-model: %q is not a model number; nothing was written\n", strings.TrimSpace(line))
		return "", false
	}
	if number < 1 || number > len(cards) {
		fmt.Fprintf(errOut, "Error: late config add-model: %d is outside 1-%d; nothing was written\n", number, len(cards))
		return "", false
	}
	return cards[number-1].ID, true
}

// confirmProjectSecret is D7's gate: a non-empty key landing inside a repository
// is confirmed by hand, with the same two facts the sync guard uses — how many
// credentials the file will carry, and whether git would commit it. Declining is
// exit 1 (nothing was written); only `y` proceeds.
func confirmProjectSecret(out, errOut io.Writer, path string) bool {
	fmt.Fprintf(out, "writing a model key into %s, which lives in your workspace.\n", path)
	fmt.Fprint(out, "type y to write it anyway: ")
	reader := bufio.NewReader(configModelStdin)
	line, err := reader.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		fmt.Fprintln(errOut, "Error: nothing was read; nothing was written.")
		return false
	}
	if strings.ToLower(strings.TrimSpace(line)) != "y" {
		fmt.Fprintln(errOut, "cancelled: nothing was written. Re-run on a host where this belongs in the user layer, or edit the file yourself.")
		return false
	}
	return true
}

// splitRoleList expands `--for a,b` into [a b], trimming and dropping empties,
// and keeps the order the user typed so the preview matches the command line.
func splitRoleList(values []string) []string {
	var roles []string
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			roles = appendUniqueRole(roles, part)
		}
	}
	return roles
}

// appendUniqueRole appends unless the role is already routed, so
// `--default --for orchestrator` is one line in the preview, not two.
func appendUniqueRole(roles []string, role string) []string {
	for _, existing := range roles {
		if existing == role {
			return roles
		}
	}
	return append(roles, role)
}

// knownAgentRoles lists the roles late itself ships: the orchestrator plus every
// built-in subagent spec. It answers the "did you mean that?" of --for, nothing
// more — agent_models is an open map (models_entry_keys.go:52-53 says its keys
// are data, not schema), so an unknown role WARNS and is still written: plugins
// and future subagents are exactly the reason a CLI verb must not hard-code the
// set.
//
// Built-in specs only, not subagent.DiscoverDefault: this command answers "is
// this a role late ships" with no project, no config and no tool registry in
// hand (the flags are parsed long before any endpoint or cwd is resolved), and
// discovering the cwd's `.late/agents` would make the same argument accepted or
// warned about depending on which directory the user happened to cd from — a
// read-only listing verb must not change its verdict with the shell's location.
func knownAgentRoles() []string {
	roles := []string{configModelDefaultRole}
	specs, err := subagent.BuiltInSpecs()
	if err != nil {
		// The orchestrator role is the only answer worth giving when the
		// embedded specs cannot be read: the caller turns this list into a
		// warning, and a short list must not fail a config write.
		return roles
	}
	for _, spec := range subagent.NewRegistry(specs, nil).All() {
		if spec.Name != "" {
			roles = appendUniqueRole(roles, spec.Name)
		}
	}
	return roles
}

// knownAgentRole reports whether a role is one late ships.
func knownAgentRole(role string) bool {
	for _, known := range knownAgentRoles() {
		if known == role {
			return true
		}
	}
	return false
}

// isKeyFlagGiven reports whether the literal --key was used, which is the only
// one of the three credential sources that leaks into `ps` and shell history.
func isKeyFlagGiven(opts configModelOptions) bool { return opts.key != "" }

// describeURL renders a URL for a message, or a dash when an entry has none —
// the collision error has to say something about the empty url field rather than
// print "url " and look like a formatting bug.
func describeURL(url string) string {
	if url == "" {
		return configValueUnset
	}
	return url
}

// configRemoveModelOptions is the parsed argument list of `remove-model`.
type configRemoveModelOptions struct {
	reference string
	cascade   bool
	layer     string
	apply     bool
	asJSON    bool
}

// parseConfigRemoveArgs reads remove-model's flags. The reference is POSITIONAL
// (it is the same string `agent_models` stores, which is what `list-models` and
// the picker show), so exactly one leftover argument is required and more than
// one is rejected by name rather than silently dropped.
//
// flag.Parse stops at the first positional, which would read `remove-model m1
// --cascade` as two references and refuse the very invocation the refusal message
// tells the user to type. So the arguments are partitioned first — flags to the
// front, positionals to the back — and FlagSet sees an order it can parse. Only
// --layer takes a value here, and an unknown flag is still handed to FlagSet so
// it is reported as unknown rather than swallowed as a reference.
func parseConfigRemoveArgs(args []string) (configRemoveModelOptions, error) {
	var opts configRemoveModelOptions
	fs := flag.NewFlagSet("late config remove-model", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&opts.cascade, "cascade", false, "also drop the agent_models routes that point at the entry")
	fs.StringVar(&opts.layer, "layer", "", "destination layer: user | project")
	fs.BoolVar(&opts.apply, "apply", false, "write the change; without it the verb is a dry run")
	fs.BoolVar(&opts.asJSON, "json", false, "machine-readable output")
	flags, positionals := reorderConfigRemoveArgs(args, fs)
	if err := fs.Parse(flags); err != nil {
		return opts, fmt.Errorf("late config remove-model: %v", err)
	}
	if len(positionals) == 0 {
		return opts, fmt.Errorf("late config remove-model: a model reference is required (the id or model name an entry answers — `late config show models` lists them)")
	}
	if len(positionals) > 1 {
		return opts, fmt.Errorf("late config remove-model: takes one reference, got %q and %q", positionals[0], positionals[1])
	}
	if isConfigFlagSet(fs, "layer") && opts.layer == "" {
		return opts, fmt.Errorf("late config remove-model: --layer requires a layer name (%s)", strings.Join(configSyncDestinationNames, " | "))
	}
	opts.reference = positionals[0]
	return opts, nil
}

// reorderConfigRemoveArgs splits one argument list into the flags FlagSet can
// parse and the positionals it cannot. A `--flag=value` carries its own value; a
// flag registered with a string Value takes the next argument with it, which is
// what keeps `remove-model --layer project m1` parsing `project` as the layer
// rather than as a second reference.
func reorderConfigRemoveArgs(args []string, fs *flag.FlagSet) (flags, positionals []string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			// Everything after the conventional separator is a reference, which
			// is the only way to remove an entry literally named "--apply".
			positionals = append(positionals, args[i+1:]...)
			return flags, positionals
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)
			continue
		}
		name := strings.TrimLeft(arg, "-")
		if !strings.Contains(name, "=") {
			if f := fs.Lookup(name); f != nil {
				if _, takesValue := f.Value.(interface{ IsBoolFlag() bool }); !takesValue {
					if i+1 < len(args) {
						flags = append(flags, arg, args[i+1])
						i++
						continue
					}
				}
			}
		}
		flags = append(flags, arg)
	}
	return flags, positionals
}

// configRemoveModelJSON is the machine-readable form of `remove-model`.
// `roles` are the agent_models keys that point at the entry: the ones the dry run
// refuses over, and the ones --apply deletes with it.
type configRemoveModelJSON struct {
	SchemaVersion      int      `json:"schema_version"`
	Layer              string   `json:"layer"`
	Path               string   `json:"path"`
	Applied            bool     `json:"applied"`
	Reference          string   `json:"reference"`
	Model              string   `json:"model"`
	URL                string   `json:"url"`
	Cascade            bool     `json:"cascade"`
	Roles              []string `json:"roles"`
	Backup             *string  `json:"backup"`
	DroppedUnknownKeys []string `json:"dropped_unknown_keys"`
	Warnings           []string `json:"warnings"`
}

// runConfigRemoveModel implements
//
//	late config remove-model REFERENCE [--cascade] [--layer L] [--apply] [--json]
//
// REFERENCE is an entry's id, or its model name for the name-based configs
// GetModelForAgent still honors. Deleting an entry that `agent_models` still
// routes would leave a reference resolving to nothing, and
// Config.GetModelForAgent (config.go:1223-1245) then reports ok == false — the
// agent silently falls back to the global endpoint, which is precisely the
// quiet-wrong-state the plan calls the one rule to avoid. So the verb names the
// roles that reference it and refuses unless --cascade says to remove those
// routes too.
//
// Exit codes are the family's: 0 a dry run or a successful --apply, 1 nothing
// was written and the user has to act.
func runConfigRemoveModel(out, errOut io.Writer, args []string) int {
	opts, err := parseConfigRemoveArgs(args)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}

	env := configenv.Detect()
	path, layer, err := resolveConfigModelTarget(opts.layer)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	durability, persistent := syncDestinationFate(env, layer)
	if !persistent {
		fmt.Fprint(errOut, notDurableRefusal(env, layer, durability, notDurableWording{
			header:         fmt.Sprintf("Error: refusing to remove a model from the %s layer", layer),
			hostCommand:    fmt.Sprintf("late config remove-model %s --apply", opts.reference),
			workspaceOptIn: "re-run with --layer project",
		}))
		return 1
	}

	destination, err := readConfigModels(path)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	if err := appconfig.ValidateModelsEntryKeysAt(path); err != nil {
		fmt.Fprintf(errOut, "Error: refusing to write %s: %v\n", path, err)
		return 1
	}

	entry, found := appconfig.ModelForRef(destination, opts.reference)
	if !found {
		fmt.Fprintf(errOut, "Error: no model entry %q in %s (configured: %s)\n", opts.reference, describeConfigPath(path), configuredRefs(destination))
		return 1
	}
	roles := referencingRoles(destination, entry)
	if len(roles) > 0 && !opts.cascade {
		fmt.Fprintf(errOut, "Error: refusing to remove %q: %s still%s to it (%s -> %s).\n", opts.reference, pluralRoles(len(roles)), pluralRoutes(len(roles)), strings.Join(roles, ", "), entry.Reference())
		fmt.Fprintf(errOut, "  re-run with --cascade to drop those routes as well, or route them first with `late config add-model --for %s …`.\n", roles[0])
		return 1
	}

	staged := destination.Clone()
	staged.Models = removeModelEntry(staged.Models, entry)
	if len(roles) > 0 {
		for _, role := range roles {
			delete(staged.AgentModels, role)
		}
	}

	var warnings []string
	droppedKeys, probeErr := syncDroppedKeys(env, configLayerDocument{path: path, values: destinationValues(env, layer)})
	switch {
	case probeErr != "":
		warnings = append(warnings, fmt.Sprintf("warning: the unknown-key check was unavailable (%s); saving drops any key late does not declare", probeErr))
	case len(droppedKeys) > 0:
		warnings = append(warnings, fmt.Sprintf("warning: saving drops keys late does not know: %s", strings.Join(droppedKeys, ", ")))
	}
	if layer == string(configenv.LayerProject) {
		if count := configCredentialCount(configDocumentValues(staged)); count > 0 {
			warnings = append(warnings, fmt.Sprintf("this file will contain %d model key(s)", count))
		}
		warnings = append(warnings, syncGitGuard(env, path))
	}

	newPayload := func(applied bool, backup string) configRemoveModelJSON {
		payload := configRemoveModelJSON{
			SchemaVersion:      1,
			Layer:              layer,
			Path:               path,
			Applied:            applied,
			Reference:          entry.Reference(),
			Model:              entry.Model,
			URL:                entry.URL,
			Cascade:            opts.cascade,
			Roles:              roles,
			DroppedUnknownKeys: droppedKeys,
			Warnings:           warnings,
		}
		if payload.Roles == nil {
			payload.Roles = []string{}
		}
		if payload.DroppedUnknownKeys == nil {
			payload.DroppedUnknownKeys = []string{}
		}
		if payload.Warnings == nil {
			payload.Warnings = []string{}
		}
		if backup != "" {
			payload.Backup = &backup
		}
		return payload
	}

	printPreview := func() {
		fmt.Fprintf(out, "remove:  %s\n", entry.Reference())
		fmt.Fprintf(out, "model:   %s\n", entry.Model)
		fmt.Fprintf(out, "url:     %s\n", describeURL(entry.URL))
		fmt.Fprintf(out, "key:     %s\n", maskKey(entry.Key))
		if len(roles) > 0 {
			fmt.Fprintf(out, "routes:  %s (dropped with the entry)\n", strings.Join(roles, ", "))
		} else {
			fmt.Fprintln(out, "routes:  none")
		}
		fmt.Fprintf(out, "destination: %s (%s, %s)\n", path, layer, durability)
		for _, warning := range warnings {
			fmt.Fprintln(out, warning)
		}
	}

	if !opts.apply {
		if opts.asJSON {
			return writeConfigJSON(out, errOut, newPayload(false, ""))
		}
		printPreview()
		fmt.Fprintln(out, "re-run with --apply to write")
		return 0
	}
	if !opts.asJSON {
		printPreview()
	}
	if err := ensureConfigModelParent(path); err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	backup, notes, err := backupSyncDestination(path)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	if err := appconfig.SaveConfigTo(staged, path); err != nil {
		fmt.Fprintf(errOut, "Error: refusing to report success: writing %s failed: %v\n", path, err)
		return 1
	}
	if opts.asJSON {
		return writeConfigJSON(out, errOut, newPayload(true, backup))
	}
	for _, note := range notes {
		fmt.Fprintln(out, note)
	}
	fmt.Fprintf(out, "removed %s from %s\n", entry.Reference(), path)
	fmt.Fprintln(out, syncWhatDidNotChange(env, layer))
	return 0
}

// referencingRoles lists the agent_models keys whose value answers to this entry
// — by id, by Reference(), or by model name, because GetModelForAgent resolves
// agent_models values through both passes (config.go:1233-1243) and a route that
// only the second pass honors is still a route that would dangle. Sorted so the
// message and the --json array are stable across runs (map order is not).
func referencingRoles(cfg *appconfig.Config, entry appconfig.ModelSetting) []string {
	if cfg == nil || len(cfg.AgentModels) == 0 {
		return nil
	}
	var roles []string
	for role, ref := range cfg.AgentModels {
		if ref == "" {
			continue
		}
		if ref == entry.Reference() || (entry.ID != "" && ref == entry.ID) || (entry.Model != "" && ref == entry.Model) {
			roles = append(roles, role)
		}
	}
	sort.Strings(roles)
	return roles
}

// removeModelEntry returns the entries with this exact one dropped. Identity is
// url+model+id rather than index, because the caller resolved the entry through
// the id-then-name passes and must not guess which slice position that found;
// duplicates of the SAME endpoint collapse, which is what "removed" means for a
// config that already collapsed them semantically.
func removeModelEntry(models []appconfig.ModelSetting, entry appconfig.ModelSetting) []appconfig.ModelSetting {
	kept := make([]appconfig.ModelSetting, 0, len(models))
	for _, m := range models {
		if m.Model == entry.Model && m.URL == entry.URL && m.ID == entry.ID {
			continue
		}
		kept = append(kept, m)
	}
	return kept
}

// pluralRoles / pluralRoutes agree with the count they describe so the refusal
// reads like a sentence and not a template. pluralRoutes carries the verb AND
// its leading space ("the role still routes to it"), so a format string that
// calls it supplies neither — a literal "route" next to it renders
// "the role still route routes to it".
func pluralRoles(n int) string {
	if n == 1 {
		return "the role"
	}
	return "the roles"
}

func pluralRoutes(n int) string {
	if n == 1 {
		return " routes"
	}
	return " route"
}
