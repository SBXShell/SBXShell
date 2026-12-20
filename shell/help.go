package shell

import (
	"fmt"
	"io"
	"strings"
)

type builtinFunc func(s *session, args []string, ioCtx cmdIO) int

type builtin struct {
	Name    string
	Aliases []string
	Usage   string
	Summary string
	Notes   []string
	Run     builtinFunc
}

func builtins() []*builtin {
	return []*builtin{
		{
			Name: "cd", Aliases: []string{"chdir"}, Usage: "cd [/d] [PATH]",
			Summary: "Print or change the current directory.",
			Notes: []string{
				"/d is accepted. A drive-qualified path switches drives even without /d.",
				"No argument prints the current directory.",
			},
			Run: cdBuiltin,
		},
		{
			Name: "dir", Usage: "dir [pattern...] [/a[[:]attrs]] [/b] [/d] [/l] [/o[[:]sort]] [/s] [/w]",
			Summary: "List files and directories.",
			Notes: []string{
				"Wildcards use * and ?. /b is one entry per line; /d is bare; /l lower-cases; /w is wide.",
				"/a filters attributes and /o selects the sort order. /s includes subdirectories.",
				"Unsupported: /p, /q, /r, /x, /t, /n, /c, /4. DIRCMD is not applied.",
			},
			Run: dirBuiltin,
		},
		{
			Name: "type", Usage: "type FILE...",
			Summary: "Write file bytes to stdout.", Run: typeBuiltin,
		},
		{
			Name: "copy", Usage: "copy [/y|-y] [/b] SRC... DST",
			Summary: "Copy files.",
			Notes: []string{
				"Wildcards expand against the current directory. COPYCMD may preset /y or -y.",
				"Overwriting an existing destination without /y fails; there are no prompts.",
				"Unsupported: + concatenation, /a, /v, /n, /z, /l, /d.",
			},
			Run: copyBuiltin,
		},
		{
			Name: "move", Usage: "move [/y|-y] SRC... DST",
			Summary: "Move files or directories.",
			Notes: []string{
				"Overwriting an existing destination without /y fails.",
				"Renames on one volume and copies then deletes across volumes.",
			},
			Run: moveBuiltin,
		},
		{
			Name: "del", Aliases: []string{"erase"}, Usage: "del [/q] [/s] [/f] [/a[[:]attrs]] NAME...",
			Summary: "Delete files.",
			Notes: []string{
				"Destructive wildcards and /s require /q. There are no prompts.",
				"/f clears read-only and /a filters attributes. /p is not supported.",
			},
			Run: delBuiltin,
		},
		{
			Name: "mkdir", Aliases: []string{"md"}, Usage: "mkdir PATH...",
			Summary: "Create directories.", Run: mkdirBuiltin,
		},
		{
			Name: "rmdir", Aliases: []string{"rd"}, Usage: "rmdir [/s] [/q] PATH...",
			Summary: "Remove directories.",
			Notes: []string{
				"Recursive removal requires /q. There are no prompts.",
			},
			Run: rmdirBuiltin,
		},
		{
			Name: "set", Usage: "set | set NAME=VALUE | set \"NAME=VALUE\" | set NAME= | set PREFIX",
			Summary: "Show or change environment variables.",
			Notes: []string{
				"Names are case-insensitive. With no argument, variables are listed sorted.",
				"set NAME= clears the variable. No /a, /p, or delayed expansion.",
				"TEMP, TMP, and LOCALAPPDATA are owned by MXC and cannot be changed.",
			},
			Run: setBuiltin,
		},
		{
			Name: "path", Usage: "path [DIRS]",
			Summary: "Print or replace PATH.", Run: pathBuiltin,
		},
		{
			Name: "echo", Usage: "echo [TEXT] | echo. | echo on|off",
			Summary: "Print text, a blank line, or report echo state.",
			Notes: []string{
				"echo. prints a blank line. echo with no argument reports on or off.",
				"echo on/off is accepted, but this shell does not echo commands.",
			},
			Run: echoBuiltin,
		},
		{
			Name: "ver", Usage: "ver",
			Summary: "Report the Windows and shell versions.", Run: verBuiltin,
		},
		{
			Name: "exit", Usage: "exit [/b] [N]",
			Summary: "End the shell.",
			Notes: []string{
				"exit /b is accepted at the interactive shell level; there is no batch script context.",
			},
			Run: exitBuiltin,
		},
		{
			Name: "help", Usage: "help [COMMAND] | COMMAND /?",
			Summary: "Show help for the shell or one command.", Run: helpBuiltin,
		},
		{
			Name: "rem", Usage: "rem ...",
			Summary: "Comment to end of line.", Run: remBuiltin,
		},
	}
}

func lookupBuiltin(name string) *builtin {
	for _, b := range builtins() {
		if strings.EqualFold(name, b.Name) {
			return b
		}
		for _, a := range b.Aliases {
			if strings.EqualFold(name, a) {
				return b
			}
		}
	}
	return nil
}

func commandList() string {
	var parts []string
	for _, b := range builtins() {
		names := append([]string{b.Name}, b.Aliases...)
		parts = append(parts, strings.Join(names, "/"))
	}
	return strings.Join(parts, " ")
}

