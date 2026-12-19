package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	ttl   = 30 * time.Minute
	grace = 10 * time.Minute
)

func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "with space", dbName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

func mustCreate(t *testing.T, s *Store, title string, prio int, needs ...string) *Issue {
	t.Helper()
	is, err := s.Create(title, "", prio, needs)
	if err != nil {
		t.Fatal(err)
	}
	return is
}

func ids(issues []*Issue) string {
	var out []string
	for _, is := range issues {
		out = append(out, is.ID)
	}
	return strings.Join(out, ",")
}

func TestReadyFollowsDependencies(t *testing.T) {
	s, _ := newStore(t)
	a := mustCreate(t, s, "design schema", 2)
	b := mustCreate(t, s, "implement api", 2, a.ID)
	mustCreate(t, s, "write e2e tests", 2, b.ID)
	u := mustCreate(t, s, "urgent fix", 0)

	ready, _, err := s.Ready(grace)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := ids(ready), ids([]*Issue{u, a}); got != want {
		t.Fatalf("ready = %s, want %s (priority first, blocked ones hidden)", got, want)
	}

	if _, err := s.Claim(a.ID, "w1", ttl); err != nil {
		t.Fatal(err)
	}
	_, unblocked, err := s.CloseIssue(a.ID, "w1", "done", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(unblocked); got != b.ID {
		t.Fatalf("unblocked = %s, want %s", got, b.ID)
	}
	ready, _, _ = s.Ready(grace)
	if got, want := ids(ready), ids([]*Issue{u, b}); got != want {
		t.Fatalf("ready after close = %s, want %s", got, want)
	}
}

// Many workers, each with its own connection as separate processes would
// have, drain one queue: every task must be claimed exactly once.
func TestClaimNextIsExclusive(t *testing.T) {
	s, path := newStore(t)
	const tasks, workers = 40, 12
	for i := 0; i < tasks; i++ {
		mustCreate(t, s, fmt.Sprintf("task %d", i), 2)
	}
	var mu sync.Mutex
	claimedBy := map[string]string{}
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			ws, err := OpenStore(path)
			if err != nil {
				errs <- err
				return
			}
			defer ws.Close()
			for {
				is, _, err := ws.ClaimNext(name, ttl, grace)
				if err != nil {
					errs <- err
					return
				}
				if is == nil {
					return
				}
				mu.Lock()
				if prev, dup := claimedBy[is.ID]; dup {
					errs <- fmt.Errorf("%s claimed by both %s and %s", is.ID, prev, name)
				}
				claimedBy[is.ID] = name
				mu.Unlock()
			}
		}(fmt.Sprintf("w%d", w))
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if len(claimedBy) != tasks {
		t.Fatalf("claimed %d tasks, want %d", len(claimedBy), tasks)
	}
}

func TestClaimOneTaskHasOneWinner(t *testing.T) {
	s, path := newStore(t)
	is := mustCreate(t, s, "contested", 2)
	const workers = 10
	var wg sync.WaitGroup
	wins := make(chan string, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			ws, err := OpenStore(path)
			if err != nil {
				t.Error(err)
				return
			}
			defer ws.Close()
			if _, err := ws.Claim(is.ID, name, ttl); err == nil {
				wins <- name
			}
		}(fmt.Sprintf("w%d", w))
	}
	wg.Wait()
	close(wins)
	if n := len(wins); n != 1 {
		t.Fatalf("%d workers won the claim, want exactly 1", n)
	}
}

