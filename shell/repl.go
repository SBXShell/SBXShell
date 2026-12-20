package shell

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
)

// RunREPL reads command lines, runs each one in a fresh worker via runner, and
// keeps the session state. The returned int is the exit code the host should
// use when the shell ends without an error.
func RunREPL(ctx context.Context, runner Runner, opts ReplOptions) (int, error) {
	if runner == nil {
		return 0, fmt.Errorf("no shell runner")
	}
	in := opts.In
	if in == nil {
		in = os.Stdin
	}
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	errOut := opts.Err
	if errOut == nil {
		errOut = os.Stderr
	}
	state := opts.Initial
	if state.Cwd == "" {
		state.Cwd = opts.Startup.Cwd
	}
	if state.Cwd == "" {
		if cwd, err := os.Getwd(); err == nil {
			state.Cwd = cwd
		}
	}
	if state.Env == nil {
		state.Env = os.Environ()
	}
	if opts.Startup.Cwd == "" {
		opts.Startup.Cwd = state.Cwd
	}
	if opts.Banner {
		block := StartupHelp(opts.Startup)
		if opts.Interactive {
			if _, err := io.WriteString(out, block); err != nil {
				return state.ErrorLevel, err
			}
		} else {
			if _, err := io.WriteString(errOut, block); err != nil {
				return state.ErrorLevel, err
			}
		}
	}

	for {
		if opts.Interactive {
			if _, err := fmt.Fprintf(out, "sbxshell %s> ", state.Cwd); err != nil {
				return state.ErrorLevel, err
			}
		}
		line, readErr := readLineNoAhead(in)
		if readErr != nil && len(line) == 0 {
			if readErr == io.EOF {
				return state.ErrorLevel, nil
			}
			return state.ErrorLevel, readErr
		}
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" {
			if readErr == io.EOF {
				return state.ErrorLevel, nil
			}
			if readErr != nil {
				return state.ErrorLevel, readErr
			}
			continue
		}

		res, runErr := runner.Run(ctx, Request{
			Line:       line,
			Cwd:        state.Cwd,
			Env:        append([]string(nil), state.Env...),
			ErrorLevel: state.ErrorLevel,
		})
		if runErr != nil {
			if ctx.Err() != nil {
				return state.ErrorLevel, ctx.Err()
			}
			fmt.Fprintf(errOut, "sbxshell: %v\r\n", runErr)
			if readErr == io.EOF {
				return state.ErrorLevel, nil
			}
			if readErr != nil {
				return state.ErrorLevel, readErr
			}
			continue
		}
		if res.Interrupted {
			state.ErrorLevel = 130
			if readErr == io.EOF {
				return state.ErrorLevel, nil
			}
			if readErr != nil {
				return state.ErrorLevel, readErr
			}
			continue
		}
		if !res.StateValid {
			fmt.Fprintf(errOut, "sbxshell: worker did not report session state; state unchanged\r\n")
			if readErr == io.EOF {
				return state.ErrorLevel, nil
			}
			if readErr != nil {
				return state.ErrorLevel, readErr
			}
			continue
		}
		if err := validateFinalState(res.State); err != nil {
			fmt.Fprintf(errOut, "sbxshell: invalid worker state: %v; state unchanged\r\n", err)
			if readErr == io.EOF {
				return state.ErrorLevel, nil
			}
			if readErr != nil {
				return state.ErrorLevel, readErr
			}
			continue
		}
		if opts.Policy != nil && !opts.Policy.AllowsDir(res.State.Cwd) {
			fmt.Fprintf(errOut, "sbxshell: worker reported a working directory outside the grants: %s; state unchanged\r\n", res.State.Cwd)
			if readErr == io.EOF {
				return state.ErrorLevel, nil
			}
			if readErr != nil {
				return state.ErrorLevel, readErr
			}
			continue
		}
		state = res.State
		if res.ExitRequested {
			return res.ExitCode, nil
		}
		if readErr == io.EOF {
			return state.ErrorLevel, nil
		}
		if readErr != nil {
			return state.ErrorLevel, readErr
		}
	}
}

// readLineNoAhead reads through the next newline one byte at a time. The host
// shell shares its input stream with external children, so bytes after the
// command line must stay available to the child rather than sitting in a
// private read-ahead buffer.
func readLineNoAhead(r io.Reader) (string, error) {
	var b strings.Builder
	var one [1]byte
	for {
		n, err := r.Read(one[:])
		if n > 0 {
			b.WriteByte(one[0])
			if one[0] == '\n' {
				return b.String(), nil
			}
		}
		if err != nil {
			return b.String(), err
		}
		if n == 0 {
			return b.String(), io.ErrNoProgress
		}
	}
}

func validateFinalState(st State) error {
	if st.Cwd == "" || len(st.Cwd) > 32767 || strings.IndexByte(st.Cwd, 0) >= 0 {
		return fmt.Errorf("invalid working directory")
	}
	if !filepath.IsAbs(st.Cwd) || filepath.Clean(st.Cwd) != st.Cwd {
		return fmt.Errorf("working directory is not a clean absolute path")
	}
	if st.ErrorLevel < math.MinInt32 || st.ErrorLevel > math.MaxInt32 {
		return fmt.Errorf("errorlevel %d is out of range", st.ErrorLevel)
	}
	if err := validateEnv(st.Env); err != nil {
		return fmt.Errorf("environment: %w", err)
	}
	return nil
}
