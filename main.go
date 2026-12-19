package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// stringList is a repeatable string flag.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ";") }

func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

// printUsage writes the help text, flag descriptions included, to w.
//
// fs.PrintDefaults writes to the FlagSet's own output, so it is pointed at w
// first. A usage error shows this on stderr; -help shows the same text on stdout
// so it can be piped.
func printUsage(fs *flag.FlagSet, w io.Writer) {
	fs.SetOutput(w)
	fmt.Fprintf(w, "sbxshell %s\n\n", versionString())
	fmt.Fprint(w, "usage: sbxshell [flags] [-- program-args...]\n\n")
	fmt.Fprint(w, "Runs a program under a restricted copy of your own token.\n\n")
	fmt.Fprint(w, "-integrity controls the integrity level of the child process only.\n")
	fmt.Fprint(w, "-label controls the integrity label and write allowlist written onto the\n")
	fmt.Fprint(w, "-path targets; the two are independent.\n\n")
	fmt.Fprint(w, "With -label low the child token becomes write-restricted: every write must\n")
	fmt.Fprint(w, "also be allowed by a per-path capability SID, so the child cannot write to\n")
	fmt.Fprint(w, "*any* other low directory, only the ones you granted. -label medium undoes\n")
	fmt.Fprint(w, "that (it removes the allowlist and restores the normal label).\n\n")
	fmt.Fprint(w, "examples:\n")
	fmt.Fprint(w, "  sbxshell -config config.json -exec cmd.exe\n")
	fmt.Fprint(w, `  sbxshell -path "D:\some path\123" -exec cmd.exe`+"\n")
	fmt.Fprint(w, `  sbxshell -path "D:\work" -integrity low -label low -exec cmd.exe`+"\n")
	fmt.Fprint(w, `  sbxshell -path "D:\work" -label medium -exec cmd.exe  # undo a low label`+"\n")
	fmt.Fprint(w, `  sbxshell -restore "C:\ProgramData\sbxshell\SIDCache.json"  # undo every cached grant`+"\n\n")
	fmt.Fprint(w, "-restore reads a SID cache JSON file, removes each recorded capability SID\n")
	fmt.Fprint(w, "from the related path and its existing children (restoring the Medium\n")
	fmt.Fprint(w, "label), and drops the cleaned entries from that file. It is a standalone\n")
	fmt.Fprint(w, "action: no -exec, -path or config file is needed.\n\n")
	fmt.Fprint(w, "sbxshell -help prints this text, sbxshell -license prints the full license,\n")
	fmt.Fprint(w, "sbxshell -version prints the version. None of them touches the sandbox.\n\n")
	fmt.Fprint(w, "flags:\n")
	fs.PrintDefaults()
}

