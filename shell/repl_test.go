package shell

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

type fakeRunner struct {
	calls   []Request
	results []Result
	errs    []error
	index   int
}

func (f *fakeRunner) Run(ctx context.Context, req Request) (Result, error) {
	f.calls = append(f.calls, req)
	i := f.index
	f.index++
	if i < len(f.errs) && f.errs[i] != nil {
		return Result{}, f.errs[i]
	}
	if i < len(f.results) {
		return f.results[i], nil
	}
	return Result{State: State{Cwd: req.Cwd, Env: req.Env, ErrorLevel: req.ErrorLevel}}, nil
}

type allowAllPolicy struct{}

func (allowAllPolicy) AllowsDir(string) bool { return true }

type onlyPolicy map[string]bool

func (p onlyPolicy) AllowsDir(path string) bool { return p[path] }

func TestRunREPLBannerRouting(t *testing.T) {
	opts := func(interactive, banner bool, out, errOut *bytes.Buffer) ReplOptions {
		return ReplOptions{
			In:          strings.NewReader(""),
			Out:         out,
			Err:         errOut,
			Interactive: interactive,
			Banner:      banner,
			Startup: StartupOptions{
				Version: "test-version",
				Backend: "MXC",
				Cwd:     `C:\box`,
				Grants:  []string{`C:\box`},
				Denials: "hints only; no capture files",
			},
			Initial: State{Cwd: `C:\box`, Env: []string{`A=1`}},
		}
	}

	for _, tc := range []struct {
		name        string
		interactive bool
		banner      bool
		wantOut     bool
		wantErr     bool
	}{
		{name: "noninteractive banner goes to stderr", interactive: false, banner: true, wantErr: true},
		{name: "interactive banner goes to stdout", interactive: true, banner: true, wantOut: true},
		{name: "banner disabled", interactive: true, banner: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if _, err := RunREPL(context.Background(), &fakeRunner{}, opts(tc.interactive, tc.banner, &out, &errOut)); err != nil {
				t.Fatalf("RunREPL: %v", err)
			}
			has := func(text string) bool {
				return strings.Contains(text, "sbxshell test-version - self-contained cmd-compatible shell (MXC)")
			}
			if has(out.String()) != tc.wantOut {
				t.Fatalf("stdout banner = %v, want %v; stdout=%q", has(out.String()), tc.wantOut, out.String())
			}
			if has(errOut.String()) != tc.wantErr {
				t.Fatalf("stderr banner = %v, want %v; stderr=%q", has(errOut.String()), tc.wantErr, errOut.String())
			}
			if !strings.Contains(errOut.String()+out.String(), "denials: hints only; no capture files") && tc.banner {
				t.Fatalf("banner missing denials text: %q / %q", out.String(), errOut.String())
			}
		})
	}
}

func TestRunREPLStatePersistenceAndExit(t *testing.T) {
	firstEnv := []string{`A=1`, `B=2`}
	runner := &fakeRunner{results: []Result{
		{StateValid: true, State: State{Cwd: `C:\box\sub`, Env: firstEnv, ErrorLevel: 5}},
		{StateValid: true, State: State{Cwd: `C:\box\sub`, Env: firstEnv, ErrorLevel: 4}},
	}}
	var out, errOut bytes.Buffer
	code, err := RunREPL(context.Background(), runner, ReplOptions{
		In:      strings.NewReader("first\nsecond\n"),
		Out:     &out,
		Err:     &errOut,
		Policy:  allowAllPolicy{},
		Startup: StartupOptions{Cwd: `C:\box`},
		Initial: State{Cwd: `C:\box`, Env: []string{`A=0`}, ErrorLevel: 0},
	})
	if err != nil {
		t.Fatalf("RunREPL: %v", err)
	}
	if code != 4 {
		t.Fatalf("code = %d, want 4", code)
	}
	if len(runner.calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(runner.calls))
	}
	if runner.calls[0].Cwd != `C:\box` || runner.calls[0].ErrorLevel != 0 || strings.Join(runner.calls[0].Env, ";") != `A=0` {
		t.Fatalf("first request = %#v", runner.calls[0])
	}
	if runner.calls[1].Cwd != `C:\box\sub` || runner.calls[1].ErrorLevel != 5 || strings.Join(runner.calls[1].Env, ";") != `A=1;B=2` {
		t.Fatalf("second request = %#v", runner.calls[1])
	}
}

