package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	dirName = ".mini-task"
	dbName  = "tasks.db"
)

var errUsageShown = errors.New("usage")

var errNoDatabase = errors.New("no task database")

type command struct {
	name, args, summary string
	run                 func(args []string) error
}

var commands = []command{
	{"init", "", "create the task database for this project", cmdInit},
	{"setup", "claude", "install agent hooks (prime at session start, heartbeat while working; --scope local: do not commit them)", cmdSetup},
	{"prime", "", "print the workflow, your claimed tasks and the decisions in effect", cmdPrime},
	{"create", "<title>", "add a task", cmdCreate},
	{"show", "<id>", "show one task with its dependencies", cmdShow},
	{"list", "", "list tasks (closed ones with --all)", cmdList},
	{"update", "<id>", "change title, description or priority", cmdUpdate},
	{"close", "<id>", "mark a task done", cmdClose},
	{"reopen", "<id>", "reopen a closed task", cmdReopen},
	{"dep", "add|rm <task> <blocker>", "make <task> wait for <blocker>", cmdDep},
	{"ready", "", "list tasks nothing blocks; --claim takes the first one", cmdReady},
	{"claim", "<id>", "take one specific task", cmdClaim},
	{"heartbeat", "[id]", "keep your claims alive", cmdHeartbeat},
	{"release", "<id>", "give a claimed task back", cmdRelease},
	{"reclaim", "", "take back tasks whose worker stopped heartbeating", cmdReclaim},
	{"decide", "<text> --why <reason>", "record a decision (--task, --key, --supersedes, --evidence)", cmdDecide},
	{"decisions", "", "list the decisions in effect (--all: superseded ones too)", cmdDecisions},
	{"log", "", "tasks and decisions as one timeline (--since 7d, --task <id>, --markdown)", cmdLog},
	{"report", "", "what was done, decided, in progress and blocked (--since 1d, --markdown)", cmdReport},
	{"remember", "<text>", "decide with no task and no required --why", cmdRemember},
	{"forget", "<key|id>", "retract a decision: adds a line, deletes nothing", cmdForget},
	{"memories", "", "same as decisions", cmdMemories},
	{"where", "", "show which database and actor are in effect", cmdWhere},
}

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) == 0 {
		usage(os.Stderr)
		return 2
	}
	switch args[0] {
	case "help", "-h", "--help":
		usage(os.Stdout)
		return 0
	case "version", "--version":
		fmt.Println("mini-task", version)
		return 0
	}
	for _, c := range commands {
		if c.name != args[0] {
			continue
		}
		err := c.run(args[1:])
		switch {
		case err == nil, errors.Is(err, flag.ErrHelp):
			return 0
		case errors.Is(err, errUsageShown):
			return 2
		default:
			fmt.Fprintln(os.Stderr, "mini-task:", err)
			return 1
		}
	}
	fmt.Fprintf(os.Stderr, "mini-task: unknown command %q\n\n", args[0])
	usage(os.Stderr)
	return 2
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "mini-task: a small task tracker for parallel coding agents")
	fmt.Fprintln(w, "\nusage: mini-task <command> [flags] [args]")
	fmt.Fprintln(w, "\ncommands:")
	for _, c := range commands {
		fmt.Fprintf(w, "  %-34s %s\n", strings.TrimSpace(c.name+" "+c.args), c.summary)
	}
	fmt.Fprintln(w, "\nEvery command takes --json and --actor. Run 'mini-task <command> -h' for its flags.")
	fmt.Fprintln(w, "\nenvironment:")
	fmt.Fprintln(w, "  MINI_TASK_DIR    directory holding the database (default: .mini-task in the main repository root)")
	fmt.Fprintln(w, "  MINI_TASK_ACTOR  who you are (default: the worktree directory name)")
	fmt.Fprintln(w, "  MINI_TASK_TTL    lease length of a claim (default 30m)")
	fmt.Fprintln(w, "  MINI_TASK_GRACE  how long after expiry a lease is taken back (default 10m)")
}

type opts struct {
	fs    *flag.FlagSet
	name  string
	json  bool
	actor string
}

