package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

const (
	syncBranch   = "refs/heads/mini-task-sync"
	syncTracking = "refs/remotes/origin/mini-task-sync"
	syncRounds   = 3
	gitTimeout   = 15 * time.Second
	quietBudget  = 20 * time.Second

	// prime speaks up once syncing has failed this many times in a row, or
	// keeps failing this long after it last worked.
	alertFailures = 3
	alertAfter    = 24 * time.Hour
	maxErrorLen   = 200
)

type gitError struct {
	cmd    string
	code   int
	stderr string
}

func (e *gitError) Error() string {
	msg := strings.TrimSpace(e.stderr)
	if msg == "" {
		msg = fmt.Sprintf("exit status %d", e.code)
	}
	return "git " + e.cmd + ": " + msg
}

type gitRepo struct {
	dir string
	env []string
}

func newGitRepo(ctx context.Context, dir string) *gitRepo {
	g := &gitRepo{dir: dir, env: append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=mini-task", "GIT_AUTHOR_EMAIL=mini-task@localhost",
		"GIT_COMMITTER_NAME=mini-task", "GIT_COMMITTER_EMAIL=mini-task@localhost",
	)}
	// GIT_SSH_COMMAND would override the user's core.sshCommand, so it is only
	// a default for when no ssh command is configured at all.
	if os.Getenv("GIT_SSH_COMMAND") == "" && os.Getenv("GIT_SSH") == "" {
		if _, err := g.run(ctx, nil, "config", "--get", "core.sshCommand"); err != nil {
			g.env = append(g.env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
		}
	}
	return g
}

func (g *gitRepo) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = g.dir, g.env
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// Killing git can leave its ssh child holding the output pipes open;
	// without WaitDelay, Run would wait for that child too.
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		e := &gitError{cmd: args[0], code: -1, stderr: stderr.String()}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			e.code = exit.ExitCode()
		}
		if ctx.Err() != nil {
			e.stderr = "timed out after " + gitTimeout.String()
		}
		return nil, e
	}
	return stdout.Bytes(), nil
}

func (g *gitRepo) out(ctx context.Context, stdin []byte, args ...string) (string, error) {
	b, err := g.run(ctx, stdin, args...)
	return strings.TrimSpace(string(b)), err
}

func (g *gitRepo) fetch(ctx context.Context) (string, error) {
	_, err := g.run(ctx, nil, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
		"origin", "+"+syncBranch+":"+syncTracking)
	if err != nil {
		// Fetch fails the same way for a missing branch as for a broken
		// remote; ls-remote --exit-code tells them apart without reading
		// git's possibly translated messages.
		_, lerr := g.run(ctx, nil, "ls-remote", "--exit-code", "origin", syncBranch)
		if ge, ok := errors.AsType[*gitError](lerr); ok && ge.code == 2 {
			return "", nil
		}
		return "", err
	}
	return g.out(ctx, nil, "rev-parse", "--verify", "--quiet", syncTracking+"^{commit}")
}

type snapshot struct {
	tasks, decisions []byte
	memories         []byte // written by versions before the decision log
	legacy           bool   // the tree still has memories.jsonl
}

func (g *gitRepo) readSnapshot(ctx context.Context, commit string) (snap snapshot, err error) {
	listing, err := g.run(ctx, nil, "ls-tree", "-z", commit)
	if err != nil {
		return snap, err
	}
	blobs := map[string]string{}
	for _, entry := range bytes.Split(listing, []byte{0}) {
		meta, name, ok := strings.Cut(string(entry), "\t")
		if f := strings.Fields(meta); ok && len(f) == 3 && f[1] == "blob" {
			blobs[name] = f[2]
		}
	}
	read := func(name string) ([]byte, error) {
		if sha, ok := blobs[name]; ok {
			return g.run(ctx, nil, "cat-file", "blob", sha)
		}
		return nil, nil
	}
	_, snap.legacy = blobs["memories.jsonl"]
	if snap.tasks, err = read("tasks.jsonl"); err != nil {
		return snap, err
	}
	if snap.decisions, err = read("decisions.jsonl"); err != nil {
		return snap, err
	}
	snap.memories, err = read("memories.jsonl")
	return snap, err
}

func (g *gitRepo) commit(ctx context.Context, parent string, tasks, decisions []byte) (string, error) {
	var tree strings.Builder
	for _, f := range []struct {
		name string
		data []byte
	}{{"decisions.jsonl", decisions}, {"tasks.jsonl", tasks}} {
		sha, err := g.out(ctx, f.data, "hash-object", "-w", "--no-filters", "--stdin")
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&tree, "100644 blob %s\t%s\n", sha, f.name)
	}
	treeSHA, err := g.out(ctx, []byte(tree.String()), "mktree")
	if err != nil {
		return "", err
	}
	args := []string{"commit-tree", "--no-gpg-sign", "-m", "mini-task sync"}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return g.out(ctx, nil, append(args, treeSHA)...)
}

type SyncResult struct {
	ImportResult
	Pushed bool   `json:"pushed"`
	Commit string `json:"commit,omitempty"`
}

var beforePush = func() {}

