package main

import (
	"fmt"
	"strings"

	"github.com/alecthomas/kong"
)

// commandSection groups top-level CLI commands in `hotbed --help`.
// Order here defines the display order regardless of whether a command is
// hand-written in cli or generated from hotbed.proto.
type commandSection struct {
	title    string
	commands []string
}

var topLevelSections = []commandSection{
	{
		title:    "Core workflow",
		commands: []string{"session", "run", "shell", "sync", "pull", "ps", "output", "logs", "poll", "workspace"},
	},
	{
		title:    "Command control",
		commands: []string{"stop", "pause", "resume", "start", "detach", "send"},
	},
	{
		title:    "Debugging & profiling",
		commands: []string{"inspect", "sample", "samples", "trace", "profile", "bench", "diagnostics", "call"},
	},
	{
		title:    "Projects, bases & CI",
		commands: []string{"project", "repo", "step", "freshen", "schedule", "ci", "falsim", "on-failure"},
	},
	{
		title:    "Collaboration & knowledge",
		commands: []string{"board", "question", "review", "memory", "skills", "agent", "issue"},
	},
	{
		title:    "Cluster & infrastructure",
		commands: []string{"nodes", "node", "cloud", "sandbox", "config", "placements", "events", "daemon-logs", "snapshot", "system"},
	},
	{
		title:    "Account, auth & admin",
		commands: []string{"login", "logout", "whoami", "token", "org", "d7", "auth", "admin", "api", "ui"},
	},
	{
		title:    "Local host & CLI",
		commands: []string{"daemon", "worker", "mcp", "upgrade", "version"},
	},
}

// helpPrinter renders compact, non-expanded grouped help for the top-level CLI
// and command groups, and delegates leaf commands to Kong's DefaultHelpPrinter
// so full arguments, flags, defaults, and environment variables are preserved.
func helpPrinter(options kong.HelpOptions, ctx *kong.Context) error {
	selected := ctx.Selected()
	if selected == nil {
		return printTopLevelHelp(options, ctx)
	}
	if hasVisibleSubcommands(selected) {
		return printGroupHelp(options, ctx, selected)
	}
	return kong.DefaultHelpPrinter(options, ctx)
}

func hasVisibleSubcommands(n *kong.Node) bool {
	for _, ch := range n.Children {
		if ch.Type == kong.CommandNode && !ch.Hidden {
			return true
		}
	}
	return false
}

func printTopLevelHelp(options kong.HelpOptions, ctx *kong.Context) error {
	app := ctx.Model
	var b strings.Builder

	fmt.Fprintf(&b, "Usage: %s <command> [flags]\n", app.Name)
	if app.Help != "" {
		b.WriteByte('\n')
		b.WriteString(strings.TrimSpace(app.Help))
		b.WriteByte('\n')
	}

	writeGlobalFlags(&b, options, app.Flags)

	byName := make(map[string]*kong.Node, len(app.Children))
	var all []*kong.Node
	for _, ch := range app.Children {
		if ch.Type != kong.CommandNode || ch.Hidden {
			continue
		}
		byName[ch.Name] = ch
		all = append(all, ch)
	}

	// Compute one column width across every section so all descriptions align.
	colWidth := 0
	for _, ch := range all {
		if w := len(commandLabel(ch)); w > colWidth {
			colWidth = w
		}
	}

	seen := make(map[string]bool, len(all))
	for _, sec := range topLevelSections {
		var rows []*kong.Node
		for _, name := range sec.commands {
			if ch, ok := byName[name]; ok {
				rows = append(rows, ch)
				seen[name] = true
			}
		}
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s:\n", sec.title)
		writeCompactRows(&b, rows, colWidth)
	}

	var extra []*kong.Node
	for _, ch := range all {
		if !seen[ch.Name] {
			extra = append(extra, ch)
		}
	}
	if len(extra) > 0 {
		b.WriteString("\nOther commands:\n")
		writeCompactRows(&b, extra, colWidth)
	}

	fmt.Fprintf(&b, "\nRun \"%s <command> --help\" for more information on a command.\n", app.Name)
	_, err := fmt.Fprint(ctx.Stdout, b.String())
	return err
}