const (
	agentSyntax         = `%VAR%  "quotes"  ^escape  | > >> < 2>&1  & && ||`
	agentRead           = `dir /b [path], dir /b /s, type FILE`
	agentWrite          = `echo TEXT > FILE, copy /y SRC DST, move /y SRC DST, mkdir DIR`
	agentRemove         = `del /q FILE, rmdir /s /q DIR`
	agentHelp           = `help [COMMAND], COMMAND /?`
	agentLimits         = "no prompts (use /y, /q); no .bat/.cmd direct; no if/for/call/goto,\n        set /a, set /p, setlocal, pushd/popd, start, pause; no delayed\n        expansion or %VAR% substring/substitution; one line per command\n        (max 16000 characters)"
	agentExact          = `cmd /c ...`
	agentDenials        = `hints by default; optional transient capture report; no capture files are kept; grant reminders on access-denied or process-initialization failures`
	agentDenialsHints   = `hints only; no capture files; grant reminders on access-denied or process-initialization failures`
	agentDenialsCapture = `capture report; MXC records denials, the host prints a transient report, and no capture files are kept`
)

// DenialsSummary describes the configured denial diagnostics for the startup
// help block.
func DenialsSummary(mode string) string {
	if mode == "capture" {
		return agentDenialsCapture
	}
	return agentDenialsHints
}

func wrapLabeled(label, value string, width int) string {
	prefix := label + ": "
	words := strings.Fields(value)
	if len(words) == 0 {
		return prefix
	}
	var lines []string
	cur := prefix
	indent := strings.Repeat(" ", len(prefix))
	for _, word := range words {
		if len(cur) > len(prefix) && len(cur)+1+len(word) > width {
			lines = append(lines, cur)
			cur = indent + word
		} else {
			if len(cur) > len(prefix) {
				cur += " "
			}
			cur += word
		}
	}
	lines = append(lines, cur)
	return strings.Join(lines, "\n")
}

func startupBlock(opts StartupOptions) string {
	version := opts.Version
	if version == "" {
		version = "dev"
	}
	backend := opts.Backend
	if backend == "" {
		backend = "MXC"
	}
	denials := opts.Denials
	if denials == "" {
		denials = agentDenials
	}
	var b strings.Builder
	fmt.Fprintf(&b, "sbxshell %s - self-contained cmd-compatible shell (%s)\n", version, backend)
	fmt.Fprintf(&b, "cwd: %s\n", opts.Cwd)
	if len(opts.Grants) > 0 {
		fmt.Fprintf(&b, "grants: %s\n", strings.Join(opts.Grants, "; "))
	} else {
		b.WriteString("grants: (none)\n")
	}
	if len(opts.ReadOnly) > 0 {
		fmt.Fprintf(&b, "read-only: %s\n", strings.Join(opts.ReadOnly, "; "))
	}
	b.WriteString(wrapLabeled("commands", commandList(), 78))
	b.WriteByte('\n')
	fmt.Fprintf(&b, "syntax: %s\n", agentSyntax)
	fmt.Fprintf(&b, "read:   %s\n", agentRead)
	fmt.Fprintf(&b, "write:  %s\n", agentWrite)
	fmt.Fprintf(&b, "remove: %s\n", agentRemove)
	fmt.Fprintf(&b, "help:   %s\n", agentHelp)
	fmt.Fprintf(&b, "limits: %s\n", agentLimits)
	fmt.Fprintf(&b, "exact cmd/batch behavior: %s\n", agentExact)
	fmt.Fprintf(&b, "denials: %s\n", denials)
	for _, w := range opts.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	return b.String()
}

// StartupHelp returns the once-per-invocation agent help block.
func StartupHelp(opts StartupOptions) string {
	return startupBlock(opts)
}

func writeBuiltinHelp(w io.Writer, b *builtin) {
	fmt.Fprintf(w, "%s\n", b.Usage)
	if b.Summary != "" {
		fmt.Fprintf(w, "  %s\n", b.Summary)
	}
	for _, n := range b.Notes {
		fmt.Fprintf(w, "  %s\n", n)
	}
}

func fullHelp(version, cwd string) string {
	if version == "" {
		version = "dev"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "sbxshell %s - self-contained cmd-compatible shell\n", version)
	fmt.Fprintf(&b, "cwd: %s\n", cwd)
	b.WriteString(wrapLabeled("commands", commandList(), 78))
	b.WriteByte('\n')
	fmt.Fprintf(&b, "syntax: %s\n", agentSyntax)
	fmt.Fprintf(&b, "read:   %s\n", agentRead)
	fmt.Fprintf(&b, "write:  %s\n", agentWrite)
	fmt.Fprintf(&b, "remove: %s\n", agentRemove)
	fmt.Fprintf(&b, "help:   %s\n", agentHelp)
	fmt.Fprintf(&b, "limits: %s\n", agentLimits)
	fmt.Fprintf(&b, "exact cmd/batch behavior: %s\n", agentExact)
	fmt.Fprintf(&b, "denials: %s\n", agentDenials)
	b.WriteString("\nCommand reference:\n")
	for _, cmd := range builtins() {
		names := append([]string{cmd.Name}, cmd.Aliases...)
		fmt.Fprintf(&b, "\n%s\n", strings.Join(names, "/"))
		fmt.Fprintf(&b, "  usage: %s\n", cmd.Usage)
		if cmd.Summary != "" {
			fmt.Fprintf(&b, "  %s\n", cmd.Summary)
		}
		for _, n := range cmd.Notes {
			fmt.Fprintf(&b, "  %s\n", n)
		}
	}
	return b.String()
}
