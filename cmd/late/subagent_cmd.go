package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"late/internal/common"
	appconfig "late/internal/config"
	"late/internal/helptext"
	"late/internal/pathutil"
	"late/internal/subagent"
)

func knownModelRefs(cfg *appconfig.Config) map[string]bool {
	if cfg == nil {
		return nil
	}
	refs := make(map[string]bool, len(cfg.Models)*2)
	for _, m := range cfg.Models {
		if m.ID != "" {
			refs[m.ID] = true
		}
		if m.Model != "" {
			refs[m.Model] = true
		}
	}
	return refs
}

func knownExternalToolNames(cfg *appconfig.Config) map[string]bool {
	if cfg == nil || len(cfg.EnabledExternalTools) == 0 {
		return nil
	}
	names := make(map[string]bool, len(cfg.EnabledExternalTools)*2)
	for raw := range cfg.EnabledExternalTools {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		names[raw] = true
		if sanitized := common.SanitizeToolName(raw); sanitized != "" {
			names[sanitized] = true
		}
	}
	return names
}

func handleSubagentCommand(args []string, appConfig *appconfig.Config) bool {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	code := runSubagentCommand(args, appConfig, cwd, os.Stdout, os.Stderr)
	if code != 0 {
		os.Exit(code)
	}
	return true
}

func runSubagentCommand(args []string, appConfig *appconfig.Config, cwd string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isSubagentHelpToken(args[0]) {
		printSubagentUsage(stdout)
		return 0
	}

	switch args[0] {
	case "list", "ls":
		if hasSubagentHelpFlag(args[1:]) {
			fmt.Fprintln(stdout, "Usage: late subagent list")
			return 0
		}
		return handleSubagentList(appConfig, cwd, stdout, stderr)
	case "show":
		if hasSubagentHelpFlag(args[1:]) {
			fmt.Fprintln(stdout, "Usage: late subagent show <name>")
			return 0
		}
		if len(args) < 2 {
			fmt.Fprintln(stderr, "Error: subagent name required")
			fmt.Fprintln(stderr, "Usage: late subagent show <name>")
			return 1
		}
		return handleSubagentShow(args[1], appConfig, cwd, stdout, stderr)
	case "init":
		if hasSubagentHelpFlag(args[1:]) {
			fmt.Fprintln(stdout, "Usage: late subagent init [--project] <name>")
			return 0
		}
		return handleSubagentInit(args[1:], cwd, stdout, stderr)
	case "validate":
		if hasSubagentHelpFlag(args[1:]) {
			fmt.Fprintln(stdout, "Usage: late subagent validate")
			return 0
		}
		return handleSubagentValidate(appConfig, cwd, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "Unknown subagent command: %s\n\n", args[0])
		printSubagentUsage(stderr)
		return 1
	}
}

