package main

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The decision log only grows. A decision stops being in effect when a later
// row supersedes it: another decision, or a retraction (what forget adds).
const (
	kindDecision   = "decision"
	kindRetraction = "retraction"
)

const liveDecision = `kind = 'decision' AND NOT EXISTS (SELECT 1 FROM supersedes x WHERE x.target = decisions.ref)`

const decisionCols = `id, ref, kind, text, why, task, evidence, key, actor, created_at`

type Decision struct {
	num          int64
	ID           string    `json:"id"`
	Kind         string    `json:"kind"`
	Text         string    `json:"text,omitempty"`
	Why          string    `json:"why,omitempty"`
	Task         string    `json:"task,omitempty"`
	Evidence     string    `json:"evidence,omitempty"`
	Key          string    `json:"key,omitempty"`
	Supersedes   []string  `json:"supersedes,omitempty"`
	SupersededBy []string  `json:"superseded_by,omitempty"`
	Live         bool      `json:"live"`
	Actor        string    `json:"actor,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// decisionRecord is a decision as it travels between machines.
type decisionRecord struct {
	Ref        string   `json:"ref"`
	Kind       string   `json:"kind"`
	Text       string   `json:"text"`
	Why        string   `json:"why"`
	Task       string   `json:"task"`
	Evidence   string   `json:"evidence"`
	Key        string   `json:"key"`
	Supersedes []string `json:"supersedes"`
	Actor      string   `json:"actor"`
	CreatedAt  int64    `json:"created_at"`
}

type DecisionInput struct {
	Text, Why, Task, Evidence, Key, Actor string
	Supersedes                            []string
}

type DecisionFilter struct {
	All   bool     // also superseded decisions and retractions
	Tasks []string // only decisions on these tasks, "" meaning on no task; nil = all
}

func hashRef(prefix string, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return prefix + strings.ToLower(base32.StdEncoding.EncodeToString(sum[:])[:6])
}

// legacyDecisions turns a memory from schema 4 or a memories.jsonl into
// decision rows. Every machine must turn the same memory into the same rows,
// or the next sync would carry each memory twice; and one ref must never
// stand for two different rows, which no sync could reconcile, since
// decisions are never changed. A live memory without a key never changes, so
// its id carries over. Forgetting moves its time, and a keyed one kept its id
// across rewrites, so those take their id from the content: a machine that
// had not caught up then adds a second decision, which shows as such (two
// live under one key) instead of the machines disagreeing forever.
func legacyDecisions(m memoryRecord) []decisionRecord {
	at := m.UpdatedAt
	if m.DeletedAt != nil {
		at = *m.DeletedAt
	}
	ref := "md-" + strings.TrimPrefix(m.Ref, "mm-")
	if m.Key != "" || m.DeletedAt != nil {
		ref = hashRef("md-", m.Ref, m.Key, m.Text, strconv.FormatInt(at, 10))
	}
	out := []decisionRecord{{Ref: ref, Kind: kindDecision, Text: m.Text, Key: m.Key,
		Evidence: memoryEvidence + m.Ref, Supersedes: []string{}, CreatedAt: at}}
	if m.DeletedAt != nil {
		out = append(out, decisionRecord{Ref: hashRef("md-", "forget", ref), Kind: kindRetraction,
			Evidence: "forgotten memory " + m.Ref, Supersedes: []string{ref}, CreatedAt: at})
	}
	return out
}

// memoryEvidence starts the evidence of a decision brought over from a
// memory, followed by the memory's id.
const memoryEvidence = "memory "

// fromMemory says whether evidence only names the memory a decision came
// from. Such rows are never changed, so readers outside mini-task are spared
// the id where it is shown, not where it is stored.
func fromMemory(evidence string) bool {
	ref, ok := strings.CutPrefix(evidence, memoryEvidence)
	return ok && strings.HasPrefix(ref, "mm-") && !strings.ContainsAny(ref, " \t\n")
}

func memoriesToDecisions(tx *sql.Tx) error {
	rows, err := tx.Query("SELECT ref, COALESCE(key, ''), text, updated_at, deleted_at FROM memories ORDER BY id")
	if err != nil {
		return err
	}
	var recs []decisionRecord
	for rows.Next() {
		var m memoryRecord
		var deleted sql.NullInt64
		if err := rows.Scan(&m.Ref, &m.Key, &m.Text, &m.UpdatedAt, &deleted); err != nil {
			rows.Close()
			return err
		}
		m.DeletedAt = optInt(deleted)
		recs = append(recs, legacyDecisions(m)...)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range recs {
		if _, err := insertDecision(tx, r); err != nil {
			return err
		}
	}
	_, err = tx.Exec("DROP TABLE memories")
	return err
}

// insertDecision adds r unless a row with its ref exists, and says whether it did.
func insertDecision(tx dbtx, r decisionRecord) (bool, error) {
	var id int64
	err := tx.QueryRow(`INSERT INTO decisions (ref, kind, text, why, task, evidence, key, actor, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (ref) DO NOTHING RETURNING id`,
		r.Ref, r.Kind, r.Text, r.Why, r.Task, r.Evidence, r.Key, r.Actor, r.CreatedAt).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("decision %s: %w", r.Ref, err)
	}
	for _, t := range r.Supersedes {
		if _, err := tx.Exec("INSERT OR IGNORE INTO supersedes (decision_id, target) VALUES (?, ?)", id, t); err != nil {
			return false, err
		}
	}
	return true, nil
}

func supersedeEdges(q dbtx) (map[string][]string, map[string][]string, error) {
	rows, err := q.Query(`SELECT d.ref, x.target FROM supersedes x JOIN decisions d ON d.id = x.decision_id
		ORDER BY d.created_at, d.id, x.target`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	forward, back := map[string][]string{}, map[string][]string{}
	for rows.Next() {
		var from, to string
		if err := rows.Scan(&from, &to); err != nil {
			return nil, nil, err
		}
		forward[from] = append(forward[from], to)
		back[to] = append(back[to], from)
	}
	return forward, back, rows.Err()
}

func queryDecisions(q dbtx, where string, args ...any) ([]*Decision, error) {
	rows, err := q.Query("SELECT "+decisionCols+" FROM decisions WHERE "+where+" ORDER BY created_at, id", args...)
	if err != nil {
		return nil, err
	}
	out := []*Decision{}
	for rows.Next() {
		var d Decision
		var at int64
		if err := rows.Scan(&d.num, &d.ID, &d.Kind, &d.Text, &d.Why, &d.Task, &d.Evidence, &d.Key, &d.Actor, &at); err != nil {
			rows.Close()
			return nil, err
		}
		d.CreatedAt = unix(at)
		out = append(out, &d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	forward, back, err := supersedeEdges(q)
	if err != nil {
		return nil, err
	}
	for _, d := range out {
		d.Supersedes, d.SupersededBy = forward[d.ID], back[d.ID]
		d.Live = d.Kind == kindDecision && len(d.SupersededBy) == 0
	}
	return out, nil
}

func getDecision(q dbtx, ref string) (*Decision, error) {
	ds, err := queryDecisions(q, "ref = ?", ref)
	if err != nil {
		return nil, err
	}
	if len(ds) == 0 {
		return nil, fmt.Errorf("%s not found", ref)
	}
	return ds[0], nil
}

func notInEffect(d *Decision) error {
	if d.Kind == kindRetraction {
		return fmt.Errorf("%s retracts %s; it is not a decision", d.ID, strings.Join(d.Supersedes, ", "))
	}
	return fmt.Errorf("%s is no longer in effect: %s superseded it", d.ID, strings.Join(d.SupersededBy, ", "))
}

func (s *Store) Decide(in DecisionInput) (*Decision, error) {
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return nil, errors.New("say what was decided")
	}
	var out *Decision
	err := s.inTx(func(tx *sql.Tx) error {
		if in.Task != "" {
			if _, err := lookup(tx, in.Task); err != nil {
				return err
			}
		}
		var targets []string
		keys := map[string]bool{}
		for _, ref := range in.Supersedes {
			d, err := getDecision(tx, ref)
			if err != nil {
				return err
			}
			if !d.Live {
				return notInEffect(d)
			}
			targets = append(targets, d.ID)
			if d.Key != "" {
				keys[d.Key] = true
			}
		}
		key := strings.TrimSpace(in.Key)
		if key == "" && len(keys) == 1 {
			for k := range keys {
				key = k
			}
		}
		if key != "" {
			same, err := queryDecisions(tx, "key = ? AND "+liveDecision, key)
			if err != nil {
				return err
			}
			for _, d := range same {
				targets = append(targets, d.ID)
			}
		}
		slices.Sort(targets)
		rec := decisionRecord{Kind: kindDecision, Text: text, Why: strings.TrimSpace(in.Why), Task: in.Task,
			Evidence: strings.TrimSpace(in.Evidence), Key: key, Supersedes: slices.Compact(targets),
			Actor: in.Actor, CreatedAt: s.now().Unix()}
		ref, err := insertNewDecision(tx, rec)
		if err != nil {
			return err
		}
		out, err = getDecision(tx, ref)
		return err
	})
	return out, err
}

func insertNewDecision(tx dbtx, rec decisionRecord) (string, error) {
	for range 10 {
		rec.Ref = newDecisionRef()
		ok, err := insertDecision(tx, rec)
		if err != nil || ok {
			return rec.Ref, err
		}
	}
	return "", errors.New("could not find an unused decision id")
}

// Forget retracts the decisions in effect under a key, or one decision by id.
func (s *Store) Forget(keyOrRef, actor, why string) (*Decision, error) {
	var out *Decision
	err := s.inTx(func(tx *sql.Tx) error {
		targets, err := queryDecisions(tx, "key = ? AND "+liveDecision, keyOrRef)
		if err != nil {
			return err
		}
		if len(targets) == 0 {
			ref, nerr := normalizeDecisionRef(keyOrRef)
			if nerr != nil {
				return fmt.Errorf("no decision in effect with key or id %q", keyOrRef)
			}
			d, err := getDecision(tx, ref)
			if err != nil {
				return fmt.Errorf("no decision in effect with key or id %q", keyOrRef)
			}
			if !d.Live {
				return notInEffect(d)
			}
			targets = []*Decision{d}
		}
		// A retraction belongs to the task of what it retracts, so it shows in that task's log.
		rec := decisionRecord{Kind: kindRetraction, Why: strings.TrimSpace(why), Task: targets[0].Task,
			Actor: actor, CreatedAt: s.now().Unix()}
		for _, d := range targets {
			rec.Supersedes = append(rec.Supersedes, d.ID)
			if d.Task != rec.Task {
				rec.Task = ""
			}
		}
		slices.Sort(rec.Supersedes)
		ref, err := insertNewDecision(tx, rec)
		if err != nil {
			return err
		}
		out, err = getDecision(tx, ref)
		return err
	})
	return out, err
}

func (s *Store) Decisions(f DecisionFilter) ([]*Decision, error) {
	where, args := []string{"1 = 1"}, []any{}
	if !f.All {
		where = append(where, liveDecision)
	}
	if f.Tasks != nil {
		if len(f.Tasks) == 0 {
			return []*Decision{}, nil
		}
		where = append(where, "task IN ("+placeholders(len(f.Tasks))+")")
		for _, t := range f.Tasks {
			args = append(args, t)
		}
	}
	return queryDecisions(s.db, strings.Join(where, " AND "), args...)
}

// DecisionCount counts the decisions ever made on a task, superseded ones included.
func (s *Store) DecisionCount(task string) (int, error) {
	var n int
	err := s.db.QueryRow("SELECT COUNT(*) FROM decisions WHERE kind = 'decision' AND task = ?", task).Scan(&n)
	return n, err
}

type LogEntry struct {
	At       time.Time `json:"at"`
	Event    string    `json:"event"` // created, decided, retracted or closed
	ID       string    `json:"id"`
	Title    string    `json:"title,omitempty"`
	Reason   string    `json:"reason,omitempty"`
	Decision *Decision `json:"decision,omitempty"`
	rank     int
	seq      int64
}

// Log puts the creation and close of tasks and the decision log in one
// timeline, of the given tasks only when there are any. A task shows its
// latest close only: reopen forgets the earlier one.
func (s *Store) Log(since time.Time, tasks []string) ([]LogEntry, error) {
	var out []LogEntry
	err := s.inTx(func(tx *sql.Tx) error {
		where, args := "1 = 1", []any{}
		if len(tasks) > 0 {
			for _, t := range tasks {
				if _, err := lookup(tx, t); err != nil {
					return err
				}
				args = append(args, t)
			}
			where = "ref IN (" + placeholders(len(tasks)) + ")"
		}
		issues, err := queryIssues(tx, "SELECT "+issueCols+" FROM issues WHERE "+where+" ORDER BY id", args...)
		if err != nil {
			return err
		}
		for _, is := range issues {
			if !is.CreatedAt.Before(since) {
				out = append(out, LogEntry{At: is.CreatedAt, Event: "created", ID: is.ID, Title: is.Title, seq: is.num})
			}
			if is.ClosedAt != nil && !is.ClosedAt.Before(since) {
				out = append(out, LogEntry{At: *is.ClosedAt, Event: "closed", ID: is.ID, Title: is.Title,
					Reason: is.CloseReason, rank: 2, seq: is.num})
			}
		}
		dwhere, dargs := "created_at >= ?", []any{since.Unix()}
		if len(tasks) > 0 {
			dwhere, dargs = dwhere+" AND task IN ("+placeholders(len(tasks))+")", append(dargs, args...)
		}
		ds, err := queryDecisions(tx, dwhere, dargs...)
		if err != nil {
			return err
		}
		for _, d := range ds {
			ev := "decided"
			if d.Kind == kindRetraction {
				ev = "retracted"
			}
			out = append(out, LogEntry{At: d.CreatedAt, Event: ev, ID: d.ID, Decision: d, rank: 1, seq: d.num})
		}
		return nil
	})
	slices.SortStableFunc(out, func(a, b LogEntry) int {
		return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.rank, b.rank), cmp.Compare(a.seq, b.seq))
	})
	return out, err
}

func placeholders(n int) string { return strings.Repeat(", ?", n)[2:] }

func readDecisionRecords(q dbtx) ([]versioned[decisionRecord], error) {
	ds, err := queryDecisions(q, "1 = 1")
	if err != nil {
		return nil, err
	}
	out := make([]versioned[decisionRecord], 0, len(ds))
	for _, d := range ds {
		r := decisionRecord{Ref: d.ID, Kind: d.Kind, Text: d.Text, Why: d.Why, Task: d.Task, Evidence: d.Evidence,
			Key: d.Key, Supersedes: slices.Sorted(slices.Values(d.Supersedes)), Actor: d.Actor, CreatedAt: d.CreatedAt.Unix()}
		if r.Supersedes == nil {
			r.Supersedes = []string{}
		}
		out = append(out, versioned[decisionRecord]{r, canonical(r), r.CreatedAt})
	}
	slices.SortFunc(out, func(a, b versioned[decisionRecord]) int { return cmp.Compare(a.rec.Ref, b.rec.Ref) })
	return out, nil
}

// decisionForks finds what two machines left in effect side by side: one
// decision superseded on each, or the same key decided on each. Only forks
// that involve a decision in touched are reported, so a fork is reported by
// the sync that brings it, not by every later one. Which side to keep is left
// to the user.
func decisionForks(q dbtx, touched map[string]bool) ([]string, error) {
	live, err := queryDecisions(q, liveDecision)
	if err != nil {
		return nil, err
	}
	isLive := map[string]bool{}
	for _, d := range live {
		isLive[d.ID] = true
	}
	_, back, err := supersedeEdges(q)
	if err != nil {
		return nil, err
	}
	heads := func(from string) []string {
		var out []string
		seen := map[string]bool{}
		var walk func(string)
		walk = func(n string) {
			if seen[n] {
				return
			}
			seen[n] = true
			if isLive[n] {
				out = append(out, n)
			}
			for _, m := range back[n] {
				walk(m)
			}
		}
		walk(from)
		return out
	}
	involves := func(refs []string) bool {
		return slices.ContainsFunc(refs, func(r string) bool { return touched[r] })
	}
	var warnings []string
	reported := map[string]bool{}
	targets := make([]string, 0, len(back))
	for t := range back {
		targets = append(targets, t)
	}
	slices.Sort(targets)
	for _, t := range targets {
		if len(back[t]) < 2 {
			continue
		}
		var hs []string
		for _, b := range back[t] {
			hs = append(hs, heads(b)...)
		}
		slices.Sort(hs)
		hs = slices.Compact(hs)
		if len(hs) < 2 || !involves(append(slices.Clone(back[t]), hs...)) {
			continue
		}
		reported[strings.Join(hs, " ")] = true
		warnings = append(warnings, fmt.Sprintf("%s was superseded on more than one machine, so %s are all in effect; settle it with 'mini-task decide \"...\" --why \"...\"%s'",
			t, strings.Join(hs, ", "), supersedesFlags(hs)))
	}
	byKey := map[string][]string{}
	for _, d := range live {
		if d.Key != "" {
			byKey[d.Key] = append(byKey[d.Key], d.ID)
		}
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		hs := slices.Sorted(slices.Values(byKey[k]))
		if len(hs) < 2 || reported[strings.Join(hs, " ")] || !involves(hs) {
			continue
		}
		warnings = append(warnings, fmt.Sprintf("%s are all in effect under the key %q; settle it with 'mini-task decide \"...\" --why \"...\" --key %s'",
			strings.Join(hs, ", "), k, k))
	}
	return warnings, nil
}

func supersedesFlags(refs []string) string {
	var b strings.Builder
	for _, r := range refs {
		b.WriteString(" --supersedes " + r)
	}
	return b.String()
}