func TestClaimRefusesBlockedAndTaken(t *testing.T) {
	s, _ := newStore(t)
	a := mustCreate(t, s, "first", 2)
	b := mustCreate(t, s, "second", 2, a.ID)

	if _, err := s.Claim(b.ID, "w1", ttl); err == nil || !strings.Contains(err.Error(), "blocked by "+a.ID) {
		t.Fatalf("claim of blocked task: err = %v, want blocked by %s", err, a.ID)
	}
	if _, err := s.Claim(a.ID, "w1", ttl); err != nil {
		t.Fatal(err)
	}
	// Not idempotent on purpose: agents that share an actor name still exclude each other.
	if _, err := s.Claim(a.ID, "w1", ttl); err == nil {
		t.Fatal("second claim of the same task succeeded")
	}
	if _, _, err := s.CloseIssue(a.ID, "w2", "", false); err == nil {
		t.Fatal("another actor closed a claimed task without --force")
	}
}

func TestLeaseExpiryAndReclaim(t *testing.T) {
	s, _ := newStore(t)
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	is := mustCreate(t, s, "long job", 2)
	now = now.Add(time.Hour)
	got, err := s.Claim(is.ID, "w1", ttl)
	if err != nil {
		t.Fatal(err)
	}
	if got.StartedAt == nil || !got.StartedAt.Equal(now) || !got.CreatedAt.Equal(now.Add(-time.Hour)) {
		t.Fatalf("created %v, started %v; want started one hour after created", got.CreatedAt, got.StartedAt)
	}
	firstStart := now

	for i := 0; i < 5; i++ {
		now = now.Add(20 * time.Minute)
		if _, err := s.Heartbeat("w1", "", 0); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.Reclaim(grace); len(got) != 0 {
			t.Fatalf("reclaimed a live lease: %+v", got)
		}
	}

	now = now.Add(ttl + grace - time.Second)
	if got, _ := s.Reclaim(grace); len(got) != 0 {
		t.Fatalf("reclaimed inside the grace window: %+v", got)
	}
	now = now.Add(2 * time.Second)
	next, reclaimed, err := s.ClaimNext("w2", ttl, grace)
	if err != nil {
		t.Fatal(err)
	}
	if len(reclaimed) != 1 || reclaimed[0].PreviousOwner != "w1" {
		t.Fatalf("reclaimed = %+v, want %s from w1", reclaimed, is.ID)
	}
	if next == nil || next.ID != is.ID || next.Assignee != "w2" {
		t.Fatalf("w2 claimed %+v, want %s", next, is.ID)
	}
	if !next.StartedAt.Equal(now) || next.StartedAt.Equal(firstStart) {
		t.Fatalf("started_at = %v, want the time of the new claim %v", next.StartedAt, now)
	}
	now = now.Add(25 * time.Minute)
	done, _, err := s.CloseIssue(is.ID, "w2", "done", false)
	if err != nil || done.ClosedAt.Sub(*done.StartedAt) != 25*time.Minute {
		t.Fatalf("closed %+v, %v; want 25m between start and close", done, err)
	}

	if _, err := s.Heartbeat("w1", is.ID, 0); err == nil || !strings.Contains(err.Error(), "stop working") {
		t.Fatalf("stale owner heartbeat: err = %v, want a stop message", err)
	}
	if held, err := s.Heartbeat("w1", "", 0); err != nil || len(held) != 0 {
		t.Fatalf("stale owner bulk heartbeat = %v, %v; want none, nil", held, err)
	}
}

