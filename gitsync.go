package main

import (
	"bytes"
	"context"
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
	// Claude Code kills a hook after 60 seconds by default, and prime --hook
	// must still print the workflow after syncing.
	quietBudget = 20 * time.Second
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

// fetch returns the commit at the tip of the remote branch, or "" when the
// remote has no such branch yet.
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

func (g *gitRepo) readSnapshot(ctx context.Context, commit string) (tasks, memories []byte, err error) {
	listing, err := g.run(ctx, nil, "ls-tree", "-z", commit)
	if err != nil {
		return nil, nil, err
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
	if tasks, err = read("tasks.jsonl"); err != nil {
		return nil, nil, err
	}
	memories, err = read("memories.jsonl")
	return tasks, memories, err
}

// commit builds the snapshot commit from objects alone, so the working tree,
// the index and the checked-out branch are never touched.
func (g *gitRepo) commit(ctx context.Context, parent string, tasks, memories []byte) (string, error) {
	var tree strings.Builder
	for _, f := range []struct {
		name string
		data []byte
	}{{"memories.jsonl", memories}, {"tasks.jsonl", tasks}} {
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
	// commit.gpgSign would otherwise ask for a signature at the end of every turn.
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
		var remoteTasks, remoteMemories []byte
		if tip != "" {
			if remoteTasks, remoteMemories, err = g.readSnapshot(ctx, tip); err != nil {
				return nil, err
			}
			imp, err := s.Import(remoteTasks, remoteMemories)
			if err != nil {
				return nil, err
			}
			res.Tasks += imp.Tasks
			res.Memories += imp.Memories
			res.Warnings = append(res.Warnings, imp.Warnings...)
		}
		tasks, memories, err := s.Export()
		if err != nil {
			return nil, err
		}
		if tip != "" && bytes.Equal(tasks, remoteTasks) && bytes.Equal(memories, remoteMemories) {
			return res, nil
		}
		commit, err := g.commit(ctx, tip, tasks, memories)
		if err != nil {
			return nil, err
		}
		beforePush()
		// Pre-push hooks guard code; this branch only carries task data.
		if _, pushErr = g.run(ctx, nil, "push", "--quiet", "--no-verify", "origin", commit+":"+syncBranch); pushErr == nil {
			res.Pushed, res.Commit = true, commit
			_, err := g.run(ctx, nil, "update-ref", syncTracking, commit)
			return res, err
		}
		parent = tip
	}
	return nil, fmt.Errorf("gave up after %d rounds: %w", syncRounds, pushErr)
}

// quietSync is sync for hooks. It does nothing until this clone knows the
// sync branch. It returns sync's error for the caller to pick what to show:
// a hook that prints or fails at the end of every turn would get in the
// agent's way.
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
	return err
}