func newOpts(name, argSpec string) *opts {
	o := &opts{fs: flag.NewFlagSet(name, flag.ContinueOnError), name: name}
	o.fs.BoolVar(&o.json, "json", false, "print JSON")
	o.fs.StringVar(&o.actor, "actor", "", "who is acting (default: $MINI_TASK_ACTOR, else the worktree directory name)")
	o.fs.Usage = func() {
		fmt.Fprintf(o.fs.Output(), "usage: mini-task %s\n", strings.TrimSpace(name+" [flags] "+argSpec))
		o.fs.PrintDefaults()
	}
	return o
}

// parse accepts flags before, between and after positional arguments, which
// the flag package alone does not. Everything after "--" is positional.
func (o *opts) parse(args []string) ([]string, error) {
	var pos, tail []string
	for i, a := range args {
		if a == "--" {
			args, tail = args[:i], args[i+1:]
			break
		}
	}
	for {
		if err := o.fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, errUsageShown
		}
		if o.fs.NArg() == 0 {
			break
		}
		pos = append(pos, o.fs.Arg(0))
		args = o.fs.Args()[1:]
	}
	return append(pos, tail...), nil
}

func (o *opts) fail(format string, a ...any) error {
	fmt.Fprintf(os.Stderr, "mini-task %s: %s\n", o.name, fmt.Sprintf(format, a...))
	o.fs.Usage()
	return errUsageShown
}

func (o *opts) parseID(args []string) (string, error) {
	pos, err := o.parse(args)
	if err != nil {
		return "", err
	}
	if len(pos) != 1 {
		return "", o.fail("expected exactly one task id")
	}
	return normalizeRef(pos[0])
}

func (o *opts) emit(v any, human func()) error {
	if !o.json {
		human()
		return nil
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func gitOutput(args ...string) (string, bool) {
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

func worktreeRoot() (string, error) {
	if top, ok := gitOutput("rev-parse", "--show-toplevel"); ok && top != "" {
		return top, nil
	}
	return os.Getwd()
}

// mainRoot is the root of the main checkout, whichever worktree this runs in.
func mainRoot() (string, error) {
	if common, ok := gitOutput("rev-parse", "--path-format=absolute", "--git-common-dir"); ok && filepath.Base(common) == ".git" {
		return filepath.Dir(common), nil
	}
	return worktreeRoot()
}

// dataDir is where the database lives. All worktrees of a repository resolve
// to the same directory, in the main checkout, so parallel agents share one
// task list.
func dataDir() (string, error) {
	if d := os.Getenv("MINI_TASK_DIR"); d != "" {
		return filepath.Abs(d)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if common, ok := gitOutput("rev-parse", "--git-common-dir"); ok && common != "" {
		if !filepath.IsAbs(common) {
			common = filepath.Join(cwd, common)
		}
		if filepath.Base(common) == ".git" {
			return filepath.Join(filepath.Dir(common), dirName), nil
		}
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if st, err := os.Stat(filepath.Join(dir, dirName)); err == nil && st.IsDir() {
			return filepath.Join(dir, dirName), nil
		}
		if dir == filepath.Dir(dir) {
			return filepath.Join(cwd, dirName), nil
		}
	}
}

func dbPath() (string, error) {
	dir, err := dataDir()
	return filepath.Join(dir, dbName), err
}

func openStore() (*Store, error) {
	path, err := dbPath()
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w at %s: run 'mini-task init' first", errNoDatabase, path)
	}
	return OpenStore(path)
}

// who names the worker. Agents that run in parallel must not share a name;
// one worktree per agent gives each a distinct default.
func (o *opts) who() string {
	if o.actor != "" {
		return o.actor
	}
	if v := os.Getenv("MINI_TASK_ACTOR"); v != "" {
		return v
	}
	if top, ok := gitOutput("rev-parse", "--show-toplevel"); ok && top != "" {
		return filepath.Base(top)
	}
	if v := os.Getenv("USER"); v != "" {
		return v
	}
	return "unknown"
}

func envDuration(name string, def time.Duration) time.Duration {
	if v := os.Getenv(name); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
		fmt.Fprintf(os.Stderr, "mini-task: ignoring %s=%q (expected a duration such as 30m)\n", name, v)
	}
	return def
}

func defaultTTL() time.Duration   { return envDuration("MINI_TASK_TTL", 30*time.Minute) }
func defaultGrace() time.Duration { return envDuration("MINI_TASK_GRACE", 10*time.Minute) }
