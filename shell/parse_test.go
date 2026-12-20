package shell

import (
	"strings"
	"testing"
	"time"
)

func firstCommand(t *testing.T, seq *Sequence) *Command {
	t.Helper()
	if len(seq.Items) != 1 {
		t.Fatalf("sequence has %d items, want 1", len(seq.Items))
	}
	cmd, ok := seq.Items[0].Node.(*Command)
	if !ok {
		t.Fatalf("node is %T, want *Command", seq.Items[0].Node)
	}
	return cmd
}

func commandValues(cmd *Command) []string {
	out := make([]string, len(cmd.Words))
	for i, word := range cmd.Words {
		out[i] = word.Value
	}
	return out
}

func TestParseWordsQuotesAndEscapes(t *testing.T) {
	seq, err := Parse(`echo "hello world" a^&b C:\tmp\file.txt`)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	cmd := firstCommand(t, seq)
	got := commandValues(cmd)
	want := []string{"echo", "hello world", "a&b", `C:\tmp\file.txt`}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("words = %q, want %q", got, want)
	}
	if cmd.Words[1].Raw != `"hello world"` {
		t.Fatalf("quoted raw = %q", cmd.Words[1].Raw)
	}
	if cmd.Words[2].Raw != "a&b" {
		t.Fatalf("caret raw = %q, want a&b", cmd.Words[2].Raw)
	}
}

func TestParseOperatorsPipelinesAndGroups(t *testing.T) {
	seq, err := Parse(`a & b && c || d`)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(seq.Items) != 4 {
		t.Fatalf("items = %d, want 4", len(seq.Items))
	}
	wantOps := []string{"", "&", "&&", "||"}
	for i, item := range seq.Items {
		if item.Op != wantOps[i] {
			t.Fatalf("item %d op = %q, want %q", i, item.Op, wantOps[i])
		}
		cmd, ok := item.Node.(*Command)
		if !ok || len(cmd.Words) != 1 {
			t.Fatalf("item %d node = %#v", i, item.Node)
		}
	}

	seq, err = Parse(`a | b | c`)
	if err != nil {
		t.Fatalf("Parse pipeline: %v", err)
	}
	pipe, ok := seq.Items[0].Node.(*Pipeline)
	if !ok {
		t.Fatalf("pipeline node = %T", seq.Items[0].Node)
	}
	if len(pipe.Stages) != 3 {
		t.Fatalf("pipeline stages = %d, want 3", len(pipe.Stages))
	}

	seq, err = Parse(`(a & b) > out.txt`)
	if err != nil {
		t.Fatalf("Parse group: %v", err)
	}
	group, ok := seq.Items[0].Node.(*Group)
	if !ok {
		t.Fatalf("group node = %T", seq.Items[0].Node)
	}
	if len(group.Seq.Items) != 2 {
		t.Fatalf("group items = %d, want 2", len(group.Seq.Items))
	}
	if len(group.Redirs) != 1 || group.Redirs[0].Kind != ">" || group.Redirs[0].Target != "out.txt" {
		t.Fatalf("group redirs = %#v", group.Redirs)
	}
}

