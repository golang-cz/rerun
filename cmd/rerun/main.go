package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/golang-cz/rerun"
)

// version is stamped by ldflags; an unbuilt binary keeps "dev".
var version = "dev"

const usage = `rerun - re-run a command on file system changes

Config mode, reads rerun.yml:
  rerun [<target>...]    start these targets (default: all); the TUI
                         still lists every target, space starts one

Ad-hoc mode, no rerun.yml needed:
  rerun [<path>...] [--except <path>...] -- <cmd>

    [--on] <path>...     files, folders or globs to watch (default: ./)
    --except <path>...   files, folders or globs to skip
    -- <cmd>             the command to run; it restarts on every change

  Example: rerun src docs --except '*.log' -- go test ./...

Watch only the files your branch changed, piped one per line:
  git diff --name-only main | rerun -- go test ./...

Everything after -- is the command, passed through verbatim.
Files matched by .gitignore are not watched unless you name them; -no-gitignore turns that off.

rerun.yml targets: a top-level targets: block holds them

rerun.yml groups: a top-level groups: block shares columns, and a target names one
  with group:

rerun.yml target keys: run, build, health, desc, on, except, link,
  columns, group, mute, keep, start, delay, cooldown, grace

rerun.yml links: a top-level links: block of named URLs or commands, listed first by o

Flags:
  -delay <dur>      batch window before restarting a command (default 200ms)
  -cooldown <dur>   minimum time between restarts (default 0s)
  -grace <dur>      time between SIGTERM and SIGKILL (default 5s)
  -no-gitignore     do not filter watched files through .gitignore
  -migrate          rename old keys (target open: to link:, links link: to url:) in rerun.yml and its imports
  -h, -help, --help show this help
  -v, -version, --version show version

Deprecated: -watch, -ignore and -run (use --on, --except and --).
`

const modulePath = "github.com/golang-cz/rerun"

// writeUsage prints the module@version footer below the usage text.
func writeUsage(w io.Writer) {
	fmt.Fprintf(w, "%s\n%s %s\n", usage, modulePath, version)
}

// writeVersion prints the bare version, so scripts can compare it directly.
func writeVersion(w io.Writer) {
	fmt.Fprintln(w, version)
}

// configHint follows a rerun.yml load failure. The usage wall would bury the
// parse error, so the fix stays one line and points at -h for the key list.
const configHint = "fix rerun.yml and re-run; rerun -h lists keys"

// nestGuard refuses to run when RERUN is set, so a target that runs rerun
// cannot fork-bomb the machine. It returns the process exit code.
func nestGuard() int {
	if os.Getenv("RERUN") == "" {
		return 0
	}
	fmt.Fprintln(os.Stderr, "rerun: refusing to nest rerun (RERUN is set; unset it to force)")
	return 1
}

func main() {
	if code := nestGuard(); code != 0 {
		os.Exit(code)
	}

	args, err := Parse(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "rerun: %v\n", err)
		os.Exit(1)
	}

	switch {
	case args.Help:
		writeUsage(os.Stdout)
		os.Exit(0)
	case args.Version:
		writeVersion(os.Stdout)
		os.Exit(0)
	case args.Migrate:
		os.Exit(runMigrate())
	}

	if len(args.Cmd) == 0 {
		os.Exit(runConfigMode(args))
	}

	os.Exit(runAdHoc(args, os.Stdout, nil))
}

