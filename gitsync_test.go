package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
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
	mustDecide(t, x, DecisionInput{Text: "postgres on x", Key: "db"})
	c := mustCreate(t, y, "docs", 3)
	y.Claim(c.ID, "wy", ttl)
	y.CloseIssue(c.ID, "wy", "written", false)
	mustDecide(t, y, DecisionInput{Text: "free note"})
	mustDecide(t, y, DecisionInput{Text: "postgres on y", Key: "db"})
	mustDecide(t, y, DecisionInput{Text: "scratch", Key: "tmp"})
	y.Forget("tmp", "wy", "")

	if res := syncOK(t, x, xdir); !res.Pushed || res.Tasks != 0 {
		t.Fatalf("first sync = %+v, want a push and nothing imported", res)
	}
	if res := syncOK(t, y, ydir); !res.Pushed || res.Tasks != 2 || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], `under the key "db"`) {
		t.Fatalf("y sync = %+v, want x's 2 tasks, a push and a warning that db was decided on both", res)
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
	if d, err := y.Forget("db", "wy", ""); err != nil || len(d.Supersedes) != 2 {
		t.Fatalf("forget db on y = %+v, %v; want both machines' decisions retracted", d, err)
	}
	syncOK(t, y, ydir)
	syncOK(t, x, xdir)
	syncOK(t, y, ydir)
	requireSame(t, x, y)
	if ds, _ := x.Decisions(DecisionFilter{}); len(ds) != 1 || ds[0].Text != "free note" {
		t.Fatalf("decisions on x = %+v, want only the free note", ds)
	}
	if got, _ := x.Get(c.ID); len(got.DependsOn) != 1 || got.DependsOn[0].ID != b.ID {
		t.Fatalf("%s on x depends on %+v, want %s", c.ID, got.DependsOn, b.ID)
	}

	tip := tipOf(t, origin)
	for _, side := range []struct {
		s   *Store
		dir string
	}{{x, xdir}, {y, ydir}} {
		if res := syncOK(t, side.s, side.dir); res.Pushed || res.Tasks+res.Decisions != 0 {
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
	if st, err := s.SyncState(); st != nil || err != nil {
		t.Fatalf("quiet sync before the branch recorded %+v, %v", st, err)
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

func TestClaimFromAnotherMachineUnderTheSameActorIsNotYours(t *testing.T) {
	const actor = "mini-task"
	origin := newOrigin(t)
	xdir, x := newClone(t, origin)
	ydir, y := newClone(t, origin)
	closed := mustCreate(t, x, "closed on y", 2)
	released := mustCreate(t, x, "released on y", 2)
	edited := mustCreate(t, x, "edited on y", 2)
	for _, is := range []*Issue{closed, released, edited} {
		if _, err := x.Claim(is.ID, actor, ttl); err != nil {
			t.Fatal(err)
		}
	}
	syncOK(t, x, xdir)
	syncOK(t, y, ydir)

	if held, err := y.Heartbeat(actor, "", 0); err != nil || len(held) != 0 {
		t.Fatalf("bulk heartbeat on y = %v, %v; want nothing held", ids(held), err)
	}
	if got, _ := y.Get(edited.ID); got.LeaseExpiresAt != nil {
		t.Fatalf("bulk heartbeat on y put a lease on %s", edited.ID)
	}
	if _, err := y.Heartbeat(actor, edited.ID, 0); err == nil || !strings.Contains(err.Error(), "another machine") {
		t.Fatalf("heartbeat %s on y: err = %v, want claimed on another machine", edited.ID, err)
	}
	if mine, _ := y.List(ListFilter{Status: statusInProgress, Assignee: actor, Leased: true}); len(mine) != 0 {
		t.Fatalf("y lists %s as its own claims", ids(mine))
	}
	if _, _, err := y.CloseIssue(closed.ID, actor, "done", false); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("close without --force on y: err = %v", err)
	}
	if _, err := y.Release(released.ID, actor, false); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("release without --force on y: err = %v", err)
	}
	clockAt(y, time.Now().Add(24*time.Hour))
	if _, rs, err := y.Ready(grace); err != nil || len(rs) != 0 {
		t.Fatalf("ready on y reclaimed %+v, %v", rs, err)
	}
	if got, _ := y.Get(edited.ID); got.Status != statusInProgress || got.Assignee != actor {
		t.Fatalf("%s on y = %+v, want still in progress", edited.ID, got)
	}

	title := "edited on y, renamed"
	if _, err := y.Update(edited.ID, Changes{Title: &title}); err != nil {
		t.Fatal(err)
	}
	syncOK(t, y, ydir)
	syncOK(t, x, xdir)
	got, _ := x.Get(edited.ID)
	if got.Title != title || got.LeaseExpiresAt == nil {
		t.Fatalf("%s on x = %+v, want y's title and x's lease", edited.ID, got)
	}
	if _, err := x.Heartbeat(actor, edited.ID, 0); err != nil {
		t.Fatalf("heartbeat on x after y's edit: %v", err)
	}
	if mine, _ := x.List(ListFilter{Status: statusInProgress, Assignee: actor, Leased: true}); len(mine) != 3 {
		t.Fatalf("x lists %s as its claims, want all three", ids(mine))
	}

	if _, _, err := y.CloseIssue(closed.ID, actor, "done", true); err != nil {
		t.Fatal(err)
	}
	if _, err := y.Release(released.ID, actor, true); err != nil {
		t.Fatal(err)
	}
	syncOK(t, y, ydir)
	syncOK(t, x, xdir)
	if held, err := x.Heartbeat(actor, "", 0); err != nil || ids(held) != edited.ID {
		t.Fatalf("x holds %s, %v; want only %s", ids(held), err, edited.ID)
	}
	if _, err := x.Heartbeat(actor, released.ID, 0); err == nil || !strings.Contains(err.Error(), "status: open") {
		t.Fatalf("heartbeat %s on x after y released it: err = %v", released.ID, err)
	}
}

func TestQuietSyncReturnsTheLegacyClash(t *testing.T) {
	origin := newOrigin(t)
	xdir, x := newClone(t, origin)
	ydir := filepath.Join(t.TempDir(), "clone")
	git(t, filepath.Dir(ydir), "clone", "--quiet", origin, ydir)
	dbDir := t.TempDir()
	t.Setenv("MINI_TASK_DIR", dbDir)
	y, err := OpenStore(filepath.Join(dbDir, dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer y.Close()
	orig := newRef
	t.Cleanup(func() { newRef = orig })
	newRef = func() string { return "mt-1" }
	clockAt(x, time.Unix(1_800_000_000, 0))
	mustCreate(t, x, "x's first task", 2)
	mustCreate(t, y, "y's first task", 2)
	syncOK(t, x, xdir)
	if _, err := syncRepo(context.Background(), y, ydir); !errors.Is(err, errLegacyRefClash) {
		t.Fatalf("sync on y: err = %v, want the legacy clash", err)
	}
	if err := quietSync(ydir); !errors.Is(err, errLegacyRefClash) {
		t.Fatalf("quiet sync on y: err = %v, want the legacy clash", err)
	}
	git(t, ydir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	if err := quietSync(ydir); err == nil || errors.Is(err, errLegacyRefClash) {
		t.Fatalf("quiet sync with an unreachable origin: err = %v, want another failure", err)
	}
}

func TestSyncMovesTheMemoriesOfAnOldBranchIntoDecisions(t *testing.T) {
	origin := newOrigin(t)
	xdir, x := newClone(t, origin)
	ydir, y := newClone(t, origin)
	mustCreate(t, x, "a task", 2)
	tasks, _, _ := x.Export()
	memories := `{"ref":"mm-zobtv5","key":"","text":"bump the minor version","updated_at":1800000000,"deleted_at":null}` + "\n"
	files := t.TempDir()
	var tree strings.Builder
	for name, data := range map[string]string{"memories.jsonl": memories, "tasks.jsonl": string(tasks)} {
		path := filepath.Join(files, name)
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		tree.WriteString("100644 blob " + git(t, xdir, "hash-object", "-w", path) + "\t" + name + "\n")
	}
	cmd := exec.Command("git", "mktree")
	cmd.Dir, cmd.Stdin = xdir, strings.NewReader(tree.String())
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	commit := git(t, xdir, "-c", "user.name=old", "-c", "user.email=old@localhost", "commit-tree", "-m", "old sync", strings.TrimSpace(string(out)))
	git(t, xdir, "push", "--quiet", "origin", commit+":"+syncBranch)

	res := syncOK(t, y, ydir)
	if res.Decisions != 1 || !res.Pushed {
		t.Fatalf("sync of an old branch = %+v, want the memory taken in and a push", res)
	}
	if ds, _ := y.Decisions(DecisionFilter{}); len(ds) != 1 || ds[0].ID != "md-zobtv5" {
		t.Fatalf("decisions = %+v, want md-zobtv5", ds)
	}
	if files := git(t, origin, "ls-tree", "--name-only", syncBranch); files != "decisions.jsonl\ntasks.jsonl" {
		t.Fatalf("branch holds\n%s\nwant decisions.jsonl and tasks.jsonl only", files)
	}
	if res := syncOK(t, y, ydir); res.Pushed || res.Decisions != 0 {
		t.Fatalf("second sync = %+v, want nothing", res)
	}
	syncOK(t, x, xdir)
	requireSame(t, x, y)
}

func TestPrimeSaysWhenSyncKeepsFailing(t *testing.T) {
	origin := newOrigin(t)
	dir := filepath.Join(t.TempDir(), "clone")
	git(t, filepath.Dir(dir), "clone", "--quiet", origin, dir)
	dbDir := t.TempDir()
	t.Setenv("MINI_TASK_DIR", dbDir)
	s, err := OpenStore(filepath.Join(dbDir, dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mustCreate(t, s, "a task", 2)
	state := func() *SyncState {
		t.Helper()
		st, err := s.SyncState()
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	prime := func(args ...string) string {
		t.Helper()
		t.Chdir(t.TempDir())
		out, code := runCaptured(t, append([]string{"prime"}, args...)...)
		if code != 0 {
			t.Fatalf("prime exited %d:\n%s", code, out)
		}
		return out
	}
	gone := filepath.Join(t.TempDir(), "gone.git")

	git(t, dir, "remote", "set-url", "origin", gone)
	t.Chdir(dir)
	if _, code := runCaptured(t, "sync"); code == 0 {
		t.Fatal("sync to a missing origin succeeded")
	}
	if st := state(); st != nil {
		t.Fatalf("a failed sync before the branch existed was recorded: %+v", st)
	}

	git(t, dir, "remote", "set-url", "origin", origin)
	t.Chdir(dir)
	if out, code := runCaptured(t, "sync"); code != 0 {
		t.Fatalf("sync exited %d:\n%s", code, out)
	}
	if st := state(); st == nil || st.SucceededAt == nil || st.Failures != 0 {
		t.Fatalf("after the first sync: %+v, want a success", st)
	}

	git(t, dir, "remote", "set-url", "origin", gone)
	quietSync(dir)
	quietSync(dir)
	if out := prime(); strings.Contains(out, "failing") {
		t.Fatalf("prime spoke up after 2 failures:\n%s", out)
	}
	quietSync(dir)
	st := state()
	if st.Failures != 3 || st.FailingSince == nil || !strings.Contains(st.LastError, "git fetch") || strings.Contains(st.LastError, "\n") {
		t.Fatalf("after 3 failures: %+v", st)
	}
	out := prime()
	line, rest, _ := strings.Cut(out, "\n")
	for _, want := range []string{"failing since " + st.FailingSince.Local().Format("2006-01-02 15:04"), "3 times", st.LastError, "Run 'mini-task sync'"} {
		if !strings.Contains(line, want) {
			t.Errorf("prime's first line %q lacks %q", line, want)
		}
	}
	if !strings.HasPrefix(strings.TrimLeft(rest, "\n"), "# mini-task") {
		t.Errorf("the sync line is not right before the workflow:\n%s", out)
	}
	var js struct {
		Sync *struct {
			Failures  int    `json:"failures"`
			LastError string `json:"last_error"`
			Alert     string `json:"alert"`
		} `json:"sync"`
	}
	if err := json.Unmarshal([]byte(prime("--json")), &js); err != nil || js.Sync == nil || js.Sync.Failures != 3 || js.Sync.Alert != line {
		t.Fatalf("prime --json sync = %+v, %v", js.Sync, err)
	}
	if blob := git(t, origin, "show", syncBranch+":tasks.jsonl") + git(t, origin, "show", syncBranch+":decisions.jsonl"); strings.Contains(blob, "gone.git") {
		t.Fatalf("the failure reached the sync branch:\n%s", blob)
	}

	git(t, dir, "remote", "set-url", "origin", origin)
	if err := quietSync(dir); err != nil {
		t.Fatal(err)
	}
	if st := state(); st.Failures != 0 || st.FailingSince != nil || st.LastError != "" {
		t.Fatalf("after a success: %+v, want the failures cleared", st)
	}
	if out := prime(); strings.Contains(out, "failing") {
		t.Fatalf("prime still speaks up after a success:\n%s", out)
	}
	if !strings.Contains(prime("--json"), `"sync": {`) {
		t.Fatal("prime --json has no sync state")
	}
}

func TestSyncAlertAfterADay(t *testing.T) {
	now := time.Now()
	ago := func(d time.Duration) *time.Time { at := now.Add(-d); return &at }
	for _, c := range []struct {
		name string
		st   *SyncState
		want bool
	}{
		{"never synced", nil, false},
		{"fine", &SyncState{SucceededAt: ago(48 * time.Hour)}, false},
		{"one failure within a day", &SyncState{SucceededAt: ago(23 * time.Hour), Failures: 1, FailingSince: ago(time.Hour)}, false},
		{"one failure a day after the last success", &SyncState{SucceededAt: ago(alertAfter), Failures: 1, FailingSince: ago(time.Hour)}, true},
		{"two failures, never succeeded", &SyncState{Failures: 2, FailingSince: ago(72 * time.Hour)}, false},
		{"three failures", &SyncState{SucceededAt: ago(time.Minute), Failures: 3, FailingSince: ago(time.Minute)}, true},
	} {
		if got := syncAlert(c.st, now); (got != "") != c.want {
			t.Errorf("%s: alert = %q, want one: %v", c.name, got, c.want)
		}
	}
}

func TestRecordSyncCountsFailuresFromParallelSyncs(t *testing.T) {
	x, path := newStore(t)
	mustCreate(t, x, "a task", 2)
	mustDecide(t, x, DecisionInput{Text: "a decision"})
	before := export(t, x)
	y, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer y.Close()
	start := clockAt(x, time.Unix(1_800_000_000, 0))
	clockAt(y, start.Add(time.Hour))

	const each = 20
	var wg sync.WaitGroup
	for _, s := range []*Store{x, y} {
		wg.Go(func() {
			for range each {
				if err := s.RecordSync(errors.New("offline\nsecond line")); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	st, err := x.SyncState()
	if err != nil {
		t.Fatal(err)
	}
	if st.Failures != 2*each || st.LastError != "offline second line" || st.SucceededAt != nil {
		t.Fatalf("after %d failures from two stores: %+v", 2*each, st)
	}
	if !st.FailingSince.Equal(*start) && !st.FailingSince.Equal(start.Add(time.Hour)) {
		t.Fatalf("failing since %v, want the first failure's time", st.FailingSince)
	}
	if got := export(t, x); got != before {
		t.Fatalf("the sync state reached the export:\n%s", got)
	}

	if err := y.RecordSync(nil); err != nil {
		t.Fatal(err)
	}
	if st, _ := x.SyncState(); st.Failures != 0 || st.FailingSince != nil || st.LastError != "" || !st.SucceededAt.Equal(start.Add(time.Hour)) {
		t.Fatalf("after a success: %+v", st)
	}
}