func handleSubagentList(appConfig *appconfig.Config, cwd string, stdout, stderr io.Writer) int {
	reg, warnings := subagent.DiscoverDefault(cwd, knownModelRefs(appConfig), knownExternalToolNames(appConfig))
	specs := reg.All()

	tw := tabwriter.NewWriter(stdout, 0, 8, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSOURCE\tASYNC\tMODEL\tTOOLS")
	for _, s := range specs {
		asyncStr := "yes"
		if !s.Async {
			asyncStr = "no"
		}
		sourceStr := string(s.Source)
		if s.SourceName != "" {
			sourceStr += " (" + s.SourceName + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
			s.Name,
			sourceStr,
			asyncStr,
			effectiveSubagentModelLabel(appConfig, s),
			summarizeSubagentTools(s),
		)
	}
	_ = tw.Flush()

	printSubagentWarnings(warnings, stderr)
	return 0
}

func handleSubagentShow(name string, appConfig *appconfig.Config, cwd string, stdout, stderr io.Writer) int {
	reg, warnings := subagent.DiscoverDefault(cwd, knownModelRefs(appConfig), knownExternalToolNames(appConfig))
	printSubagentWarnings(warnings, stderr)

	spec, ok := reg.Get(name)
	if !ok {
		fmt.Fprintf(stderr, "Error: subagent %q not found\n", name)
		return 1
	}

	maxTurns := "default"
	if spec.MaxTurns > 0 {
		maxTurns = fmt.Sprintf("%d", spec.MaxTurns)
	}
	fmt.Fprintf(stdout, "Name:        %s\n", spec.Name)
	fmt.Fprintf(stdout, "Source:      %s\n", spec.Source)
	fmt.Fprintf(stdout, "Path:        %s\n", spec.SourcePath)
	fmt.Fprintf(stdout, "Description: %s\n", spec.Description)
	fmt.Fprintf(stdout, "Async:       %v\n", spec.Async)
	fmt.Fprintf(stdout, "Max Turns:   %s\n", maxTurns)
	fmt.Fprintf(stdout, "Model:       %s\n", effectiveSubagentModelLabel(appConfig, spec))
	fmt.Fprintf(stdout, "Tools:       %s\n", summarizeSubagentTools(spec))
	if len(spec.DisallowedTools) > 0 {
		fmt.Fprintf(stdout, "Disallowed:  %s\n", strings.Join(spec.DisallowedTools, ", "))
	}
	fmt.Fprintln(stdout, "\n---")
	fmt.Fprintln(stdout, spec.SystemPrompt)
	return 0
}

func handleSubagentInit(args []string, cwd string, stdout, stderr io.Writer) int {
	projectScope := false
	var name string
	for _, arg := range args {
		switch arg {
		case "--project", "-project", "--local", "-local":
			projectScope = true
		default:
			if strings.HasPrefix(arg, "-") {
				fmt.Fprintf(stderr, "Error: unknown flag %q\n", arg)
				fmt.Fprintln(stderr, "Usage: late subagent init [--project] <name>")
				return 1
			}
			if name != "" {
				fmt.Fprintf(stderr, "Error: unexpected extra argument %q\n", arg)
				fmt.Fprintln(stderr, "Usage: late subagent init [--project] <name>")
				return 1
			}
			name = arg
		}
	}

	if name == "" {
		fmt.Fprintln(stderr, "Error: subagent name required")
		fmt.Fprintln(stderr, "Usage: late subagent init [--project] <name>")
		return 1
	}

	if err := subagent.ValidateName(name); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	if builtIns, err := subagent.BuiltInSpecs(); err == nil {
		for _, b := range builtIns {
			if b.Name == name {
				fmt.Fprintf(stderr, "Error: %q is a reserved built-in subagent and cannot be overridden\n", name)
				return 1
			}
		}
	}

	var targetDir string
	if projectScope {
		dirs := subagent.ResolveProjectSubagentsDirs(cwd)
		if len(dirs) > 0 {
			targetDir = dirs[0]
		} else {
			targetDir = filepath.Join(cwd, ".late", "subagents")
		}
	} else {
		dir, err := pathutil.LateSubagentsDir()
		if err != nil {
			fmt.Fprintf(stderr, "Error resolving user subagents directory: %v\n", err)
			return 1
		}
		targetDir = dir
	}

	targetPath := filepath.Join(targetDir, name+".md")
	if _, err := os.Stat(targetPath); err == nil {
		fmt.Fprintf(stderr, "Error: subagent file already exists: %s\n", targetPath)
		return 1
	}

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		fmt.Fprintf(stderr, "Error creating directory %s: %v\n", targetDir, err)
		return 1
	}

	if err := os.WriteFile(targetPath, []byte(subagent.TemplateMarkdown(name)), 0o644); err != nil {
		fmt.Fprintf(stderr, "Error writing subagent template %s: %v\n", targetPath, err)
		return 1
	}

	fmt.Fprintf(stdout, "Created subagent template: %s\n", targetPath)
	return 0
}

