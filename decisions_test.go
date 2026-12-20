package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

var decisionRefPattern = regexp.MustCompile(`^md-[a-z2-7]{6}$`)

func mustDecide(t *testing.T, s *Store, in DecisionInput) *Decision {
	t.Helper()
	d, err := s.Decide(in)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func decisionIDs(ds []*Decision) string {
	var out []string
	for _, d := range ds {
		out = append(out, d.ID)
	}
	return strings.Join(out, ",")
}

func TestDecideAndSupersede(t *testing.T) {
	s, _ := newStore(t)
	now := clockAt(s, time.Unix(1_800_000_000, 0))
	task := mustCreate(t, s, "pick a database", 2)
	first := mustDecide(t, s, DecisionInput{Text: "use sqlite", Why: "one file, no server", Task: task.ID,
		Evidence: "PR #12", Actor: "w1"})
	if !decisionRefPattern.MatchString(first.ID) || !first.Live || first.Task != task.ID || first.Actor != "w1" ||
		!first.CreatedAt.Equal(*now) || first.Evidence != "PR #12" {
		t.Fatalf("decision = %+v", first)
	}
	if _, err := s.Decide(DecisionInput{Text: "x", Task: "mt-nope00"}); err == nil {
		t.Fatal("a decision on a missing task was accepted")
	}
	if _, err := s.Decide(DecisionInput{Text: "  "}); err == nil {
		t.Fatal("an empty decision was accepted")
	}

	*now = now.Add(time.Minute)
	second := mustDecide(t, s, DecisionInput{Text: "use postgres", Why: "sqlite locks under load", Task: task.ID,
		Supersedes: []string{first.ID}})
	if len(second.Supersedes) != 1 || second.Supersedes[0] != first.ID {
		t.Fatalf("supersedes = %v, want %s", second.Supersedes, first.ID)
	}
	if _, err := s.Decide(DecisionInput{Text: "again", Supersedes: []string{first.ID}}); err == nil ||
		!strings.Contains(err.Error(), second.ID) {
		t.Fatalf("superseding a superseded decision: err = %v, want it to point at %s", err, second.ID)
	}
	if _, err := s.Decide(DecisionInput{Text: "x", Supersedes: []string{"md-nope00"}}); err == nil {
		t.Fatal("superseding a missing decision was accepted")
	}

	live, _ := s.Decisions(DecisionFilter{})
	if decisionIDs(live) != second.ID {
		t.Fatalf("live = %s, want only %s", decisionIDs(live), second.ID)
	}
	all, _ := s.Decisions(DecisionFilter{All: true})
	if decisionIDs(all) != first.ID+","+second.ID || all[0].Live || !slices.Equal(all[0].SupersededBy, []string{second.ID}) {
		t.Fatalf("all = %+v, want both with %s superseded by %s", all, first.ID, second.ID)
	}
	if n, _ := s.DecisionCount(task.ID); n != 2 {
		t.Fatalf("decisions on %s = %d, want 2", task.ID, n)
	}
}

func TestDecideWithAKeySupersedesTheOneInEffect(t *testing.T) {
	s, _ := newStore(t)
	other := mustDecide(t, s, DecisionInput{Text: "tabs", Key: "indent"})
	v1 := mustDecide(t, s, DecisionInput{Text: "go 1.26", Key: "go"})
	v2 := mustDecide(t, s, DecisionInput{Text: "go 1.27", Key: "go"})
	if !slices.Equal(v2.Supersedes, []string{v1.ID}) {
		t.Fatalf("v2 supersedes %v, want %s", v2.Supersedes, v1.ID)
	}
	v3 := mustDecide(t, s, DecisionInput{Text: "go 1.27.5", Supersedes: []string{v2.ID}})
	if v3.Key != "go" {
		t.Fatalf("v3 key = %q, want go taken over from %s", v3.Key, v2.ID)
	}
	v4 := mustDecide(t, s, DecisionInput{Text: "go 1.28", Key: "go"})
	if !slices.Equal(v4.Supersedes, []string{v3.ID}) {
		t.Fatalf("v4 supersedes %v, want %s", v4.Supersedes, v3.ID)
	}
	live, _ := s.Decisions(DecisionFilter{})
	if decisionIDs(live) != other.ID+","+v4.ID {
		t.Fatalf("live = %s, want %s,%s", decisionIDs(live), other.ID, v4.ID)
	}
}

func TestForgetAddsARetraction(t *testing.T) {
	s, _ := newStore(t)
	keyed := mustDecide(t, s, DecisionInput{Text: "v2 lives under /internal/api2", Key: "api.v2"})
	free := mustDecide(t, s, DecisionInput{Text: "tests need docker running"})

	r, err := s.Forget("api.v2", "w1", "moved")
	if err != nil || r.Kind != kindRetraction || !slices.Equal(r.Supersedes, []string{keyed.ID}) || r.Why != "moved" || r.Live {
		t.Fatalf("forget by key = %+v, %v", r, err)
	}
	if _, err := s.Forget("api.v2", "w1", ""); err == nil {
		t.Fatal("forgetting a key with nothing in effect succeeded")
	}
	if _, err := s.Forget(keyed.ID, "w1", ""); err == nil || !strings.Contains(err.Error(), r.ID) {
		t.Fatalf("forgetting a retracted decision: err = %v, want it to name %s", err, r.ID)
	}
	if _, err := s.Forget(r.ID, "w1", ""); err == nil || !strings.Contains(err.Error(), "not a decision") {
		t.Fatalf("forgetting a retraction: err = %v", err)
	}
	if _, err := s.Decide(DecisionInput{Text: "x", Supersedes: []string{r.ID}}); err == nil {
		t.Fatal("superseding a retraction succeeded")
	}
	if _, err := s.Forget("#"+strings.ToUpper(strings.TrimPrefix(free.ID, "md-")), "w1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Forget("nope", "w1", ""); err == nil {
		t.Fatal("forgetting a missing decision succeeded")
	}
	if live, _ := s.Decisions(DecisionFilter{}); len(live) != 0 {
		t.Fatalf("live after forgetting = %s, want none", decisionIDs(live))
	}
	if all, _ := s.Decisions(DecisionFilter{All: true}); len(all) != 4 {
		t.Fatalf("all = %s, want the 2 decisions and 2 retractions kept", decisionIDs(all))
	}
	again := mustDecide(t, s, DecisionInput{Text: "back", Key: "api.v2"})
	if len(again.Supersedes) != 0 || !again.Live {
		t.Fatalf("deciding a forgotten key again = %+v, want a new live decision superseding nothing", again)
	}

	for _, q := range []string{"UPDATE decisions SET text = 'changed'", "DELETE FROM decisions"} {
		if _, err := s.db.Exec(q); err == nil || !strings.Contains(err.Error(), "never") {
			t.Fatalf("%s: err = %v, want it refused", q, err)
		}
	}
}

func runIn(t *testing.T, dbDir string, args ...string) (string, int) {
	t.Helper()
	isolateGit(t)
	t.Chdir(t.TempDir())
	t.Setenv("MINI_TASK_DIR", dbDir)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	code := run(args)
	os.Stdout = stdout
	w.Close()
	out, _ := io.ReadAll(r)
	return string(out), code
}

func storeIn(t *testing.T) (*Store, string) {
	t.Helper()
	s, path := newStore(t)
	return s, filepath.Dir(path)
}

func TestCloseAsksForDecisionsOnlyWhenThereAreNone(t *testing.T) {
	s, dir := storeIn(t)
	bare := mustCreate(t, s, "no decisions", 2)
	decided := mustCreate(t, s, "decided", 2)
	mustDecide(t, s, DecisionInput{Text: "a", Why: "b", Task: decided.ID})

	out, code := runIn(t, dir, "close", bare.ID, "--reason", "done")
	if code != 0 || !strings.Contains(out, "mini-task decide") || !strings.Contains(out, "--task "+bare.ID) {
		t.Fatalf("close %s (exit %d) printed %q, want the decide hint", bare.ID, code, out)
	}
	if is, _ := s.Get(bare.ID); is.Status != statusClosed {
		t.Fatalf("%s is %s, want closed anyway", bare.ID, is.Status)
	}
	out, code = runIn(t, dir, "close", decided.ID, "--reason", "done", "--json")
	var got struct {
		ID        string `json:"id"`
		Decisions int    `json:"decisions"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || got.ID != decided.ID || got.Decisions != 1 {
		t.Fatalf("close --json (exit %d) = %s, want decisions: 1", code, out)
	}
	if out, _ := runIn(t, dir, "close", mustCreate(t, s, "x", 2).ID); !strings.Contains(out, "mini-task decide") {
		t.Fatalf("close without a reason printed %q, want the hint too", out)
	}
	if out, _ := runIn(t, dir, "reopen", decided.ID); strings.Contains(out, "mini-task decide") {
		t.Fatalf("reopen printed the hint: %q", out)
	}
	if out, _ := runIn(t, dir, "close", decided.ID, "--reason", "again"); strings.Contains(out, "mini-task decide") {
		t.Fatalf("close of a task with a decision printed the hint: %q", out)
	}
}

func TestPrimeShowsTheDecisionsInEffectForTheProjectAndYourTasks(t *testing.T) {
	s, dir := storeIn(t)
	mine := mustCreate(t, s, "mine", 2)
	theirs := mustCreate(t, s, "theirs", 2)
	done := mustCreate(t, s, "done", 2)
	s.Claim(mine.ID, "me", ttl)
	s.Claim(theirs.ID, "them", ttl)
	project := mustDecide(t, s, DecisionInput{Text: "project wide", Key: "style"})
	old := mustDecide(t, s, DecisionInput{Text: "old choice", Why: "w", Task: mine.ID})
	onMine := mustDecide(t, s, DecisionInput{Text: "new choice", Why: "w", Task: mine.ID, Supersedes: []string{old.ID}})
	mustDecide(t, s, DecisionInput{Text: "their choice", Why: "w", Task: theirs.ID})
	mustDecide(t, s, DecisionInput{Text: "closed choice", Why: "w", Task: done.ID})
	s.Claim(done.ID, "me", ttl)
	s.CloseIssue(done.ID, "me", "shipped", false)
	gone := mustDecide(t, s, DecisionInput{Text: "forgotten"})
	s.Forget(gone.ID, "me", "")

	out, code := runIn(t, dir, "prime", "--actor", "me", "--json")
	var got struct {
		Decisions []*Decision `json:"decisions"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil {
		t.Fatalf("prime --json (exit %d) = %s", code, out)
	}
	if decisionIDs(got.Decisions) != project.ID+","+onMine.ID {
		t.Fatalf("prime decisions = %s, want %s (project) and %s (my task)", decisionIDs(got.Decisions), project.ID, onMine.ID)
	}
	out, _ = runIn(t, dir, "prime", "--actor", "me")
	for _, want := range []string{"## Decisions in effect", "project wide", "On your claimed tasks", "new choice", "mini-task decide"} {
		if !strings.Contains(out, want) {
			t.Errorf("prime does not say %q:\n%s", want, out)
		}
	}
	for _, not := range []string{"old choice", "their choice", "closed choice", "forgotten", "remember"} {
		if strings.Contains(out, not) {
			t.Errorf("prime says %q:\n%s", not, out)
		}
	}
}

func TestLogIsOneTimeline(t *testing.T) {
	s, dir := storeIn(t)
	start := time.Now().Add(-30 * 24 * time.Hour).Truncate(time.Second)
	now := clockAt(s, start)
	old := mustCreate(t, s, "old task", 2)
	*now = time.Now().Add(-time.Hour).Truncate(time.Second)
	is := mustCreate(t, s, "recent task", 2)
	*now = now.Add(time.Second)
	d := mustDecide(t, s, DecisionInput{Text: "chose a", Why: "b over c", Task: is.ID})
	mustDecide(t, s, DecisionInput{Text: "project rule"})
	r, _ := s.Forget(d.ID, "w1", "")
	s.Claim(is.ID, "w1", ttl)
	s.CloseIssue(is.ID, "w1", "did it because of a", false)

	entries, err := s.Log(time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Event+" "+e.ID)
	}
	want := []string{"created " + old.ID, "created " + is.ID, "decided " + d.ID, "decided ", "retracted " + r.ID, "closed " + is.ID}
	if len(got) != len(want) {
		t.Fatalf("log = %v, want %v", got, want)
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Fatalf("log = %v, want %v", got, want)
		}
	}
	if e := entries[5]; e.Reason != "did it because of a" {
		t.Fatalf("close entry = %+v, want its reason", e)
	}

	out, code := runIn(t, dir, "log", "--since", "7d", "--task", is.ID)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 4 || !strings.Contains(lines[0], "created") || !strings.Contains(lines[1], "chose a — b over c") ||
		!strings.Contains(lines[2], "retracted") || !strings.Contains(lines[3], "did it because of a") {
		t.Fatalf("log --since 7d --task (exit %d):\n%s", code, out)
	}
	if out, _ := runIn(t, dir, "log", "--since", "2d"); strings.Contains(out, "old task") || !strings.Contains(out, "project rule") {
		t.Fatalf("log --since 2d:\n%s", out)
	}
	if _, code := runIn(t, dir, "log", "--since", "soon"); code != 2 {
		t.Fatalf("log --since soon exited %d, want a usage error", code)
	}
}