func printGroupHelp(options kong.HelpOptions, ctx *kong.Context, cmd *kong.Node) error {
	app := ctx.Model
	var b strings.Builder

	fmt.Fprintf(&b, "Usage: %s %s <command> [flags]\n", app.Name, cmd.Path())
	if cmd.Help != "" {
		b.WriteByte('\n')
		b.WriteString(strings.TrimSpace(cmd.Help))
		b.WriteByte('\n')
	}
	if cmd.Detail != "" {
		b.WriteByte('\n')
		b.WriteString(strings.TrimSpace(cmd.Detail))
		b.WriteByte('\n')
	}

	var children []*kong.Node
	colWidth := 0
	for _, ch := range cmd.Children {
		if ch.Type != kong.CommandNode || ch.Hidden {
			continue
		}
		children = append(children, ch)
		if w := len(commandLabel(ch)); w > colWidth {
			colWidth = w
		}
	}
	if len(children) > 0 {
		b.WriteString("\nCommands:\n")
		writeCompactRows(&b, children, colWidth)
	}

	var flags []*kong.Flag
	for _, group := range cmd.AllFlags(true) {
		flags = append(flags, group...)
	}
	writeGlobalFlags(&b, options, flags)

	fmt.Fprintf(&b, "\nRun \"%s %s <command> --help\" for more information on a subcommand.\n", app.Name, cmd.Path())
	_, err := fmt.Fprint(ctx.Stdout, b.String())
	return err
}

func commandLabel(n *kong.Node) string {
	if len(n.Aliases) == 0 {
		return n.Name
	}
	return fmt.Sprintf("%s (%s)", n.Name, strings.Join(n.Aliases, ", "))
}

func writeCompactRows(b *strings.Builder, nodes []*kong.Node, colWidth int) {
	if colWidth < 12 {
		colWidth = 12
	}
	const maxWidth = 96
	indent := 2 + colWidth + 2
	descWidth := max(maxWidth-indent, 40)
	pad := strings.Repeat(" ", indent)
	for _, n := range nodes {
		label := commandLabel(n)
		desc := conciseSummary(n.Help)
		lines := wrapText(desc, descWidth)
		if len(lines) == 0 {
			fmt.Fprintf(b, "  %s\n", label)
			continue
		}
		fmt.Fprintf(b, "  %-*s  %s\n", colWidth, label, lines[0])
		for _, cont := range lines[1:] {
			fmt.Fprintf(b, "%s%s\n", pad, cont)
		}
	}
}

func writeGlobalFlags(b *strings.Builder, options kong.HelpOptions, flags []*kong.Flag) {
	var visible []*kong.Flag
	colWidth := 0
	for _, f := range flags {
		if f.Hidden {
			continue
		}
		visible = append(visible, f)
		if w := len(formatFlagName(f)); w > colWidth {
			colWidth = w
		}
	}
	if len(visible) == 0 {
		return
	}
	vf := options.ValueFormatter
	if vf == nil {
		vf = kong.DefaultHelpValueFormatter
	}
	b.WriteString("\nFlags:\n")
	for _, f := range visible {
		fmt.Fprintf(b, "  %-*s  %s\n", colWidth, formatFlagName(f), vf(f.Value))
	}
}

func formatFlagName(f *kong.Flag) string {
	var s string
	if f.Short != 0 {
		s = fmt.Sprintf("-%c, --%s", f.Short, f.Name)
	} else {
		s = fmt.Sprintf("    --%s", f.Name)
	}
	if !f.IsBool() {
		s += "=" + f.FormatPlaceHolder()
	}
	return s
}

// conciseSummary collapses multi-line whitespace and takes the first sentence
// when a command's full help paragraph is long, keeping command listings
// scannable while `hotbed <command> --help` still prints the full text.
func conciseSummary(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= 105 {
		return s
	}
	// Take the first sentence if it ends cleanly after a reasonable prefix.
	for i := 24; i < len(s)-1; i++ {
		if s[i] == '.' && s[i+1] == ' ' {
			return s[:i+1]
		}
	}
	return s
}

func wrapText(s string, width int) []string {
	words := strings.Fields(s)
	if len(words) == 0 {
		return nil
	}
	var lines []string
	cur := words[0]
	for _, w := range words[1:] {
		if len(cur)+1+len(w) > width {
			lines = append(lines, cur)
			cur = w
		} else {
			cur += " " + w
		}
	}
	lines = append(lines, cur)
	return lines
}

// isMissingSubcommand reports whether Kong rejected a bare command group
// invocation because no subcommand was supplied (e.g. `hotbed node`), with no
// unexpected arguments or unknown flags.
func isMissingSubcommand(kctx *kong.Context, err error) bool {
	if kctx == nil || err == nil {
		return false
	}
	sel := kctx.Selected()
	if sel == nil || !hasVisibleSubcommands(sel) {
		return false
	}
	return strings.HasPrefix(err.Error(), "expected one of ")
}
