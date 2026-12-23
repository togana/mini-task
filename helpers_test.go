package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func clockAt(s *Store, at time.Time) *time.Time {
	s.now = func() time.Time { return at }
	return &at
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func newOrigin(t *testing.T) string {
	t.Helper()
	isolateGit(t)
	origin := filepath.Join(t.TempDir(), "origin.git")
	git(t, filepath.Dir(origin), "init", "--quiet", "--bare", origin)
	return origin
}

func isolateGit(t *testing.T) {
	t.Helper()
	// git rebase --exec and git hooks export GIT_DIR and the like, which would
	// point every git call in these tests at the repository running them.
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "GIT_") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// git reads $XDG_CONFIG_HOME/git/ignore even without a global config.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}