func TestRunREPLRejectsInvalidState(t *testing.T) {
	for _, tc := range []struct {
		name    string
		result  Result
		policy  Policy
		wantErr string
	}{
		{
			name:    "missing state",
			result:  Result{StateValid: false},
			policy:  allowAllPolicy{},
			wantErr: "worker did not report session state",
		},
		{
			name:    "invalid cwd",
			result:  Result{StateValid: true, State: State{Cwd: `relative`, Env: []string{`A=1`}}},
			policy:  allowAllPolicy{},
			wantErr: "invalid worker state",
		},
		{
			name:    "outside grants",
			result:  Result{StateValid: true, State: State{Cwd: `C:\outside`, Env: []string{`A=1`}}},
			policy:  onlyPolicy{`C:\box`: true},
			wantErr: "outside the grants",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{results: []Result{
				tc.result,
				{StateValid: true, State: State{Cwd: `C:\box`, Env: []string{`A=1`}, ErrorLevel: 2}},
			}}
			var out, errOut bytes.Buffer
			code, err := RunREPL(context.Background(), runner, ReplOptions{
				In:      strings.NewReader("first\nsecond\n"),
				Out:     &out,
				Err:     &errOut,
				Policy:  tc.policy,
				Startup: StartupOptions{Cwd: `C:\box`},
				Initial: State{Cwd: `C:\box`, Env: []string{`A=0`}},
			})
			if err != nil {
				t.Fatalf("RunREPL: %v", err)
			}
			if code != 2 {
				t.Fatalf("code = %d, want 2", code)
			}
			if !strings.Contains(errOut.String(), tc.wantErr) {
				t.Fatalf("stderr = %q, want %q", errOut.String(), tc.wantErr)
			}
			if len(runner.calls) != 2 {
				t.Fatalf("calls = %d, want 2", len(runner.calls))
			}
			if runner.calls[1].Cwd != `C:\box` || runner.calls[1].ErrorLevel != 0 || strings.Join(runner.calls[1].Env, ";") != `A=0` {
				t.Fatalf("rejected state leaked into the next request: %#v", runner.calls[1])
			}
		})
	}
}

func TestRunREPLRunnerErrorAndInterruptState(t *testing.T) {
	runner := &fakeRunner{
		errs: []error{errors.New("boom"), nil, nil},
		results: []Result{
			{},
			{Interrupted: true},
			{StateValid: true, State: State{Cwd: `C:\box`, Env: []string{`A=1`}, ErrorLevel: 3}},
		},
	}
	var out, errOut bytes.Buffer
	code, err := RunREPL(context.Background(), runner, ReplOptions{
		In:      strings.NewReader("one\ntwo\nthree\n"),
		Out:     &out,
		Err:     &errOut,
		Policy:  allowAllPolicy{},
		Startup: StartupOptions{Cwd: `C:\box`},
		Initial: State{Cwd: `C:\box`, Env: []string{`A=1`}},
	})
	if err != nil {
		t.Fatalf("RunREPL: %v", err)
	}
	if code != 3 {
		t.Fatalf("code = %d, want 3", code)
	}
	if !strings.Contains(errOut.String(), "sbxshell: boom") {
		t.Fatalf("stderr = %q", errOut.String())
	}
	if len(runner.calls) != 3 {
		t.Fatalf("calls = %d, want 3", len(runner.calls))
	}
	if runner.calls[1].ErrorLevel != 0 {
		t.Fatalf("error changed errorlevel before second command: %d", runner.calls[1].ErrorLevel)
	}
	if runner.calls[2].ErrorLevel != 130 {
		t.Fatalf("interrupt errorlevel = %d, want 130", runner.calls[2].ErrorLevel)
	}
}

func TestRunREPLExitRequestedAndEmptyInput(t *testing.T) {
	runner := &fakeRunner{results: []Result{
		{StateValid: true, State: State{Cwd: `C:\box`, Env: []string{`A=1`}, ErrorLevel: 7}, ExitRequested: true, ExitCode: 7},
	}}
	var out, errOut bytes.Buffer
	code, err := RunREPL(context.Background(), runner, ReplOptions{
		In:      strings.NewReader("exit\nignored\n"),
		Out:     &out,
		Err:     &errOut,
		Policy:  allowAllPolicy{},
		Startup: StartupOptions{Cwd: `C:\box`},
		Initial: State{Cwd: `C:\box`, Env: []string{`A=1`}},
	})
	if err != nil {
		t.Fatalf("RunREPL: %v", err)
	}
	if code != 7 {
		t.Fatalf("code = %d, want 7", code)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(runner.calls))
	}

	emptyRunner := &fakeRunner{}
	code, err = RunREPL(context.Background(), emptyRunner, ReplOptions{
		In:      strings.NewReader("\n   \n"),
		Out:     &bytes.Buffer{},
		Err:     &bytes.Buffer{},
		Policy:  allowAllPolicy{},
		Startup: StartupOptions{Cwd: `C:\box`},
		Initial: State{Cwd: `C:\box`, Env: []string{`A=1`}, ErrorLevel: 6},
	})
	if err != nil {
		t.Fatalf("RunREPL empty: %v", err)
	}
	if code != 6 {
		t.Fatalf("empty input code = %d, want initial errorlevel 6", code)
	}
	if len(emptyRunner.calls) != 0 {
		t.Fatalf("empty lines executed %d commands", len(emptyRunner.calls))
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func TestReadLineNoAheadDoesNotReadPastNewline(t *testing.T) {
	src := &countingReader{r: strings.NewReader("first\nsecond\n")}
	line, err := readLineNoAhead(src)
	if err != nil {
		t.Fatalf("readLineNoAhead: %v", err)
	}
	if line != "first\n" {
		t.Fatalf("line = %q, want %q", line, "first\n")
	}
	if src.n != len("first\n") {
		t.Fatalf("read %d bytes, want %d; the reader consumed past the newline", src.n, len("first\n"))
	}
}
