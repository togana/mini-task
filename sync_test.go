package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func clockAt(s *Store, at time.Time) *time.Time {
	s.now = func() time.Time { return at }
	return &at
}

func export(t *testing.T, s *Store) string {
	t.Helper()
	tasks, memories, err := s.Export()
	if err != nil {
		t.Fatal(err)
	}
	return string(tasks) + "---\n" + string(memories)
}

func importInto(t *testing.T, dst, src *Store) ImportResult {
	t.Helper()
	tasks, memories, err := src.Export()
	if err != nil {
		t.Fatal(err)
	}
	res, err := dst.Import(tasks, memories)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestExportImportRoundTrip(t *testing.T) {
	a, _ := newStore(t)
	now := clockAt(a, time.Unix(1_800_000_000, 0))
	orig := newRef
	t.Cleanup(func() { newRef = orig })
	newRef = func() string { return "mt-aaaaaa" }
	first := mustCreate(t, a, "design schema", 1)
	newRef = orig
	second := mustCreate(t, a, "api", 2, first.ID)
	held := mustCreate(t, a, "held", 2)
	done := mustCreate(t, a, "done", 3)
	*now = now.Add(time.Minute)
	a.Claim(held.ID, "w1", ttl)
	a.Claim(done.ID, "w1", ttl)
	a.CloseIssue(done.ID, "w1", "shipped", false)
	a.Remember("", "free text")
	a.Remember("build", "make all")
	a.Remember("gone", "old")
	a.Forget("gone")

	tasks, _, err := a.Export()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"ref":"mt-aaaaaa","title":"design schema","description":"","status":"open","priority":1,"assignee":"","started_at":null,"created_at":1800000000,"updated_at":1800000000,"closed_at":null,"close_reason":"","needs":[]}`
	if !strings.Contains(string(tasks), "\n"+want+"\n") && !strings.HasPrefix(string(tasks), want+"\n") {
		t.Fatalf("export has no line\n%s\nin\n%s", want, tasks)
	}
	if lines := strings.Split(strings.TrimSuffix(string(tasks), "\n"), "\n"); len(lines) != 4 || !slices.IsSorted(lines) {
		t.Fatalf("export is not one line per task in ref order:\n%s", tasks)
	}
	if strings.Contains(string(tasks), "lease") {
		t.Fatalf("export carries leases:\n%s", tasks)
	}

	b, _ := newStore(t)
	res := importInto(t, b, a)
	if res.Tasks != 4 || res.Memories != 3 {
		t.Fatalf("imported %+v, want 4 tasks and 3 memories", res)
	}
	if got, want := export(t, b), export(t, a); got != want {
		t.Fatalf("export after round trip differs:\n%s\nwant\n%s", got, want)
	}
	if d, _ := b.Get(second.ID); len(d.DependsOn) != 1 || d.DependsOn[0].ID != first.ID {
		t.Fatalf("%s depends on %+v, want %s", second.ID, d.DependsOn, first.ID)
	}
	if res := importInto(t, b, a); res.Tasks != 0 || res.Memories != 0 {
		t.Fatalf("second import changed %+v, want nothing", res)
	}
}

func TestImportNewerWins(t *testing.T) {
	a, _ := newStore(t)
	b, _ := newStore(t)
	now := clockAt(a, time.Unix(1_800_000_000, 0))
	is := mustCreate(t, a, "old title", 2)
	importInto(t, b, a)
	stale := export(t, a)

	later := clockAt(b, now.Add(time.Minute))
	title := "new title"
	b.Update(is.ID, Changes{Title: &title})
	importInto(t, a, b)
	if got, _ := a.Get(is.ID); got.Title != title {
		t.Fatalf("title = %q, want the newer %q", got.Title, title)
	}

	tasks, memories, _ := strings.Cut(stale, "---\n")
	if res, err := a.Import([]byte(tasks), []byte(memories)); err != nil || res.Tasks != 0 {
		t.Fatalf("import of an older version = %+v, %v; want nothing imported", res, err)
	}
	if got, _ := a.Get(is.ID); got.Title != title || !got.UpdatedAt.Equal(*later) {
		t.Fatalf("older version overwrote the newer one: %+v", got)
	}
}

func TestImportTieIsDecidedTheSameOnBothSides(t *testing.T) {
	a, _ := newStore(t)
	b, _ := newStore(t)
	now := clockAt(a, time.Unix(1_800_000_000, 0))
	is := mustCreate(t, a, "shared", 2)
	importInto(t, b, a)
	*now = now.Add(time.Minute)
	clockAt(b, *now)
	x, y := "x", "y"
	a.Update(is.ID, Changes{Title: &x})
	b.Update(is.ID, Changes{Title: &y})
	ta, ma, _ := a.Export()
	tb, mb, _ := b.Export()
	if _, err := a.Import(tb, mb); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Import(ta, ma); err != nil {
		t.Fatal(err)
	}
	if ea, eb := export(t, a), export(t, b); ea != eb {
		t.Fatalf("sides disagree after a tie:\n%s\n%s", ea, eb)
	}
	if got, _ := a.Get(is.ID); got.Title != "y" {
		t.Fatalf("title = %q, want y (the larger line)", got.Title)
	}
}

func TestImportOfTheSameVersionKeepsTheLease(t *testing.T) {
	a, _ := newStore(t)
	is := mustCreate(t, a, "job", 2)
	a.Claim(is.ID, "w1", ttl)
	if res := importInto(t, a, a); res.Tasks != 0 {
		t.Fatalf("imported %+v from itself", res)
	}
	if got, _ := a.Get(is.ID); got.LeaseExpiresAt == nil {
		t.Fatal("lease dropped by importing an identical version")
	}
}

func TestImportedClaimIsNotReclaimedHere(t *testing.T) {
	a, _ := newStore(t)
	b, _ := newStore(t)
	is := mustCreate(t, a, "job", 2)
	a.Claim(is.ID, "w1", ttl)
	importInto(t, b, a)
	got, _ := b.Get(is.ID)
	if got.Status != statusInProgress || got.Assignee != "w1" || got.LeaseExpiresAt != nil {
		t.Fatalf("imported claim = %+v, want in_progress by w1 with no lease", got)
	}
	clockAt(b, time.Now().Add(24*time.Hour))
	if rs, err := b.Reclaim(grace); err != nil || len(rs) != 0 {
		t.Fatalf("reclaimed %+v, %v; want nothing", rs, err)
	}
	if next, _, _ := b.ClaimNext("w2", ttl, grace); next != nil {
		t.Fatalf("w2 claimed %s, held on the other machine", next.ID)
	}
}

func TestImportBreaksCyclesTheSameOnBothSides(t *testing.T) {
	a, _ := newStore(t)
	b, _ := newStore(t)
	start := time.Unix(1_800_000_000, 0)
	clockAt(a, start)
	x := mustCreate(t, a, "x", 2)
	y := mustCreate(t, a, "y", 2)
	importInto(t, b, a)
	clockAt(a, start.Add(time.Minute))
	if err := a.AddDep(x.ID, y.ID); err != nil {
		t.Fatal(err)
	}
	clockAt(b, start.Add(2*time.Minute))
	if err := b.AddDep(y.ID, x.ID); err != nil {
		t.Fatal(err)
	}
	ta, ma, _ := a.Export()
	tb, mb, _ := b.Export()
	ra, err := a.Import(tb, mb)
	if err != nil {
		t.Fatal(err)
	}
	rb, err := b.Import(ta, ma)
	if err != nil {
		t.Fatal(err)
	}
	if ea, eb := export(t, a), export(t, b); ea != eb {
		t.Fatalf("sides broke the cycle differently:\n%s\n%s", ea, eb)
	}
	want := x.ID + " no longer waits for " + y.ID
	if len(ra.Warnings) != 1 || !strings.HasPrefix(ra.Warnings[0], want) || len(rb.Warnings) != 1 || rb.Warnings[0] != ra.Warnings[0] {
		t.Fatalf("warnings %v and %v, want one starting %q on each side", ra.Warnings, rb.Warnings, want)
	}
	if got, _ := a.Get(x.ID); !got.UpdatedAt.Equal(start.Add(2*time.Minute+time.Second)) || len(got.BlockedBy) != 0 {
		t.Fatalf("%s = %+v, want no blockers and updated_at past both versions", x.ID, got)
	}
	if got, _ := a.Get(y.ID); len(got.BlockedBy) != 1 || got.BlockedBy[0] != x.ID {
		t.Fatalf("%s blocked by %v, want the newer edge to %s kept", y.ID, got.BlockedBy, x.ID)
	}
	if res := importInto(t, a, b); res.Tasks != 0 {
		t.Fatalf("after both broke the cycle, import changed %+v", res)
	}
}

func TestImportRefusesTwoLegacyTasksWithTheSameNumber(t *testing.T) {
	a, _ := newStore(t)
	b, _ := newStore(t)
	orig := newRef
	t.Cleanup(func() { newRef = orig })
	newRef = func() string { return "mt-1" }
	clockAt(a, time.Unix(1_800_000_000, 0))
	clockAt(b, time.Unix(1_800_000_500, 0))
	mustCreate(t, a, "a's first task", 2)
	mustCreate(t, b, "b's first task", 2)
	newRef = orig
	mustCreate(t, b, "b's second task", 2)
	a.Remember("k", "kept")
	before := export(t, a)
	tb, mb, _ := b.Export()
	if _, err := a.Import(tb, mb); !errors.Is(err, errLegacyRefClash) || !strings.Contains(err.Error(), "mt-1 ") {
		t.Fatalf("err = %v, want the legacy clash naming mt-1", err)
	}
	if after := export(t, a); after != before {
		t.Fatalf("a failed import changed the database:\n%s\nwant\n%s", after, before)
	}
}

func TestForgettingTravelsAndRememberingRevives(t *testing.T) {
	a, _ := newStore(t)
	b, _ := newStore(t)
	start := time.Unix(1_800_000_000, 0)
	clockAt(a, start)
	a.Remember("db", "postgres 16")
	a.Remember("", "free text")
	importInto(t, b, a)
	clockAt(a, start.Add(time.Minute))
	if _, err := a.Forget("db"); err != nil {
		t.Fatal(err)
	}
	if res := importInto(t, b, a); res.Memories != 1 {
		t.Fatalf("imported %+v, want the tombstone", res)
	}
	if ms, _ := b.Memories(); len(ms) != 1 || ms[0].Text != "free text" {
		t.Fatalf("memories on b = %+v, want only the free one", ms)
	}
	if ea, eb := export(t, a), export(t, b); ea != eb {
		t.Fatalf("exports differ:\n%s\n%s", ea, eb)
	}
	clockAt(b, start.Add(2*time.Minute))
	if _, err := b.Remember("db", "postgres 17"); err != nil {
		t.Fatal(err)
	}
	importInto(t, a, b)
	ms, _ := a.Memories()
	if len(ms) != 2 || ms[0].Key != "db" || ms[0].Text != "postgres 17" {
		t.Fatalf("memories on a = %+v, want db revived as postgres 17", ms)
	}
}