func TestParseRedirections(t *testing.T) {
	cases := []struct {
		line   string
		kind   string
		handle int
		target string
		dup    int
	}{
		{line: `echo done > out.txt`, kind: ">", handle: 1, target: "out.txt"},
		{line: `echo done >> out.txt`, kind: ">>", handle: 1, target: "out.txt"},
		{line: `echo done 2> err.txt`, kind: ">", handle: 2, target: "err.txt"},
		{line: `echo done 2>> err.txt`, kind: ">>", handle: 2, target: "err.txt"},
		{line: `echo done < in.txt`, kind: "<", handle: 0, target: "in.txt"},
		{line: `echo done 2>&1`, kind: "dup", handle: 2, dup: 1},
		{line: `echo done 1>&2`, kind: "dup", handle: 1, dup: 2},
	}
	for _, tc := range cases {
		t.Run(tc.line, func(t *testing.T) {
			seq, err := Parse(tc.line)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			cmd := firstCommand(t, seq)
			if len(cmd.Redirs) != 1 {
				t.Fatalf("redirs = %#v", cmd.Redirs)
			}
			redir := cmd.Redirs[0]
			if redir.Kind != tc.kind || redir.Handle != tc.handle {
				t.Fatalf("redir = %#v, want kind=%q handle=%d", redir, tc.kind, tc.handle)
			}
			if tc.kind == "dup" {
				if redir.TargetHandle != tc.dup {
					t.Fatalf("dup target = %d, want %d", redir.TargetHandle, tc.dup)
				}
			} else if redir.Target != tc.target {
				t.Fatalf("target = %q, want %q", redir.Target, tc.target)
			}
		})
	}
}

func TestParseCommentsAndAtPrefix(t *testing.T) {
	for _, line := range []string{`rem echo hidden & echo nope`, `:: echo hidden`, `@echo visible`} {
		seq, err := Parse(line)
		if err != nil {
			t.Fatalf("Parse(%q): %v", line, err)
		}
		if strings.HasPrefix(line, "rem") || strings.HasPrefix(line, "::") {
			if len(seq.Items) != 0 {
				t.Fatalf("Parse(%q) items = %d, want none", line, len(seq.Items))
			}
		} else {
			cmd := firstCommand(t, seq)
			if got := commandValues(cmd); len(got) != 2 || got[0] != "echo" || got[1] != "visible" {
				t.Fatalf("Parse(%q) words = %q", line, got)
			}
		}
	}
}

func TestParseUnsupportedAndMalformed(t *testing.T) {
	bad := []string{
		`echo "unterminated`,
		`echo trailing ^`,
		`echo hi |`,
		`echo hi >`,
		`echo hi 2>`,
		`echo hi 0> out.txt`,
		`echo hi 2>&0`,
		`echo hi 1>&1`,
		`echo hi 2>>&1`,
		`(echo hi`,
	}
	for _, line := range bad {
		if _, err := Parse(line); err == nil {
			t.Errorf("Parse(%q) succeeded, want an error", line)
		}
	}
}

func TestExpandLineParseTimeAndDynamicValues(t *testing.T) {
	env := newEnvSet([]string{
		`FOO=bar`,
		`LOOP=%CD%`,
		`TEMP=C:\container\temp`,
	})
	ctx := newExpandContext(env, `C:\box`, 7)
	ctx.now = func() time.Time { return time.Date(2024, 3, 5, 6, 7, 8, 0, time.UTC) }
	ctx.random = func() int { return 1234 }

	cases := []struct {
		line string
		want string
	}{
		{`echo %FOO%`, `echo bar`},
		{`echo %NOPE%`, `echo %NOPE%`},
		{`echo %CD%|%ERRORLEVEL%`, `echo C:\box|7`},
		{`echo %DATE%|%TIME%|%RANDOM%`, `echo 03/05/2024|06:07:08.00|1234`},
		{`echo %LOOP%`, `echo %CD%`},
		{`echo %%`, `echo %%`},
		{`echo %FOO`, `echo %FOO`},
	}
	for _, tc := range cases {
		if got := ExpandLine(tc.line, ctx); got != tc.want {
			t.Errorf("ExpandLine(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}

func TestExpandLineDoesNotRescan(t *testing.T) {
	env := newEnvSet([]string{`X=old`, `Y=%X%`})
	ctx := newExpandContext(env, `C:\box`, 0)
	if got := ExpandLine(`set X=new & echo %X%`, ctx); got != `set X=new & echo old` {
		t.Fatalf("parse-time expansion = %q", got)
	}
	if got := ExpandLine(`echo %Y%`, ctx); got != `echo %X%` {
		t.Fatalf("an expanded value was rescanned: %q", got)
	}
}
