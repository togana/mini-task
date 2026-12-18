package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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

func mustCreate(t *testing.T, s *Store, title string, prio int, needs ...int64) *Issue {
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
	b := mustCreate(t, s, "implement api", 2, a.num)
	mustCreate(t, s, "write e2e tests", 2, b.num)
	mustCreate(t, s, "urgent fix", 0)

	ready, _, err := s.Ready(grace)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(ready); got != "mt-4,mt-1" {
		t.Fatalf("ready = %s, want mt-4,mt-1 (priority first, blocked ones hidden)", got)
	}

	if _, err := s.Claim(a.num, "w1", ttl); err != nil {
		t.Fatal(err)
	}
	_, unblocked, err := s.CloseIssue(a.num, "w1", "done", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(unblocked); got != "mt-2" {
		t.Fatalf("unblocked = %s, want mt-2", got)
	}
	ready, _, _ = s.Ready(grace)
	if got := ids(ready); got != "mt-4,mt-2" {
		t.Fatalf("ready after close = %s, want mt-4,mt-2", got)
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
			if _, err := ws.Claim(is.num, name, ttl); err == nil {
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
	b := mustCreate(t, s, "second", 2, a.num)

	if _, err := s.Claim(b.num, "w1", ttl); err == nil || !strings.Contains(err.Error(), "blocked by mt-1") {
		t.Fatalf("claim of blocked task: err = %v, want blocked by mt-1", err)
	}
	if _, err := s.Claim(a.num, "w1", ttl); err != nil {
		t.Fatal(err)
	}
	// Not idempotent on purpose: agents that share an actor name still exclude each other.
	if _, err := s.Claim(a.num, "w1", ttl); err == nil {
		t.Fatal("second claim of the same task succeeded")
	}
	if _, _, err := s.CloseIssue(a.num, "w2", "", false); err == nil {
		t.Fatal("another actor closed a claimed task without --force")
	}
}

func TestLeaseExpiryAndReclaim(t *testing.T) {
	s, _ := newStore(t)
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	is := mustCreate(t, s, "long job", 2)
	now = now.Add(time.Hour)
	got, err := s.Claim(is.num, "w1", ttl)
	if err != nil {
		t.Fatal(err)
	}
	if got.StartedAt == nil || !got.StartedAt.Equal(now) || !got.CreatedAt.Equal(now.Add(-time.Hour)) {
		t.Fatalf("created %v, started %v; want started one hour after created", got.CreatedAt, got.StartedAt)
	}
	firstStart := now

	// Heartbeats keep the lease alive well past the original expiry.
	for i := 0; i < 5; i++ {
		now = now.Add(20 * time.Minute)
		if _, err := s.Heartbeat("w1", 0, 0); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.Reclaim(grace); len(got) != 0 {
			t.Fatalf("reclaimed a live lease: %+v", got)
		}
	}

	// The worker dies. Inside the grace window nothing happens yet.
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
		t.Fatalf("reclaimed = %+v, want mt-1 from w1", reclaimed)
	}
	if next == nil || next.ID != is.ID || next.Assignee != "w2" {
		t.Fatalf("w2 claimed %+v, want %s", next, is.ID)
	}
	if !next.StartedAt.Equal(now) || next.StartedAt.Equal(firstStart) {
		t.Fatalf("started_at = %v, want the time of the new claim %v", next.StartedAt, now)
	}
	// Closing keeps the start time, so the time spent stays readable.
	now = now.Add(25 * time.Minute)
	done, _, err := s.CloseIssue(is.num, "w2", "done", false)
	if err != nil || done.ClosedAt.Sub(*done.StartedAt) != 25*time.Minute {
		t.Fatalf("closed %+v, %v; want 25m between start and close", done, err)
	}

	// The old owner learns it lost the task.
	if _, err := s.Heartbeat("w1", is.num, 0); err == nil || !strings.Contains(err.Error(), "stop working") {
		t.Fatalf("stale owner heartbeat: err = %v, want a stop message", err)
	}
	if held, err := s.Heartbeat("w1", 0, 0); err != nil || len(held) != 0 {
		t.Fatalf("stale owner bulk heartbeat = %v, %v; want none, nil", held, err)
	}
}

func TestHeartbeatTTL(t *testing.T) {
	s, _ := newStore(t)
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	is := mustCreate(t, s, "job", 2)
	if _, err := s.Claim(is.num, "w1", 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	held, err := s.Heartbeat("w1", is.num, 0)
	if err != nil {
		t.Fatal(err)
	}
	if want := now.Add(2 * time.Hour).UTC(); !held[0].LeaseExpiresAt.Equal(want) {
		t.Fatalf("lease = %v, want %v (heartbeat keeps the claim's own length)", held[0].LeaseExpiresAt, want)
	}
	held, _ = s.Heartbeat("w1", is.num, 5*time.Minute)
	if want := now.Add(5 * time.Minute).UTC(); !held[0].LeaseExpiresAt.Equal(want) {
		t.Fatalf("lease = %v, want %v after --ttl 5m", held[0].LeaseExpiresAt, want)
	}
}

func TestReleaseAndReopen(t *testing.T) {
	s, _ := newStore(t)
	is := mustCreate(t, s, "job", 2)
	s.Claim(is.num, "w1", ttl)
	if _, err := s.Release(is.num, "w2", false); err == nil {
		t.Fatal("another actor released a claim without --force")
	}
	got, err := s.Release(is.num, "w1", false)
	if err != nil || got.Status != statusOpen || got.Assignee != "" {
		t.Fatalf("release = %+v, %v", got, err)
	}
	s.CloseIssue(is.num, "w1", "done", false)
	got, err = s.Reopen(is.num)
	if err != nil || got.Status != statusOpen || got.ClosedAt != nil {
		t.Fatalf("reopen = %+v, %v", got, err)
	}
}

func TestDependencyCycleRejected(t *testing.T) {
	s, _ := newStore(t)
	a := mustCreate(t, s, "a", 2)
	b := mustCreate(t, s, "b", 2, a.num)
	c := mustCreate(t, s, "c", 2, b.num)
	if err := s.AddDep(a.num, c.num); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("a -> c with c -> b -> a: err = %v, want a cycle error", err)
	}
	if err := s.AddDep(a.num, a.num); err == nil {
		t.Fatal("self dependency accepted")
	}
	if err := s.AddDep(a.num, 99); err == nil {
		t.Fatal("dependency on a missing task accepted")
	}
	if err := s.RemoveDep(b.num, a.num); err != nil {
		t.Fatal(err)
	}
	if err := s.AddDep(a.num, c.num); err != nil {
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
	s.Claim(high.num, "w1", ttl)

	for sort, want := range map[string]string{
		"":        "mt-2,mt-1", // in progress first
		"created": "mt-1,mt-2",
		"started": "mt-2,mt-1", // never-started tasks last
	} {
		got, err := s.List(ListFilter{Sort: sort})
		if err != nil || ids(got) != want {
			t.Errorf("sort %q = %s, %v; want %s", sort, ids(got), err, want)
		}
	}
	if _, err := s.List(ListFilter{Sort: "bogus"}); err == nil {
		t.Error("unknown sort accepted")
	}
	_ = low
}

// A database made by the first release (schema 1, no started_at) must open
// and keep its tasks.
func TestMigrateFromSchema1(t *testing.T) {
	path := filepath.Join(t.TempDir(), dbName)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	v1 := strings.Replace(schema, "\tstarted_at       INTEGER,\n", "", 1)
	v1 = strings.Replace(v1, "PRAGMA user_version = 2;", "PRAGMA user_version = 1;", 1)
	if v1 == schema {
		t.Fatal("could not derive the schema 1 DDL")
	}
	if _, err := db.Exec(v1 + "INSERT INTO issues (title, created_at, updated_at) VALUES ('old task', 1, 1);"); err != nil {
		t.Fatal(err)
	}
	db.Close()

	for i := 0; i < 2; i++ { // the second open must be a no-op
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		is, err := s.Claim(1, "w1", ttl)
		if i == 0 && (err != nil || is.StartedAt == nil || is.Title != "old task") {
			t.Fatalf("claim after migration = %+v, %v", is, err)
		}
		var v int
		s.db.QueryRow("PRAGMA user_version").Scan(&v)
		if v != schemaVersion {
			t.Fatalf("user_version = %d, want %d", v, schemaVersion)
		}
		s.Close()
	}
}

func TestMemories(t *testing.T) {
	s, _ := newStore(t)
	s.Remember("", "tests need docker running")
	s.Remember("api.v2", "old")
	s.Remember("api.v2", "v2 lives under /internal/api2")
	ms, _ := s.Memories()
	if len(ms) != 2 || ms[1].Text != "v2 lives under /internal/api2" {
		t.Fatalf("memories = %+v, want 2 with the key replaced", ms)
	}
	if err := s.Forget("api.v2"); err != nil {
		t.Fatal(err)
	}
	if err := s.Forget("1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Forget("nope"); err == nil {
		t.Fatal("forgetting a missing memory succeeded")
	}
}

func TestSetupClaudeKeepsSettingsAndIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".claude", "settings.json")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(`{"permissions":{"allow":["Bash(ls:*)"]},"hooks":{"PostToolUse":[{"matcher":"Edit","hooks":[{"type":"command","command":"gofmt -l ."}]}]}}`), 0o644)

	added, err := setupClaude(path)
	if err != nil || len(added) != 2 {
		t.Fatalf("first run added %v, %v; want 2 hooks", added, err)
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

	bad := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(bad, []byte("{not json"), 0o644)
	if _, err := setupClaude(bad); err == nil {
		t.Fatal("invalid settings file was overwritten")
	}
	if data, _ := os.ReadFile(bad); string(data) != "{not json" {
		t.Fatal("invalid settings file was modified")
	}
}

// Settings from 0.1.0 carry a plain "mini-task prime" hook; setup upgrades it
// instead of adding a second session-start hook.
func TestSetupClaudeUpgradesOldPrimeHook(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(path, []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"mini-task prime"}]}],"PostToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"mini-task heartbeat --quiet"}]}]}}`), 0o644)
	added, err := setupClaude(path)
	if err != nil || len(added) != 1 {
		t.Fatalf("added %v, %v; want the one upgraded hook", added, err)
	}
	data, _ := os.ReadFile(path)
	if strings.Count(string(data), "mini-task prime") != 1 || !strings.Contains(string(data), primeHook) {
		t.Fatalf("want exactly one prime hook, the new one:\n%s", data)
	}
	if again, _ := setupClaude(path); len(again) != 0 {
		t.Fatalf("second run changed %v", again)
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

func TestParseRef(t *testing.T) {
	for in, want := range map[string]int64{"mt-12": 12, "12": 12, "MT-3": 3, "#7": 7} {
		if got, err := parseRef(in); err != nil || got != want {
			t.Errorf("parseRef(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "mt-", "0", "-1", "abc"} {
		if _, err := parseRef(in); err == nil {
			t.Errorf("parseRef(%q) succeeded", in)
		}
	}
}