// writeAt builds a database as the given schema version left it.
func writeAt(t *testing.T, path string, version int, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.version > version {
			break
		}
		if _, err := tx.Exec(m.sql); err != nil {
			t.Fatal(err)
		}
		if m.fn != nil {
			if err := m.fn(tx); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, q := range append(stmts, fmt.Sprintf("PRAGMA user_version = %d", version)) {
		if _, err := tx.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

const v4Memories = `INSERT INTO memories (ref, key, text, updated_at, deleted_at) VALUES
	('mm-zobtv5', NULL, 'bump the minor version when the schema changes', 1800000000, NULL),
	('mm-irlvz5', 'build', 'make all', 1800000100, NULL),
	('mm-gone22', 'tmp', 'scratch', 1800000300, 1800000200)`

func TestMigrateFromSchema4(t *testing.T) {
	var exports []string
	for range 2 {
		path := filepath.Join(t.TempDir(), dbName)
		writeAt(t, path, 4, v4Memories)
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if v := userVersion(t, s); v != schemaVersion {
			t.Fatalf("user_version = %d, want %d", v, schemaVersion)
		}
		fresh, _ := newStore(t)
		if got, want := schemaOf(t, s), schemaOf(t, fresh); got != want {
			t.Fatalf("migrated schema differs from a fresh one:\n%s\n---\n%s", got, want)
		}
		live, _ := s.Decisions(DecisionFilter{})
		if len(live) != 2 || live[0].ID != "md-zobtv5" || live[0].Text != "bump the minor version when the schema changes" ||
			live[1].Key != "build" || live[1].Text != "make all" || !live[1].CreatedAt.Equal(unix(1800000100)) {
			t.Fatalf("live = %+v, want the two remembered memories", live)
		}
		all, _ := s.Decisions(DecisionFilter{All: true})
		if len(all) != 4 {
			t.Fatalf("all = %+v, want the forgotten memory and its retraction too", all)
		}
		var gone, retraction *Decision
		for _, d := range all {
			switch {
			case d.Key == "tmp":
				gone = d
			case d.Kind == kindRetraction:
				retraction = d
			}
		}
		if gone == nil || gone.Live || retraction == nil || !slices.Equal(retraction.Supersedes, []string{gone.ID}) {
			t.Fatalf("forgotten memory = %+v, retraction = %+v", gone, retraction)
		}
		if again := mustDecide(t, s, DecisionInput{Text: "make build", Key: "build"}); !slices.Equal(again.Supersedes, []string{live[1].ID}) {
			t.Fatalf("deciding the migrated key again superseded %v, want %s", again.Supersedes, live[1].ID)
		}
		tasks, decisions, _ := s.Export()
		_ = tasks
		exports = append(exports, string(decisions))
	}
	a, b := strings.Split(exports[0], "\n"), strings.Split(exports[1], "\n")
	if len(a) != 6 || len(b) != 6 {
		t.Fatalf("exports:\n%s\n%s", exports[0], exports[1])
	}
	var same int
	for _, l := range a {
		if slices.Contains(b, l) {
			same++
		}
	}
	if same != 5 {
		t.Fatalf("two machines migrated the same memories differently:\n%s\n---\n%s", exports[0], exports[1])
	}
}

func TestImportBringsOverMemoriesFromAnOldBranch(t *testing.T) {
	legacy := `{"ref":"mm-zobtv5","key":"","text":"bump the minor version when the schema changes","updated_at":1800000000,"deleted_at":null}
{"ref":"mm-irlvz5","key":"build","text":"make all","updated_at":1800000100,"deleted_at":null}
{"ref":"mm-gone22","key":"tmp","text":"scratch","updated_at":1800000300,"deleted_at":1800000200}
`
	migrated, _ := newStore(t)
	path := filepath.Join(t.TempDir(), dbName)
	writeAt(t, path, 4, v4Memories)
	m, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	res, err := migrated.Import(nil, nil, []byte(legacy))
	if err != nil || res.Decisions != 4 || len(res.Warnings) != 0 {
		t.Fatalf("import of memories.jsonl = %+v, %v; want 4 decision lines", res, err)
	}
	if got, want := export(t, migrated), export(t, m); got != want {
		t.Fatalf("memories.jsonl and the schema 4 database became different decisions:\n%s\nwant\n%s", got, want)
	}
	if res, err := migrated.Import(nil, nil, []byte(legacy)); err != nil || res.Decisions != 0 {
		t.Fatalf("second import = %+v, %v; want nothing new", res, err)
	}
}

func TestImportWarnsWhenTwoMachinesSupersedeTheSameDecision(t *testing.T) {
	a, _ := newStore(t)
	b, _ := newStore(t)
	start := time.Unix(1_800_000_000, 0)
	clockAt(a, start)
	d := mustDecide(t, a, DecisionInput{Text: "use sqlite", Why: "simple"})
	importInto(t, b, a)
	clockAt(a, start.Add(time.Minute))
	clockAt(b, start.Add(2*time.Minute))
	ea := mustDecide(t, a, DecisionInput{Text: "use postgres", Why: "load", Supersedes: []string{d.ID}})
	eb := mustDecide(t, b, DecisionInput{Text: "use duckdb", Why: "analytics", Supersedes: []string{d.ID}})

	ra := importInto(t, a, b)
	rb := importInto(t, b, a)
	for _, res := range []ImportResult{ra, rb} {
		if res.Decisions != 1 || len(res.Warnings) != 1 {
			t.Fatalf("import = %+v, want one decision and one warning", res)
		}
		w := res.Warnings[0]
		if !strings.HasPrefix(w, d.ID+" was superseded on more than one machine") || !strings.Contains(w, ea.ID) || !strings.Contains(w, eb.ID) {
			t.Fatalf("warning %q, want it to name %s, %s and %s", w, d.ID, ea.ID, eb.ID)
		}
	}
	if ra.Warnings[0] != rb.Warnings[0] {
		t.Fatalf("the two machines warn differently:\n%s\n%s", ra.Warnings[0], rb.Warnings[0])
	}
	if live, _ := a.Decisions(DecisionFilter{}); len(live) != 2 {
		t.Fatalf("live on a = %s, want both left in effect", decisionIDs(live))
	}
	if res := importInto(t, a, b); res.Decisions != 0 || len(res.Warnings) != 0 {
		t.Fatalf("an import with nothing new = %+v, want no repeated warning", res)
	}

	settled := mustDecide(t, a, DecisionInput{Text: "use postgres", Why: "duckdb has no server", Supersedes: []string{ea.ID, eb.ID}})
	if res := importInto(t, b, a); res.Decisions != 1 || len(res.Warnings) != 0 {
		t.Fatalf("import of the settling decision = %+v, want no warning", res)
	}
	if live, _ := b.Decisions(DecisionFilter{}); decisionIDs(live) != settled.ID {
		t.Fatalf("live on b = %s, want %s", decisionIDs(live), settled.ID)
	}

	retracted := mustDecide(t, a, DecisionInput{Text: "keep one table", Why: "w"})
	importInto(t, b, a)
	a.Forget(retracted.ID, "w1", "")
	mustDecide(t, b, DecisionInput{Text: "two tables", Why: "w", Supersedes: []string{retracted.ID}})
	if res := importInto(t, a, b); len(res.Warnings) != 0 {
		t.Fatalf("a retraction and a decision on one = %v, want no warning: only one is in effect", res.Warnings)
	}
}

func TestThisRepositoryHasTheCurrentAgentsSection(t *testing.T) {
	data, err := os.ReadFile("AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), agentsSection) {
		t.Fatalf("AGENTS.md does not hold the section init writes now:\n%s", agentsSection)
	}
}

func TestLogMarkdownIsForAPullRequest(t *testing.T) {
	s, dir := storeIn(t)
	a := mustCreate(t, s, "pick a database", 2)
	b := mustCreate(t, s, "write the docs", 2)
	old := mustDecide(t, s, DecisionInput{Text: "use sqlite", Why: "one file", Task: a.ID})
	mustDecide(t, s, DecisionInput{Text: "use postgres", Why: "sqlite locks\nunder load", Task: a.ID,
		Evidence: "PR #12", Key: "db", Supersedes: []string{old.ID}})
	gone := mustDecide(t, s, DecisionInput{Text: "use duckdb", Why: "w", Task: a.ID})
	s.Forget(gone.ID, "w1", "")
	mustDecide(t, s, DecisionInput{Text: "project wide", Why: "w"})
	s.Claim(a.ID, "w1", ttl)
	s.CloseIssue(a.ID, "w1", "moved to postgres", false)

	out, code := runIn(t, dir, "log", "--task", a.ID, "--task", b.ID, "--markdown")
	want := "### pick a database\n\n**What was done:** moved to postgres\n\n**Decisions:**\n\n" +
		"- use postgres — sqlite locks under load (PR #12)\n\n" +
		"### write the docs\n\n**Status:** open, not closed yet\n"
	if code != 0 || out != want {
		t.Fatalf("log --markdown (exit %d):\n%s\nwant\n%s", code, out, want)
	}
	if out2, _ := runIn(t, dir, "log", "--task", a.ID+","+b.ID, "--markdown"); out2 != out {
		t.Fatalf("comma-separated --task printed\n%s", out2)
	}
	for _, args := range [][]string{{"log", "--markdown"}, {"log", "--markdown", "--task", a.ID, "--since", "1d"}} {
		if _, code := runIn(t, dir, args...); code != 2 {
			t.Fatalf("%v exited %d, want a usage error", args, code)
		}
	}
	if _, code := runIn(t, dir, "log", "--task", "mt-nope00", "--markdown"); code != 1 {
		t.Fatalf("a missing task exited %d, want 1", code)
	}
}

func TestReport(t *testing.T) {
	s, dir := storeIn(t)
	now := clockAt(s, time.Now().Add(-3*24*time.Hour).Truncate(time.Second))
	oldDone := mustCreate(t, s, "done long ago", 2)
	s.CloseIssue(oldDone.ID, "w1", "old work", false)
	mustDecide(t, s, DecisionInput{Text: "old decision", Why: "w"})
	*now = time.Now().Add(-time.Hour).Truncate(time.Second)
	done := mustCreate(t, s, "ship the log", 2)
	s.Claim(done.ID, "w1", ttl)
	mustDecide(t, s, DecisionInput{Text: "plain text", Why: "no LLM", Task: done.ID})
	superseded := mustDecide(t, s, DecisionInput{Text: "short ids", Why: "w"})
	mustDecide(t, s, DecisionInput{Text: "random ids", Why: "machines", Supersedes: []string{superseded.ID}})
	s.CloseIssue(done.ID, "w1", "added the command", false)
	busy := mustCreate(t, s, "write the report", 2)
	s.Claim(busy.ID, "w2", ttl)
	mustCreate(t, s, "publish", 2, busy.ID)
	mustCreate(t, s, "ready, not reported", 2)

	out, code := runIn(t, dir, "report", "--markdown")
	lines := strings.Split(out, "\n")
	if code != 0 || !strings.HasPrefix(lines[0], "## ") {
		t.Fatalf("report --markdown (exit %d):\n%s", code, out)
	}
	for _, want := range []string{
		"### Done\n\n- ship the log: added the command\n",
		"### Decided\n\n- plain text — no LLM — on: ship the log\n- random ids — machines\n",
		"### In progress\n\n- write the report (w2, for ",
		"### Blocked\n\n- publish — waits for: write the report\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report --markdown has no\n%s\nin\n%s", want, out)
		}
	}
	for _, not := range []string{"done long ago", "old decision", "short ids", "ready, not reported", "mt-", "md-"} {
		if strings.Contains(out, not) {
			t.Errorf("report --markdown mentions %q:\n%s", not, out)
		}
	}
	if out, _ := runIn(t, dir, "report", "--since", "7d"); !strings.Contains(out, "done long ago") || !strings.Contains(out, "old decision") ||
		!strings.Contains(out, done.ID) {
		t.Fatalf("report --since 7d:\n%s", out)
	}

	_, empty := storeIn(t)
	if out, code := runIn(t, empty, "report"); code != 0 || out != "" {
		t.Fatalf("report with nothing to say (exit %d) printed %q, want nothing", code, out)
	}
	if out, code := runIn(t, filepath.Join(t.TempDir(), "none"), "report", "--markdown"); code != 0 || out != "" {
		t.Fatalf("report without a database (exit %d) printed %q, want nothing", code, out)
	}
}

func TestReportIsHeadedByTheRepositoryNotTheWorktree(t *testing.T) {
	origin := newOrigin(t)
	dir := filepath.Join(t.TempDir(), "myrepo")
	git(t, filepath.Dir(dir), "clone", "--quiet", origin, dir)
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@localhost", "commit", "--quiet", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "some-worktree")
	git(t, dir, "worktree", "add", "--quiet", wt)
	t.Chdir(wt)
	if got := repoName(); got != "myrepo" {
		t.Fatalf("repoName in a worktree = %q, want myrepo", got)
	}
}

func TestAMemoryForgottenOnOneMachineOnlyStillConverges(t *testing.T) {
	kept := `{"ref":"mm-zobtv5","key":"","text":"t","updated_at":1800000000,"deleted_at":null}` + "\n"
	forgotten := `{"ref":"mm-zobtv5","key":"","text":"t","updated_at":1800000100,"deleted_at":1800000100}` + "\n"
	a, _ := newStore(t)
	b, _ := newStore(t)
	if _, err := a.Import(nil, nil, []byte(kept)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Import(nil, nil, []byte(forgotten)); err != nil {
		t.Fatal(err)
	}
	importInto(t, a, b)
	importInto(t, b, a)
	requireSame(t, a, b)
}

func TestMarkdownLeavesOutTheMemoryADecisionCameFrom(t *testing.T) {
	s, dir := storeIn(t)
	if _, err := s.Import(nil, nil, []byte(`{"ref":"mm-zobtv5","key":"","text":"bump the minor version","updated_at":`+
		fmt.Sprint(time.Now().Unix())+`,"deleted_at":null}`+"\n")); err != nil {
		t.Fatal(err)
	}
	is := mustCreate(t, s, "task", 2)
	mustDecide(t, s, DecisionInput{Text: "keep it", Why: "w", Task: is.ID, Evidence: "memory mm-zobtv5 said so"})

	out, _ := runIn(t, dir, "report", "--markdown")
	if strings.Contains(out, "mm-zobtv5)") || !strings.Contains(out, "- bump the minor version\n") {
		t.Fatalf("report --markdown shows the memory id:\n%s", out)
	}
	if !strings.Contains(out, "(memory mm-zobtv5 said so)") {
		t.Fatalf("report --markdown dropped evidence someone wrote:\n%s", out)
	}
	if out, _ := runIn(t, dir, "decisions"); !strings.Contains(out, "(memory mm-zobtv5)") {
		t.Fatalf("decisions no longer says where a decision came from:\n%s", out)
	}
	for _, c := range []struct {
		evidence string
		want     bool
	}{{"memory mm-zobtv5", true}, {"memory mm-zobtv5 said so", false}, {"PR #12", false}, {"memory notes", false}} {
		if got := fromMemory(c.evidence); got != c.want {
			t.Errorf("fromMemory(%q) = %v, want %v", c.evidence, got, c.want)
		}
	}
}