func runConfigMode(args Args) int {
	if len(args.Targets) > 0 {
		cfg, err := LoadConfigOpts(".", importScanOpts{NoGitignore: args.NoGitignore})
		if err != nil || !allKnown(cfg, args.Targets) {
			fmt.Fprintf(os.Stderr, "rerun: %v\n", noCmdHint)
			return 1
		}
		applyRunArgs(cfg, args)
		return startTargets(resolveTargets(cfg, args), cfg)
	}

	cfg, err := LoadConfigOpts(".", importScanOpts{NoGitignore: args.NoGitignore})
	if err != nil {
		fmt.Fprintf(os.Stderr, "rerun: %v\n", err)
		fmt.Fprintf(os.Stderr, "\nrerun: hint: %s\n", configHint)
		return 1
	}
	applyRunArgs(cfg, args)
	// A Makefile-only config has no TUI to start its manual targets from, so without a terminal it would wait forever.
	if cfg.MakeOnly && !(isTerminal(os.Stdout) && isTerminal(os.Stdin)) {
		fmt.Fprintf(os.Stderr, "rerun: %v\n", &configNotFoundError{dir: filepath.Dir(cfg.Path)})
		fmt.Fprintf(os.Stderr, "\nrerun: hint: %s\n", configHint)
		return 1
	}

	if args.Target != "" {
		if _, ok := cfg.Find(args.Target); !ok {
			fmt.Fprintf(os.Stderr, "rerun: unknown target %q; available: %s\n", args.Target, strings.Join(cfg.Names(), ", "))
			return 1
		}
	}

	return startTargets(resolveTargets(cfg, args), cfg)
}

// applyRunArgs sets the import picker by the run's targets: naming one skips the picker, as it did before the picker existed.
func applyRunArgs(cfg *Config, args Args) {
	cfg.importOpts = importScanOpts{NoGitignore: args.NoGitignore}
	if len(args.Targets) > 0 || args.Target != "" {
		cfg.ImportPicker = false
	}
}

// resolveTargets keeps every rerun.yml target in the list: named targets are
// the start-set, so the TUI still shows the rest and can start them by hand.
func resolveTargets(cfg *Config, args Args) []Target {
	named := args.Targets
	if args.Target != "" {
		named = []string{args.Target}
	}

	targets := append([]Target(nil), cfg.Targets...)
	if len(named) > 0 {
		for i := range targets {
			targets[i].Selected = containsName(named, targets[i].Name)
		}
	}
	applyOverrides(targets, args)
	return targets
}

func containsName(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// startTargets runs the targets: behind the TUI on a terminal, as plain
// prefixed output everywhere else (pipes, CI, ad-hoc). cfg is the rerun.yml the
// run reloads itself from.
func startTargets(targets []Target, cfg *Config) int {
	// The TUI needs a terminal on both ends, so a redirected stdin keeps the
	// plain path instead of failing to switch the terminal to raw mode.
	if isTerminal(os.Stdout) && isTerminal(os.Stdin) {
		return runTUI(targets, cfg, nil)
	}
	for _, n := range cfg.Notices {
		fmt.Fprintf(os.Stderr, "rerun: %s\n", n)
	}
	for _, m := range cfg.Missing {
		fmt.Fprintf(os.Stderr, "rerun: import %s: not found, skipped\n", m.Path)
	}
	return runTargets(targets, os.Stdout, cfg.Path, nil)
}

func allKnown(cfg *Config, names []string) bool {
	for _, name := range names {
		if _, ok := cfg.Find(name); !ok {
			return false
		}
	}
	return true
}

func applyOverrides(targets []Target, args Args) {
	for i := range targets {
		if args.Delay > 0 {
			targets[i].Delay = args.Delay
		}
		if args.Cooldown > 0 {
			targets[i].Cooldown = args.Cooldown
		}
		if args.Grace > 0 {
			targets[i].Grace = args.Grace
		}
		targets[i].NoGitignore = args.NoGitignore
	}
}

// adHocTarget is the synthetic nameless target for `rerun -- <cmd>`. An empty
// Name is what selects the raw passthrough output mode.
func adHocTarget(args Args) Target {
	targets := []Target{{
		Cmd:      rerun.ShellScript(args.Cmd),
		On:       args.Watch,
		Except:   args.Except,
		Delay:    defaultDelay,
		Grace:    rerun.DefaultGrace,
		Selected: true,
	}}
	applyOverrides(targets, args)
	return targets[0]
}

// runAdHoc is the single-command path: watch, restart on change. There is no
// config, so there is nothing to reload. A nil signals channel installs the
// default handlers.
func runAdHoc(args Args, out io.Writer, signals <-chan os.Signal) int {
	return runTargets([]Target{adHocTarget(args)}, out, "", signals)
}
