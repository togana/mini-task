package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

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
	origin := filepath.Join(t.TempDir(), "origin.git")
	git(t, filepath.Dir(origin), "init", "--quiet", "--bare", origin)
	return origin
}

func newClone(t *testing.T, origin string) (string, *Store) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "clone")
	git(t, filepath.Dir(dir), "clone", "--quiet", origin, dir)
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := git(t, dir, "rev-parse", "--absolute-git-dir"); got != filepath.Join(real, ".git") {
		t.Fatalf("git in %s resolves to %s", dir, got)
	}
	s, _ := newStore(t)
	return dir, s
}

func syncOK(t *testing.T, s *Store, dir string) *SyncResult {
	t.Helper()
	res, err := syncRepo(context.Background(), s, dir)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func tipOf(t *testing.T, origin string) string {
	t.Helper()
	return git(t, origin, "rev-parse", "--verify", "--quiet", syncBranch)
}

func requireSame(t *testing.T, x, y *Store) {
	t.Helper()
	if ex, ey := export(t, x), export(t, y); ex != ey {
		t.Fatalf("databases differ:\n%s\n%s", ex, ey)
	}
}

func TestSyncBetweenTwoClonesConverges(t *testing.T) {
	origin := newOrigin(t)
	xdir, x := newClone(t, origin)
	ydir, y := newClone(t, origin)

	a := mustCreate(t, x, "schema", 1)
	b := mustCreate(t, x, "api", 2, a.ID)
	x.Claim(a.ID, "wx", ttl)
	x.Remember("db", "postgres on x")
	c := mustCreate(t, y, "docs", 3)
	y.Claim(c.ID, "wy", ttl)
	y.CloseIssue(c.ID, "wy", "written", false)
	y.Remember("", "free note")
	y.Remember("db", "postgres on y")
	y.Remember("tmp", "scratch")
	y.Forget("tmp")

	if res := syncOK(t, x, xdir); !res.Pushed || res.Tasks != 0 {
		t.Fatalf("first sync = %+v, want a push and nothing imported", res)
	}
	if res := syncOK(t, y, ydir); !res.Pushed || res.Tasks != 2 {
		t.Fatalf("y sync = %+v, want x's 2 tasks and a push", res)
	}
	if res := syncOK(t, x, xdir); res.Pushed || res.Tasks != 1 {
		t.Fatalf("x sync = %+v, want y's task and no push", res)
	}
	requireSame(t, x, y)
	if got, _ := y.Get(a.ID); got.Status != statusInProgress || got.Assignee != "wx" {
		t.Fatalf("x's claim on y = %+v", got)
	}

	x.CloseIssue(a.ID, "wx", "done", false)
	if err := y.AddDep(c.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := y.Forget("db"); err != nil {
		t.Fatal(err)
	}
	syncOK(t, y, ydir)
	syncOK(t, x, xdir)
	syncOK(t, y, ydir)
	requireSame(t, x, y)
	if ms, _ := x.Memories(); len(ms) != 1 || ms[0].Text != "free note" {
		t.Fatalf("memories on x = %+v, want only the free note", ms)
	}
	if got, _ := x.Get(c.ID); len(got.DependsOn) != 1 || got.DependsOn[0].ID != b.ID {
		t.Fatalf("%s on x depends on %+v, want %s", c.ID, got.DependsOn, b.ID)
	}

	tip := tipOf(t, origin)
	for _, side := range []struct {
		s   *Store
		dir string
	}{{x, xdir}, {y, ydir}} {
		if res := syncOK(t, side.s, side.dir); res.Pushed || res.Tasks+res.Memories != 0 {
			t.Fatalf("settled sync = %+v, want nothing", res)
		}
	}
	if got := tipOf(t, origin); got != tip {
		t.Fatalf("settled syncs moved the branch from %s to %s", tip, got)
	}
	if got := git(t, xdir, "status", "--porcelain"); got != "" {
		t.Fatalf("sync touched the working tree:\n%s", got)
	}
}

func TestSyncRetriesWhenAnotherClonePushesFirst(t *testing.T) {
	origin := newOrigin(t)
	xdir, x := newClone(t, origin)
	ydir, y := newClone(t, origin)
	mustCreate(t, x, "first", 2)
	syncOK(t, x, xdir)
	syncOK(t, y, ydir)
	mustCreate(t, x, "from x", 2)
	mustCreate(t, y, "from y", 2)

	orig := beforePush
	t.Cleanup(func() { beforePush = orig })
	beforePush = func() {
		beforePush = orig
		syncOK(t, y, ydir)
	}
	res := syncOK(t, x, xdir)
	if !res.Pushed || res.Tasks != 1 {
		t.Fatalf("x sync = %+v, want y's task taken in on the retry and a push", res)
	}
	tip := tipOf(t, origin)
	if res := syncOK(t, y, ydir); res.Pushed || res.Tasks != 1 {
		t.Fatalf("y sync = %+v, want x's task and no push", res)
	}
	requireSame(t, x, y)
	if got := tipOf(t, origin); got != tip {
		t.Fatal("y pushed after taking in x's merge")
	}
	if n := git(t, origin, "rev-list", "--count", syncBranch); n != "3" {
		t.Fatalf("branch has %s commits, want 3", n)
	}
}

func TestQuietSyncWaitsForTheBranch(t *testing.T) {
	origin := newOrigin(t)
	dir := filepath.Join(t.TempDir(), "clone")
	git(t, filepath.Dir(dir), "clone", "--quiet", origin, dir)
	dbDir := filepath.Join(t.TempDir(), "db")
	t.Setenv("MINI_TASK_DIR", dbDir)

	quietSync(dir)
	quietSync(t.TempDir())
	if _, err := os.Stat(dbDir); !os.IsNotExist(err) {
		t.Fatalf("quiet sync created %s", dbDir)
	}
	os.MkdirAll(dbDir, 0o755)
	s, err := OpenStore(filepath.Join(dbDir, dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mustCreate(t, s, "local only", 2)
	quietSync(dir)
	if refs := git(t, dir, "for-each-ref"); refs != "" {
		t.Fatalf("quiet sync created refs:\n%s", refs)
	}
	if refs := git(t, origin, "for-each-ref"); refs != "" {
		t.Fatalf("quiet sync pushed:\n%s", refs)
	}

	syncOK(t, s, dir)
	tip := tipOf(t, origin)
	mustCreate(t, s, "after opting in", 2)
	quietSync(dir)
	if tipOf(t, origin) == tip {
		t.Fatal("quiet sync did not push once the branch existed")
	}

	git(t, dir, "remote", "remove", "origin")
	if _, err := syncRepo(context.Background(), s, dir); err == nil {
		t.Fatal("sync without an origin succeeded")
	}
}