func TestHeartbeatTTL(t *testing.T) {
	s, _ := newStore(t)
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	is := mustCreate(t, s, "job", 2)
	if _, err := s.Claim(is.ID, "w1", 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	held, err := s.Heartbeat("w1", is.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if want := now.Add(2 * time.Hour).UTC(); !held[0].LeaseExpiresAt.Equal(want) {
		t.Fatalf("lease = %v, want %v (heartbeat keeps the claim's own length)", held[0].LeaseExpiresAt, want)
	}
	held, _ = s.Heartbeat("w1", is.ID, 5*time.Minute)
	if want := now.Add(5 * time.Minute).UTC(); !held[0].LeaseExpiresAt.Equal(want) {
		t.Fatalf("lease = %v, want %v after --ttl 5m", held[0].LeaseExpiresAt, want)
	}
}

func TestReleaseAndReopen(t *testing.T) {
	s, _ := newStore(t)
	is := mustCreate(t, s, "job", 2)
	s.Claim(is.ID, "w1", ttl)
	if _, err := s.Release(is.ID, "w2", false); err == nil {
		t.Fatal("another actor released a claim without --force")
	}
	got, err := s.Release(is.ID, "w1", false)
	if err != nil || got.Status != statusOpen || got.Assignee != "" {
		t.Fatalf("release = %+v, %v", got, err)
	}
	s.CloseIssue(is.ID, "w1", "done", false)
	got, err = s.Reopen(is.ID)
	if err != nil || got.Status != statusOpen || got.ClosedAt != nil {
		t.Fatalf("reopen = %+v, %v", got, err)
	}
}

func TestDependencyCycleRejected(t *testing.T) {
	s, _ := newStore(t)
	a := mustCreate(t, s, "a", 2)
	b := mustCreate(t, s, "b", 2, a.ID)
	c := mustCreate(t, s, "c", 2, b.ID)
	if err := s.AddDep(a.ID, c.ID); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("a -> c with c -> b -> a: err = %v, want a cycle error", err)
	}
	if err := s.AddDep(a.ID, a.ID); err == nil {
		t.Fatal("self dependency accepted")
	}
	if err := s.AddDep(a.ID, "mt-99"); err == nil {
		t.Fatal("dependency on a missing task accepted")
	}
	if err := s.RemoveDep(b.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.AddDep(a.ID, c.ID); err != nil {
		t.Fatalf("after removing b -> a the edge is legal: %v", err)
	}
}

func TestListSortByTime(t *testing.T) {
	s, _ := newStore(t)
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	low := mustCreate(t, s, "old, low priority", 4)
	now = now.Add(time.Minute)
	high := mustCreate(t, s, "new, urgent", 0)
	now = now.Add(time.Minute)
	s.Claim(high.ID, "w1", ttl)

	for sort, want := range map[string]string{
		"":        high.ID + "," + low.ID,
		"created": low.ID + "," + high.ID,
		"started": high.ID + "," + low.ID,
	} {
		got, err := s.List(ListFilter{Sort: sort})
		if err != nil || ids(got) != want {
			t.Errorf("sort %q = %s, %v; want %s", sort, ids(got), err, want)
		}
	}
	if _, err := s.List(ListFilter{Sort: "bogus"}); err == nil {
		t.Error("unknown sort accepted")
	}
}

var memoryRefPattern = regexp.MustCompile(`^mm-[a-z2-7]{6}$`)

func TestMemories(t *testing.T) {
	s, _ := newStore(t)
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	free, _ := s.Remember("", "tests need docker running")
	s.Remember("api.v2", "old")
	keyed, _ := s.Remember("api.v2", "v2 lives under /internal/api2")
	ms, _ := s.Memories()
	if len(ms) != 2 || ms[1].Text != "v2 lives under /internal/api2" {
		t.Fatalf("memories = %+v, want 2 with the key replaced", ms)
	}
	if !memoryRefPattern.MatchString(free.ID) || keyed.ID != keyRef("api.v2") || ms[1].ID != keyed.ID {
		t.Fatalf("refs %s, %s; want a random one and %s", free.ID, keyed.ID, keyRef("api.v2"))
	}
	if !keyed.UpdatedAt.Equal(now.Add(time.Second)) {
		t.Fatalf("updated_at = %v, want one second past the replaced version", keyed.UpdatedAt)
	}
	if ref, err := s.Forget("api.v2"); err != nil || ref != keyed.ID {
		t.Fatalf("forget by key = %s, %v", ref, err)
	}
	if _, err := s.Forget("api.v2"); err == nil || !strings.Contains(err.Error(), "already forgotten") {
		t.Fatalf("second forget: err = %v, want already forgotten", err)
	}
	if _, err := s.Forget("#" + strings.ToUpper(strings.TrimPrefix(free.ID, "mm-"))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Forget("nope"); err == nil {
		t.Fatal("forgetting a missing memory succeeded")
	}
	if ms, _ := s.Memories(); len(ms) != 0 {
		t.Fatalf("memories after forgetting = %+v, want none", ms)
	}
	again, err := s.Remember("api.v2", "back")
	if err != nil || again.ID != keyed.ID {
		t.Fatalf("remember after forget = %+v, %v; want %s revived", again, err, keyed.ID)
	}
	if ms, _ := s.Memories(); len(ms) != 1 || ms[0].Text != "back" {
		t.Fatalf("memories after reviving = %+v", ms)
	}
}

func TestDependencyChangesBumpTheDependent(t *testing.T) {
	s, _ := newStore(t)
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	a := mustCreate(t, s, "a", 2)
	b := mustCreate(t, s, "b", 2)
	now = now.Add(time.Minute)
	if err := s.AddDep(b.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(b.ID); !got.UpdatedAt.Equal(now) {
		t.Fatalf("b updated_at = %v after dep add, want %v", got.UpdatedAt, now)
	}
	if got, _ := s.Get(a.ID); got.UpdatedAt.Equal(now) {
		t.Fatal("dep add bumped the blocker")
	}
	if err := s.RemoveDep(b.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(b.ID); !got.UpdatedAt.Equal(now.Add(time.Second)) {
		t.Fatalf("b updated_at = %v after dep rm in the same second, want %v", got.UpdatedAt, now.Add(time.Second))
	}
}

func TestSetupClaudeKeepsSettingsAndIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".claude", "settings.json")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(`{"permissions":{"allow":["Bash(ls:*)"]},"hooks":{"PostToolUse":[{"matcher":"Edit","hooks":[{"type":"command","command":"gofmt -l ."}]}]}}`), 0o644)

	added, err := setupClaude(path)
	if err != nil || len(added) != 3 {
		t.Fatalf("first run added %v, %v; want 3 hooks", added, err)
	}
	again, err := setupClaude(path)
	if err != nil || len(again) != 0 {
		t.Fatalf("second run added %v, %v; want nothing", again, err)
	}
	data, _ := os.ReadFile(path)
	var cfg struct {
		Permissions map[string][]string `json:"permissions"`
		Hooks       map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct{ Type, Command string }
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Permissions["allow"]) != 1 {
		t.Fatalf("existing permissions lost: %s", data)
	}
	if len(cfg.Hooks["PostToolUse"]) != 2 || cfg.Hooks["PostToolUse"][0].Hooks[0].Command != "gofmt -l ." {
		t.Fatalf("existing hook lost or reordered: %s", data)
	}
	if got := cfg.Hooks["SessionStart"][0].Hooks[0].Command; got != primeHook {
		t.Fatalf("SessionStart hook = %q", got)
	}
	if got := cfg.Hooks["Stop"][0].Hooks[0].Command; got != syncHook {
		t.Fatalf("Stop hook = %q", got)
	}

	bad := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(bad, []byte("{not json"), 0o644)
	if _, err := setupClaude(bad); err == nil {
		t.Fatal("invalid settings file was overwritten")
	}
	if data, _ := os.ReadFile(bad); string(data) != "{not json" {
		t.Fatal("invalid settings file was modified")
	}
}

func TestWriteAgentsSection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "AGENTS.md")
	os.WriteFile(path, []byte("# Project\n\nBuild with make.\n"), 0o644)
	for i := 0; i < 2; i++ {
		if err := writeAgentsSection(path); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(path)
	text := string(data)
	if !strings.HasPrefix(text, "# Project\n\nBuild with make.\n\n"+agentsStart) {
		t.Fatalf("existing text changed:\n%s", text)
	}
	if strings.Count(text, agentsStart) != 1 {
		t.Fatalf("section written twice:\n%s", text)
	}
}

func TestNormalizeRef(t *testing.T) {
	for in, want := range map[string]string{
		"mt-12": "mt-12", "12": "mt-12", "MT-3": "mt-3", "#7": "mt-7",
		" mt-K3XQ7D ": "mt-k3xq7d", "K3XQ7D": "mt-k3xq7d", "#k3xq7d": "mt-k3xq7d",
	} {
		if got, err := normalizeRef(in); err != nil || got != want {
			t.Errorf("normalizeRef(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "  ", "mt-", "#", "#mt-"} {
		if got, err := normalizeRef(in); err == nil {
			t.Errorf("normalizeRef(%q) = %q, want an error", in, got)
		}
	}
}

var refPattern = regexp.MustCompile(`^mt-[a-z2-7]{6}$`)

func TestNewRefsResolveInAnyForm(t *testing.T) {
	s, _ := newStore(t)
	is := mustCreate(t, s, "job", 2)
	if !refPattern.MatchString(is.ID) {
		t.Fatalf("ref %q does not match %s", is.ID, refPattern)
	}
	suffix := strings.TrimPrefix(is.ID, "mt-")
	for _, in := range []string{"MT-" + strings.ToUpper(suffix), "#" + suffix, suffix} {
		ref, err := normalizeRef(in)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.Get(ref); err != nil || got.ID != is.ID {
			t.Errorf("Get(%q) = %v, %v; want %s", in, got, err, is.ID)
		}
	}
	if _, err := s.Get("mt-zzzzzz"); err == nil || err.Error() != "mt-zzzzzz not found" {
		t.Fatalf("Get of a missing ref: err = %v", err)
	}
}

func TestCreateRetriesOnRefCollision(t *testing.T) {
	s, _ := newStore(t)
	orig := newRef
	t.Cleanup(func() { newRef = orig })
	calls := 0
	newRef = func() string {
		calls++
		if calls <= 2 {
			return "mt-aaaaaa"
		}
		return orig()
	}
	a := mustCreate(t, s, "first", 2)
	b := mustCreate(t, s, "second", 2)
	if a.ID != "mt-aaaaaa" || b.ID == a.ID || !refPattern.MatchString(b.ID) || calls != 3 {
		t.Fatalf("refs %s, %s after %d calls; want mt-aaaaaa, then a fresh ref on the third call", a.ID, b.ID, calls)
	}
}

func schemaOf(t *testing.T, s *Store) string {
	t.Helper()
	rows, err := s.db.Query("SELECT type, name, COALESCE(sql, '') FROM sqlite_master ORDER BY type, name")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var typ, name, text string
		if err := rows.Scan(&typ, &name, &text); err != nil {
			t.Fatal(err)
		}
		out = append(out, typ+" "+name+": "+text)
	}
	return strings.Join(out, "\n")
}

func userVersion(t *testing.T, s *Store) int {
	t.Helper()
	var v int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func writeV2(t *testing.T, path string, stmts ...string) {
	t.Helper()
	v2, err := os.ReadFile("testdata/schema_v2.sql")
	if err != nil {
		t.Fatal(err)
	}
	old, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	for _, q := range append([]string{string(v2)}, stmts...) {
		if _, err := old.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConcurrentOpensMigrateOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), dbName)
	writeV2(t, path)
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := OpenStore(path)
			if err != nil {
				t.Error(err)
				return
			}
			s.Close()
		}()
	}
	wg.Wait()
}