func syncRepo(ctx context.Context, s *Store, dir string) (*SyncResult, error) {
	g := newGitRepo(ctx, dir)
	res := &SyncResult{}
	var parent string
	var pushErr error
	for round := range syncRounds {
		tip, err := g.fetch(ctx)
		if err != nil {
			return nil, err
		}
		if round > 0 && tip == parent {
			return nil, pushErr
		}
		var remote snapshot
		if tip != "" {
			if remote, err = g.readSnapshot(ctx, tip); err != nil {
				return nil, err
			}
			imp, err := s.Import(remote.tasks, remote.decisions, remote.memories)
			if err != nil {
				return nil, err
			}
			res.Tasks += imp.Tasks
			res.Decisions += imp.Decisions
			res.Warnings = append(res.Warnings, imp.Warnings...)
		}
		tasks, decisions, err := s.Export()
		if err != nil {
			return nil, err
		}
		if tip != "" && !remote.legacy && bytes.Equal(tasks, remote.tasks) && bytes.Equal(decisions, remote.decisions) {
			return res, nil
		}
		commit, err := g.commit(ctx, tip, tasks, decisions)
		if err != nil {
			return nil, err
		}
		beforePush()
		if _, pushErr = g.run(ctx, nil, "push", "--quiet", "--no-verify", "origin", commit+":"+syncBranch); pushErr == nil {
			res.Pushed, res.Commit = true, commit
			_, err := g.run(ctx, nil, "update-ref", syncTracking, commit)
			return res, err
		}
		parent = tip
	}
	return nil, fmt.Errorf("gave up after %d rounds: %w", syncRounds, pushErr)
}

func quietSync(dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), quietBudget)
	defer cancel()
	if _, err := (&gitRepo{dir: dir}).run(ctx, nil, "rev-parse", "--verify", "--quiet", syncTracking); err != nil {
		return nil
	}
	s, err := openStore()
	if err != nil {
		return nil
	}
	defer s.Close()
	_, err = syncRepo(ctx, s, dir)
	s.RecordSync(err)
	return err
}

// syncStarted says whether this clone has the sync branch, the sign that
// syncing was set up; until then attempts are not recorded.
func syncStarted(dir string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	_, err := (&gitRepo{dir: dir}).run(ctx, nil, "rev-parse", "--verify", "--quiet", syncTracking)
	return err == nil
}

type SyncState struct {
	AttemptedAt  time.Time  `json:"attempted_at"`
	SucceededAt  *time.Time `json:"succeeded_at"`
	Failures     int        `json:"failures"`
	FailingSince *time.Time `json:"failing_since"`
	LastError    string     `json:"last_error,omitempty"`
}

// RecordSync is one statement, so syncs running side by side (the hooks of
// one event run in parallel) each count their failure.
func (s *Store) RecordSync(syncErr error) error {
	now := s.now().Unix()
	if syncErr == nil {
		_, err := s.db.Exec(`INSERT INTO sync_state (id, attempted_at, succeeded_at) VALUES (1, ?, ?)
			ON CONFLICT (id) DO UPDATE SET attempted_at = excluded.attempted_at, succeeded_at = excluded.succeeded_at,
				failures = 0, failing_since = NULL, last_error = ''`, now, now)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO sync_state (id, attempted_at, failures, failing_since, last_error) VALUES (1, ?, 1, ?, ?)
		ON CONFLICT (id) DO UPDATE SET attempted_at = excluded.attempted_at, failures = sync_state.failures + 1,
			failing_since = COALESCE(sync_state.failing_since, excluded.failing_since), last_error = excluded.last_error`,
		now, now, errorLine(syncErr))
	return err
}

func errorLine(err error) string {
	msg := strings.TrimRight(oneLine(err.Error()), ".")
	if r := []rune(msg); len(r) > maxErrorLen {
		msg = string(r[:maxErrorLen]) + "…"
	}
	return msg
}

// SyncState is nil until a sync has been recorded on this machine.
func (s *Store) SyncState() (*SyncState, error) {
	var st SyncState
	var attempted int64
	var succeeded, since sql.NullInt64
	err := s.db.QueryRow("SELECT attempted_at, succeeded_at, failures, failing_since, last_error FROM sync_state WHERE id = 1").
		Scan(&attempted, &succeeded, &st.Failures, &since, &st.LastError)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	st.AttemptedAt, st.SucceededAt, st.FailingSince = unix(attempted), optUnix(succeeded), optUnix(since)
	return &st, nil
}

// syncAlert is the line prime prints while syncing keeps failing, or "".
func syncAlert(st *SyncState, now time.Time) string {
	if st == nil || st.Failures == 0 || st.FailingSince == nil {
		return ""
	}
	stale := st.SucceededAt != nil && now.Sub(*st.SucceededAt) >= alertAfter
	if st.Failures < alertFailures && !stale {
		return ""
	}
	times := "once"
	if st.Failures > 1 {
		times = fmt.Sprintf("%d times in a row", st.Failures)
	}
	return fmt.Sprintf("mini-task sync has been failing since %s (%s), last with: %s. Other machines are not getting this one's tasks and decisions. Run 'mini-task sync' for details.",
		st.FailingSince.Local().Format("2006-01-02 15:04"), times, st.LastError)
}