// realMain is main() without the process exit, so flag handling stays testable.
// The information flags write to stdout; diagnostics and the usage that follows
// an error go to stderr.
func realMain(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sbxshell", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		pathFlags     stringList
		configPath    string
		execFlag      string
		argsFlag      string
		cwdFlag       string
		stdioFlag     string
		integrityFlag string
		labelFlag     string
		sidCacheFlag  string
		tempFlag      string
		restoreFlag   string
		recursive     bool
		dryRun        bool
		verbose       bool
		showVersion   bool
		showLicense   bool
		showHelp      bool
	)

	fs.Var(&pathFlags, "path", "sandbox path, directory or file (repeatable)")
	fs.StringVar(&configPath, "config", "", "JSON configuration file")
	fs.StringVar(&execFlag, "exec", "", "program to run inside the sandbox")
	fs.StringVar(&argsFlag, "args", "", `arguments for the program, e.g. "xxx --some 123"`)
	fs.StringVar(&cwdFlag, "cwd", "", "working directory for the child")
	fs.StringVar(&stdioFlag, "stdio", "", "stdio mode: auto, inherit or pipe")
	fs.StringVar(&integrityFlag, "integrity", "", "integrity level of the child process: medium, low or high")
	fs.StringVar(&labelFlag, "label", "", "integrity label for the sandbox paths: none, medium, low or high")
	fs.StringVar(&sidCacheFlag, "sidcache", "", "JSON file mapping paths to capability SIDs (default: %ProgramData%\\sbxshell\\SIDCache.json)")
	fs.StringVar(&tempFlag, "temp", "", "temp directory handed to the child")
	fs.StringVar(&restoreFlag, "restore", "", "remove the grants recorded in a SID cache JSON file, then drop its entries")
	fs.BoolVar(&recursive, "recursive", false, "force the root label/ACL rewrite so Windows re-propagates inheritance to existing children")
	fs.BoolVar(&dryRun, "dry-run", false, "print the plan without relabeling or launching")
	fs.BoolVar(&verbose, "verbose", false, "verbose output")
	fs.BoolVar(&showVersion, "version", false, "print the version")
	fs.BoolVar(&showLicense, "license", false, "print the license and exit")
	fs.BoolVar(&showHelp, "help", false, "print this help and exit")
	fs.BoolVar(&showHelp, "h", false, "alias for -help")

	fs.Usage = func() { printUsage(fs, stderr) }

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	// These three stop here: no config is loaded, no token is built, no path is
	// relabeled, no child is launched. -help wins over -license, which wins over
	// -version, so a half-remembered command line can never start a sandbox by
	// accident.
	if showHelp {
		printUsage(fs, stdout)
		return 0
	}
	if showLicense {
		fmt.Fprintf(stdout, "sbxshell %s\n\n", versionString())
		fmt.Fprint(stdout, licenseText)
		return 0
	}
	if showVersion {
		fmt.Fprintf(stdout, "sbxshell %s\n", versionString())
		return 0
	}

	argsSet := false
	restoreSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "args":
			argsSet = true
		case "restore":
			restoreSet = true
		}
	})

	// -restore is its own action, like the information flags: it needs no
	// command, path or config file, and it never launches a child.
	if restoreSet {
		if restoreFlag == "" {
			fmt.Fprintln(stderr, "sbxshell: -restore needs a JSON file path")
			return 2
		}
		logf := func(format string, a ...any) { fmt.Fprintf(stderr, format+"\n", a...) }
		if err := runRestore(restoreFlag, logf); err != nil {
			fmt.Fprintf(stderr, "sbxshell: %v\n", err)
			return 1
		}
		return 0
	}

	cfg, err := buildConfig(configPath, overrides{
		paths:     pathFlags,
		exec:      execFlag,
		args:      argsFlag,
		argsSet:   argsSet,
		cwd:       cwdFlag,
		stdio:     stdioFlag,
		integrity: integrityFlag,
		label:     labelFlag,
		sidCache:  sidCacheFlag,
		temp:      tempFlag,
		recursive: recursive,
		verbose:   verbose,
		dryRun:    dryRun,
		extraArgs: fs.Args(),
	})
	if err != nil {
		fmt.Fprintf(stderr, "sbxshell: %v\n", err)
		var usageErr *usageError
		if errors.As(err, &usageErr) {
			fs.Usage()
			return 2
		}
		return 1
	}

	code, err := runSandbox(cfg, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "sbxshell: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

// summary is everything printSummary needs to describe a run.
type summary struct {
	token    *sandboxToken
	tempDir  string
	paths    string
	sidCache string
	sidCount int
}

// runSandbox prepares the sandbox and runs the child.
//
// Order matters. The capability identities are computed before anything is
// written, and the token is built before any user path is touched, so a token
// failure never leaves a half-relabeled workspace behind.
func runSandbox(cfg *Config, stderr io.Writer) (int, error) {
	logf := func(format string, a ...any) { fmt.Fprintf(stderr, format+"\n", a...) }

	for _, w := range cfg.Warnings {
		logf("sbxshell: warning: %s", w)
	}

	process := cfg.Level()
	labelLevel := cfg.LabelLevel()

	if (labelLevel.labelsObjects() || cfg.tempEnabled() || cfg.capabilityActive()) && processRunsBelowMedium() {
		logf("sbxshell: warning: this process runs at low integrity (sbxshell.exe sits in a low-labeled folder), " +
			"so no-write-up blocks relabeling anything above low; run the binary from an unlabeled folder")
	}
	// A low child cannot write to medium objects, so without granted paths it
	// can write almost nowhere. Say so instead of letting the user discover it.
	if process.touchesToken() && !labelLevel.labelsObjects() {
		logf("sbxshell: note: the child runs at %s integrity but no paths are relabeled (-label), "+
			"so it can only write where %s processes may already write", process, process)
	}

	var caps *capabilitySet
	if cfg.capabilityActive() {
		cache, err := openSIDCacheFor(cfg, logf)
		if err != nil {
			return 1, err
		}
		caps = &capabilitySet{cache: cache}
	}

	if cfg.DryRun {
		plan := ""
		if labelLevel.labelsObjects() {
			plan = fmt.Sprintf("would relabel to %s", labelLevel)
			if cfg.capabilityActive() {
				if cfg.writeRestricted() {
					plan += " and install write allowlists"
				} else {
					plan += " and remove the write allowlists"
				}
			}
		}
		sum := summary{paths: plan}
		if caps != nil {
			sum.sidCache = caps.cache.path
		}
		printSummary(stderr, cfg, sum)
		logf("sbxshell: dry run: not launching %s", cfg.Exec)
		return 0, nil
	}

	// The private temp directory exists before the token so its capability SID
	// can ride along as a restricting SID.
	temp, err := newTempWorkspace(cfg)
	if err != nil {
		return 1, err
	}
	defer temp.cleanup()

	var restricting []*windows.SID
	if cfg.writeRestricted() {
		restricting, err = capabilitySIDsFor(caps, cfg.Targets)
		if err != nil {
			return 1, err
		}
		tempSIDs, err := temp.capabilitySIDs(cfg, caps)
		if err != nil {
			return 1, err
		}
		restricting = append(restricting, tempSIDs...)
	}

	token, err := newSandboxToken(cfg, restricting)
	if err != nil {
		return 1, err
	}
	defer token.Close()

	prov := newProvisioner(cfg, caps, logf)
	if err := prov.provisionAll(cfg.Targets); err != nil {
		return 1, err
	}
	if err := temp.provision(cfg); err != nil {
		return 1, err
	}

	if caps != nil {
		// A cache that cannot be written is fatal. The identity map is the one
		// durable record of what was granted where, and the grant is already on
		// disk by now: continuing would leave ACEs nobody can account for.
		if err := caps.cache.save(); err != nil {
			return 1, err
		}
	}

	env := buildEnv(cfg, temp.dir())
	sum := summary{
		token:   token,
		tempDir: temp.dir(),
		paths:   prov.summary(),
	}
	if caps != nil {
		sum.sidCache = caps.cache.path
		sum.sidCount = len(restricting)
	}
	printSummary(stderr, cfg, sum)

	code, err := launch(launchSpec{
		program:    cfg.Exec,
		args:       cfg.Args,
		dir:        cfg.Cwd,
		env:        env,
		stdio:      StdioMode(cfg.Stdio),
		token:      token,
		killOnExit: cfg.killOnExit(),
	})
	if cfg.Verbose {
		logf("sbxshell: child exited with code %d", code)
	}
	return code, err
}

// capabilitySIDsFor resolves (and caches) the write identity of every target, so
// the token can carry them before any path is provisioned.
func capabilitySIDsFor(caps *capabilitySet, targets []Target) ([]*windows.SID, error) {
	out := make([]*windows.SID, 0, len(targets))
	for _, t := range targets {
		sid, _, err := caps.sid(t.Path)
		if err != nil {
			return nil, err
		}
		out = append(out, sid)
	}
	return out, nil
}

// printSummary shows the resolved plan. It goes to stderr so that the child's
// stdout stays clean when it is piped.
func printSummary(w io.Writer, cfg *Config, sum summary) {
	fmt.Fprintf(w, "sbxshell %s\n", versionString())
	fmt.Fprintf(w, "  exec      : %s\n", cfg.Exec)
	if len(cfg.Args) > 0 {
		fmt.Fprintf(w, "  args      : %s\n", strings.Join(cfg.Args, " "))
	}
	if cfg.Cwd != "" {
		fmt.Fprintf(w, "  cwd       : %s\n", cfg.Cwd)
	}

	// The process level and the path labels are independent, so they get
	// separate lines: -integrity never relabels anything.
	process := cfg.Level()
	switch process {
	case IntegrityMedium:
		fmt.Fprintf(w, "  process   : %s (%s), the caller's level, no MIC write barrier\n", process, process.sid())
	default:
		fmt.Fprintf(w, "  process   : %s (%s), writes restricted to %s-or-below objects\n", process, process.sid(), process)
	}

	if tok := sum.token; tok != nil {
		detail := "max privilege disabled"
		if n := len(cfg.Token.RestrictedSids); n > 0 {
			detail += fmt.Sprintf(", %d restricted SID(s)", n)
		}
		if cfg.Token.SandboxInert {
			detail += ", sandbox inert"
		}
		if tok.restricted {
			detail += ", write-restricted"
		}
		fmt.Fprintf(w, "  token     : restricted copy of your token (%s), integrity=%s\n", detail, tok.integrity)
	}
	fmt.Fprintf(w, "  stdio     : %s\n", cfg.Stdio)
	if sum.tempDir != "" {
		fmt.Fprintf(w, "  temp      : %s\n", sum.tempDir)
	}

	labelLevel := cfg.LabelLevel()
	switch {
	case !labelLevel.labelsObjects():
		fmt.Fprintln(w, "  paths     : left alone (no -label)")
	case sum.paths != "":
		fmt.Fprintf(w, "  paths     : %s\n", sum.paths)
	default:
		fmt.Fprintf(w, "  paths     : relabeled %s via native API\n", labelLevel)
	}
	if sum.sidCache != "" {
		if sum.sidCount > 0 {
			fmt.Fprintf(w, "  allowlist : %d capability SID(s), cached in %s\n", sum.sidCount, sum.sidCache)
		} else {
			fmt.Fprintf(w, "  allowlist : cache %s\n", sum.sidCache)
		}
	}
	for _, t := range cfg.Targets {
		fmt.Fprintf(w, "  sandbox   : %s (%s)\n", t.Path, t.Kind())
	}
}
