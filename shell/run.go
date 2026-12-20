package shell

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type cmdIO struct {
	in  io.Reader
	out io.Writer
	err io.Writer
}

type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }

type syncWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// session is the worker's in-process interpreter state for one command line.
type session struct {
	state         State
	env           *envSet
	baseEnv       *envSet
	echo          bool
	exitRequested bool
	exitCode      int
	version       string
	stdin         io.Reader
	stdout        io.Writer
	stderr        io.Writer
}

func newWorkerSession(version, cwd string, env []string, errorLevel int) *session {
	base := newEnvSet(env)
	return &session{
		state:   State{Cwd: cwd, ErrorLevel: errorLevel},
		env:     base.clone(),
		baseEnv: base,
		echo:    true,
		version: version,
		stdin:   eofReader{},
		stdout:  io.Discard,
		stderr:  io.Discard,
	}
}

func (s *session) cloneForStage() *session {
	return &session{
		state:   s.state,
		env:     s.env.clone(),
		baseEnv: s.baseEnv,
		echo:    s.echo,
		version: s.version,
		stdin:   s.stdin,
		stdout:  s.stdout,
		stderr:  s.stderr,
	}
}

func (s *session) runLine(line string) {
	expanded := ExpandLine(line, newExpandContext(s.env, s.state.Cwd, s.state.ErrorLevel))
	seq, err := Parse(expanded)
	if err != nil {
		fmt.Fprintf(s.stderr, "sbxshell: %v\r\n", err)
		s.state.ErrorLevel = 1
		return
	}
	s.runSequence(seq, cmdIO{in: s.stdin, out: s.stdout, err: s.stderr})
}

func (s *session) runSequence(seq *Sequence, base cmdIO) int {
	for _, item := range seq.Items {
		if !runItem(item.Op, s.state.ErrorLevel) {
			continue
		}
		status := s.runNode(item.Node, base)
		s.state.ErrorLevel = status
		if s.exitRequested {
			return status
		}
	}
	return s.state.ErrorLevel
}

func runItem(op string, errorLevel int) bool {
	switch op {
	case "", "&":
		return true
	case "&&":
		return errorLevel == 0
	case "||":
		return errorLevel != 0
	}
	return true
}

func (s *session) runNode(node Node, base cmdIO) int {
	switch n := node.(type) {
	case *Command:
		return s.runCommand(n, base)
	case *Pipeline:
		return s.runPipeline(n, base)
	case *Group:
		return s.runGroup(n, base)
	}
	return 1
}

func (s *session) runGroup(g *Group, base cmdIO) int {
	ioCtx, cleanup, err := s.applyRedirs(base, g.Redirs)
	if err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: %v\r\n", err)
		return 1
	}
	defer cleanup()
	return s.runSequence(g.Seq, ioCtx)
}

func (s *session) runCommand(cmd *Command, base cmdIO) int {
	ioCtx, cleanup, err := s.applyRedirs(base, cmd.Redirs)
	if err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: %v\r\n", err)
		return 1
	}
	defer cleanup()
	if len(cmd.Words) == 0 {
		return 0
	}

	name := cmd.Words[0].Value
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, "echo.") {
		rest := name[len("echo."):]
		args := make([]string, 0, len(cmd.Words))
		if rest != "" {
			args = append(args, rest)
		}
		for _, w := range cmd.Words[1:] {
			args = append(args, w.Value)
		}
		if lower == "echo." && len(cmd.Words) == 1 {
			return s.writeEchoBlank(ioCtx)
		}
		return echoBuiltin(s, args, ioCtx)
	}

	args := make([]string, 0, len(cmd.Words)-1)
	for _, w := range cmd.Words[1:] {
		args = append(args, w.Value)
	}
	if b := lookupBuiltin(lower); b != nil {
		if len(args) > 0 && args[0] == "/?" {
			writeBuiltinHelp(ioCtx.out, b)
			return 0
		}
		return b.Run(s, args, ioCtx)
	}
	return s.runExternal(cmd, args, ioCtx)
}

func (s *session) writeEchoBlank(ioCtx cmdIO) int {
	if _, err := io.WriteString(ioCtx.out, "\r\n"); err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: echo: %v\r\n", err)
		return 1
	}
	return 0
}