func handleSubagentValidate(appConfig *appconfig.Config, cwd string, stdout, stderr io.Writer) int {
	reg, warnings := subagent.DiscoverDefault(cwd, knownModelRefs(appConfig), knownExternalToolNames(appConfig))
	hasError := false
	for _, w := range warnings {
		kind := "WARN"
		if w.IsError {
			kind = "ERROR"
			hasError = true
		}
		loc := w.Path
		if loc == "" {
			loc = w.Subagent
		}
		fmt.Fprintf(stderr, "[%s] %s: %s\n", kind, loc, w.Message)
	}
	fmt.Fprintf(stdout, "Validated %d active subagent(s) with %d warning(s).\n", len(reg.All()), len(warnings))
	if hasError {
		return 1
	}
	return 0
}

// subagentSynopsis is subagent's headline line. It stays at column 0 — a
// synopsis is a headline, not a row — and says `Usage:` with a capital U because
// that is what the rest of the binary says.
const subagentSynopsis = "Usage: late subagent <command> [args...]"

// subagentRows is the verb table: every verb runSubagentCommand dispatches, in
// dispatch order, with the name cell spelled the way the user types it (so
// `list | ls` keeps both forms rather than being normalised to one).
//
// The column these descriptions start at is not a width counted here. This block
// used to pad its descriptions to column 47 while every other help surface in
// the binary aligned at helptext.DescColumn, so `late subagent` was a misaligned
// table; it now goes through the same renderer as the root `Commands:` block,
// help.go's commandRows entries for this family, and `late config`'s verb list,
// which makes them agree by construction.
var subagentRows = []helptext.Row{
	{Name: "list | ls", Desc: "List active subagents"},
	{Name: "show <name>", Desc: "Show resolved metadata and system prompt"},
	{Name: "init [--project] <name>", Desc: "Create a starter subagent .md template"},
	{Name: "validate", Desc: "Validate discovered subagent files"},
}

// printSubagentUsage prints the synopsis and one row per verb. Its stream
// follows the reason it is called: stdout for `-h`/no args (help was asked for,
// so it is not an error) and stderr after "Unknown subagent command", where the
// list is what makes the mistake self-correcting.
func printSubagentUsage(w io.Writer) {
	fmt.Fprintln(w, subagentSynopsis)
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Commands:")
	helptext.WriteRows(w, subagentRows)
}

func printSubagentWarnings(warnings []subagent.LoadWarning, stderr io.Writer) {
	for _, w := range warnings {
		loc := w.Path
		if loc == "" {
			loc = w.Subagent
		}
		fmt.Fprintf(stderr, "Warning (%s): %s\n", loc, w.Message)
	}
}

func effectiveSubagentModelLabel(appConfig *appconfig.Config, spec subagent.Spec) string {
	if appConfig != nil {
		if setting, ok := appConfig.GetModelForAgent(spec.Name); ok {
			return setting.Model + " (agent_models)"
		}
	}
	if spec.Model != "" {
		if appConfig != nil {
			if setting, ok := appConfig.GetModelByRef(spec.Model); ok {
				return fmt.Sprintf("%s (frontmatter: %s)", setting.Model, spec.Model)
			}
		}
		return spec.Model + " (frontmatter)"
	}
	if appConfig != nil {
		resolved := appconfig.ResolveSubagentSettings(appConfig, appconfig.ResolveOpenAISettings(appConfig))
		if resolved.Model != "" {
			return resolved.Model
		}
	}
	return "default"
}

func summarizeSubagentTools(spec subagent.Spec) string {
	if !spec.ToolsSpecified {
		return "default read-only"
	}
	if len(spec.Tools) == 0 {
		return "none"
	}
	return strings.Join(spec.Tools, ", ")
}

func isSubagentHelpToken(arg string) bool {
	return arg == "-h" || arg == "--help" || arg == "help"
}

func hasSubagentHelpFlag(args []string) bool {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}