func TestMigrateFromSchema2(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	path := filepath.Join(t.TempDir(), dbName)
	n, lease := now.Unix(), now.Add(time.Hour).Unix()
	writeV2(t, path,
		fmt.Sprintf(`INSERT INTO issues (title, priority, created_at, updated_at) VALUES
			('design', 2, %[1]d, %[1]d), ('api', 2, %[1]d, %[1]d), ('urgent', 0, %[1]d, %[1]d)`, n),
		fmt.Sprintf(`INSERT INTO issues (title, priority, status, assignee, lease_expires_at, lease_ttl, started_at, created_at, updated_at)
			VALUES ('held', 1, 'in_progress', 'w1', %d, 1800, %d, %d, %d)`, lease, n, n, n),
		`INSERT INTO deps (issue_id, depends_on_id) VALUES (2, 1)`,
		fmt.Sprintf(`INSERT INTO memories (key, text, updated_at) VALUES
			(NULL, 'free one', %[1]d), ('build', 'make all', %[1]d), (NULL, 'free two', %[1]d)`, n))

	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }
	if v := userVersion(t, s); v != schemaVersion {
		t.Fatalf("user_version = %d, want %d", v, schemaVersion)
	}
	fresh, _ := newStore(t)
	if got, want := schemaOf(t, s), schemaOf(t, fresh); got != want {
		t.Fatalf("migrated schema differs from a fresh one:\n%s\n---\n%s", got, want)
	}
	all, err := s.List(ListFilter{All: true, Sort: "created"})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(all); got != "mt-1,mt-2,mt-3,mt-4" {
		t.Fatalf("refs = %s, want mt-1,mt-2,mt-3,mt-4", got)
	}
	if all[1].BlockedBy == nil || all[1].BlockedBy[0] != "mt-1" {
		t.Fatalf("mt-2 blocked_by = %v, want [mt-1]", all[1].BlockedBy)
	}
	d, err := s.Get("mt-2")
	if err != nil || len(d.DependsOn) != 1 || d.DependsOn[0].ID != "mt-1" {
		t.Fatalf("mt-2 depends_on = %+v, %v; want mt-1", d, err)
	}
	d, err = s.Get("mt-1")
	if err != nil || len(d.Blocks) != 1 || d.Blocks[0].ID != "mt-2" {
		t.Fatalf("mt-1 blocks = %+v, %v; want mt-2", d, err)
	}
	ready, _, err := s.Ready(grace)
	if err != nil || ids(ready) != "mt-3,mt-1" {
		t.Fatalf("ready = %s, %v; want mt-3,mt-1", ids(ready), err)
	}
	if _, err := s.Claim("mt-3", "w2", ttl); err != nil {
		t.Fatal(err)
	}
	held, err := s.Heartbeat("w1", "mt-4", 0)
	if want := now.Add(30 * time.Minute).UTC(); err != nil || len(held) != 1 || !held[0].LeaseExpiresAt.Equal(want) {
		t.Fatalf("heartbeat mt-4 = %+v, %v; want lease until %v", held, err, want)
	}
	is := mustCreate(t, s, "new", 2, "mt-1")
	if !refPattern.MatchString(is.ID) || len(is.BlockedBy) != 1 || is.BlockedBy[0] != "mt-1" {
		t.Fatalf("new task = %+v, want a new-format ref blocked by mt-1", is)
	}
	ms, err := s.Memories()
	if err != nil || len(ms) != 3 {
		t.Fatalf("memories = %+v, %v; want 3", ms, err)
	}
	if ms[1].ID != "mm-irlvz5" || !memoryRefPattern.MatchString(ms[0].ID) || !memoryRefPattern.MatchString(ms[2].ID) || ms[0].ID == ms[2].ID {
		t.Fatalf("memory refs = %s, %s, %s; want random, mm-irlvz5, random", ms[0].ID, ms[1].ID, ms[2].ID)
	}
	before := schemaOf(t, s)
	s.Close()

	again, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if v := userVersion(t, again); v != schemaVersion || schemaOf(t, again) != before {
		t.Fatalf("second open changed the database (user_version %d)", v)
	}
	if all, _ := again.List(ListFilter{All: true, Sort: "created"}); ids(all) != "mt-1,mt-2,mt-3,mt-4,"+is.ID {
		t.Fatalf("refs after reopening = %s", ids(all))
	}
}