func (s *session) runExternal(cmd *Command, args []string, ioCtx cmdIO) int {
	name := cmd.Words[0].Value
	if name == "" {
		fmt.Fprintf(ioCtx.err, "sbxshell: '' is not recognized as an internal or external command, operable program or batch file.\r\n")
		return 9009
	}
	image, err := resolveExternal(name, s.state.Cwd, s.env)
	if err != nil {
		switch {
		case errors.Is(err, errBatchFile):
			cmdline := commandLineFromWords(cmd.Words)
			fmt.Fprintf(ioCtx.err, "sbxshell: batch files are not run directly; use: cmd /c %s\r\n", cmdline)
			return 1
		case errors.Is(err, errCommandNotFound):
			fmt.Fprintf(ioCtx.err, "sbxshell: '%s' is not recognized as an internal or external command, operable program or batch file.\r\n", name)
			return 9009
		default:
			fmt.Fprintf(ioCtx.err, "sbxshell: %s: %v\r\n", name, err)
			return 1
		}
	}
	cmdline := commandLineFromWords(cmd.Words)
	code, err := runExternal(ioCtx, image, cmdline, s.state.Cwd, s.env.slice())
	if err != nil {
		fmt.Fprintf(ioCtx.err, "sbxshell: %s: %v\r\n", name, err)
		return 1
	}
	return code
}

func commandLineFromWords(words []Word) string {
	parts := make([]string, len(words))
	for i, w := range words {
		parts[i] = w.Raw
	}
	return strings.Join(parts, " ")
}

func (s *session) applyRedirs(base cmdIO, redirs []Redir) (cmdIO, func(), error) {
	ioCtx := base
	if ioCtx.in == nil {
		ioCtx.in = eofReader{}
	}
	if ioCtx.out == nil {
		ioCtx.out = io.Discard
	}
	if ioCtx.err == nil {
		ioCtx.err = io.Discard
	}
	original := ioCtx
	var files []*os.File
	cleanup := func() {
		for _, f := range files {
			f.Close()
		}
	}
	for _, r := range redirs {
		switch r.Kind {
		case "<":
			f, err := s.openRedir(r.Target, os.O_RDONLY)
			if err != nil {
				cleanup()
				return original, func() {}, err
			}
			files = append(files, f)
			ioCtx.in = f
		case ">", ">>":
			flags := os.O_CREATE | os.O_WRONLY
			if r.Kind == ">" {
				flags |= os.O_TRUNC
			} else {
				flags |= os.O_APPEND
			}
			f, err := s.openRedir(r.Target, flags)
			if err != nil {
				cleanup()
				return original, func() {}, err
			}
			files = append(files, f)
			switch r.Handle {
			case 1:
				ioCtx.out = f
			case 2:
				ioCtx.err = f
			default:
				cleanup()
				return original, func() {}, fmt.Errorf("unsupported output handle %d", r.Handle)
			}
		case "dup":
			switch {
			case r.Handle == 2 && r.TargetHandle == 1:
				w := &syncWriter{mu: &sync.Mutex{}, w: ioCtx.out}
				ioCtx.out = w
				ioCtx.err = w
			case r.Handle == 1 && r.TargetHandle == 2:
				w := &syncWriter{mu: &sync.Mutex{}, w: ioCtx.err}
				ioCtx.err = w
				ioCtx.out = w
			default:
				cleanup()
				return original, func() {}, fmt.Errorf("unsupported handle duplication %d>&%d", r.Handle, r.TargetHandle)
			}
		default:
			cleanup()
			return original, func() {}, fmt.Errorf("unsupported redirection")
		}
	}
	return ioCtx, cleanup, nil
}

func (s *session) openRedir(target string, flags int) (*os.File, error) {
	if strings.EqualFold(target, "nul") {
		target = os.DevNull
	} else if !filepath.IsAbs(target) {
		target = filepath.Join(s.state.Cwd, target)
	}
	f, err := os.OpenFile(target, flags, 0666)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (s *session) runPipeline(p *Pipeline, base cmdIO) int {
	n := len(p.Stages)
	type link struct {
		r *os.File
		w *os.File
	}
	links := make([]link, n-1)
	for i := range links {
		r, w, err := os.Pipe()
		if err != nil {
			for j := 0; j < i; j++ {
				links[j].r.Close()
				links[j].w.Close()
			}
			fmt.Fprintf(base.err, "sbxshell: create pipeline: %v\r\n", err)
			return 1
		}
		links[i] = link{r: r, w: w}
	}

	// A pipeline's stderr is shared by all stages. Its stdout is only written
	// by the last stage and its stdin is only read by the first stage.
	pipelineBase := base
	if pipelineBase.err == nil {
		pipelineBase.err = io.Discard
	}
	pipelineBase.err = &syncWriter{mu: &sync.Mutex{}, w: pipelineBase.err}

	results := make([]int, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i, cmd := range p.Stages {
		stage := s.cloneForStage()
		stageBase := pipelineBase
		if i > 0 {
			stageBase.in = links[i-1].r
		}
		if i < n-1 {
			stageBase.out = links[i].w
		}
		go func(i int, cmd *Command, stage *session, stageBase cmdIO) {
			defer wg.Done()
			defer func() {
				if i > 0 {
					links[i-1].r.Close()
				}
				if i < n-1 {
					links[i].w.Close()
				}
			}()
			results[i] = stage.runCommand(cmd, stageBase)
		}(i, cmd, stage, stageBase)
	}
	wg.Wait()
	return results[n-1]
}
