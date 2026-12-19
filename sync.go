package main

import (
	"bytes"
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
)

type taskRecord struct {
	Ref         string   `json:"ref"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Status      string   `json:"status"`
	Priority    int      `json:"priority"`
	Assignee    string   `json:"assignee"`
	StartedAt   *int64   `json:"started_at"`
	CreatedAt   int64    `json:"created_at"`
	UpdatedAt   int64    `json:"updated_at"`
	ClosedAt    *int64   `json:"closed_at"`
	CloseReason string   `json:"close_reason"`
	Needs       []string `json:"needs"`
}

type memoryRecord struct {
	Ref       string `json:"ref"`
	Key       string `json:"key"`
	Text      string `json:"text"`
	UpdatedAt int64  `json:"updated_at"`
	DeletedAt *int64 `json:"deleted_at"`
}

type ImportResult struct {
	Tasks    int      `json:"tasks_imported"`
	Memories int      `json:"memories_imported"`
	Warnings []string `json:"warnings,omitempty"`
}

type versioned[T any] struct {
	rec  T
	line []byte
	at   int64
}

func canonical(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// newer reports whether b replaces a: the larger updated_at wins, and on a tie
// the larger line, so every machine picks the same version.
func newer[T any](a, b versioned[T]) bool {
	if a.at != b.at {
		return b.at > a.at
	}
	return bytes.Compare(b.line, a.line) > 0
}

func readTasks(q dbtx) ([]versioned[taskRecord], map[string]int64, error) {
	rows, err := q.Query(`SELECT id, ref, title, description, status, priority, assignee,
		started_at, created_at, updated_at, closed_at, close_reason FROM issues`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	recs := map[string]*taskRecord{}
	ids := map[string]int64{}
	for rows.Next() {
		var id int64
		var r taskRecord
		var started, closed sql.NullInt64
		if err := rows.Scan(&id, &r.Ref, &r.Title, &r.Description, &r.Status, &r.Priority, &r.Assignee,
			&started, &r.CreatedAt, &r.UpdatedAt, &closed, &r.CloseReason); err != nil {
			return nil, nil, err
		}
		r.StartedAt, r.ClosedAt, r.Needs = optInt(started), optInt(closed), []string{}
		recs[r.Ref], ids[r.Ref] = &r, id
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	edges, err := readEdges(q)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range edges {
		recs[e[0]].Needs = append(recs[e[0]].Needs, e[1])
	}
	out := make([]versioned[taskRecord], 0, len(recs))
	for _, r := range recs {
		slices.Sort(r.Needs)
		out = append(out, versioned[taskRecord]{*r, canonical(r), r.UpdatedAt})
	}
	slices.SortFunc(out, func(a, b versioned[taskRecord]) int { return cmp.Compare(a.rec.Ref, b.rec.Ref) })
	return out, ids, nil
}

func readEdges(q dbtx) ([][2]string, error) {
	rows, err := q.Query(`SELECT a.ref, b.ref FROM deps d
		JOIN issues a ON a.id = d.issue_id JOIN issues b ON b.id = d.depends_on_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var e [2]string
		if err := rows.Scan(&e[0], &e[1]); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func readMemoryRecords(q dbtx) ([]versioned[memoryRecord], error) {
	rows, err := q.Query("SELECT ref, COALESCE(key, ''), text, updated_at, deleted_at FROM memories ORDER BY ref")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []versioned[memoryRecord]{}
	for rows.Next() {
		var r memoryRecord
		var deleted sql.NullInt64
		if err := rows.Scan(&r.Ref, &r.Key, &r.Text, &r.UpdatedAt, &deleted); err != nil {
			return nil, err
		}
		r.DeletedAt = optInt(deleted)
		out = append(out, versioned[memoryRecord]{r, canonical(r), r.UpdatedAt})
	}
	return out, rows.Err()
}

func optInt(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

func joinLines[T any](vs []versioned[T]) []byte {
	var buf bytes.Buffer
	for _, v := range vs {
		buf.Write(v.line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// Leases stay out of the export: they only mean something on the machine that
// holds the claim.
func (s *Store) Export() (tasks, memories []byte, err error) {
	err = s.inTx(func(tx *sql.Tx) error {
		ts, _, err := readTasks(tx)
		if err != nil {
			return err
		}
		ms, err := readMemoryRecords(tx)
		if err != nil {
			return err
		}
		tasks, memories = joinLines(ts), joinLines(ms)
		return nil
	})
	return tasks, memories, err
}

func parseLines[T any](name string, data []byte, ref func(T) string, at func(T) int64) (map[string]versioned[T], error) {
	out := map[string]versioned[T]{}
	for i, raw := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var r T
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, fmt.Errorf("%s line %d: %w", name, i+1, err)
		}
		if ref(r) == "" {
			return nil, fmt.Errorf("%s line %d: no ref", name, i+1)
		}
		v := versioned[T]{r, canonical(r), at(r)}
		if old, ok := out[ref(r)]; !ok || newer(old, v) {
			out[ref(r)] = v
		}
	}
	return out, nil
}

var legacyRef = regexp.MustCompile(`^mt-[0-9]+$`)

var errLegacyRefClash = errors.New("exists on both machines as different tasks (both databases numbered their tasks before random ids); nothing was imported")

// A remote version equal to the local one leaves the row, and so the local
// lease, alone. A newer version of the claim this machine holds, such as an
// edit made on another machine, keeps the lease too.
func (s *Store) Import(tasks, memories []byte) (ImportResult, error) {
	var res ImportResult
	remoteTasks, err := parseLines("tasks.jsonl", tasks,
		func(r taskRecord) string { return r.Ref }, func(r taskRecord) int64 { return r.UpdatedAt })
	if err != nil {
		return res, err
	}
	remoteMems, err := parseLines("memories.jsonl", memories,
		func(r memoryRecord) string { return r.Ref }, func(r memoryRecord) int64 { return r.UpdatedAt })
	if err != nil {
		return res, err
	}
	err = s.inTx(func(tx *sql.Tx) (err error) {
		if res.Tasks, res.Warnings, err = importTasks(tx, remoteTasks); err != nil {
			return err
		}
		res.Memories, err = importMemories(tx, remoteMems)
		return err
	})
	if err != nil {
		return ImportResult{}, err
	}
	return res, nil
}

func importTasks(tx dbtx, remote map[string]versioned[taskRecord]) (int, []string, error) {
	locals, ids, err := readTasks(tx)
	if err != nil {
		return 0, nil, err
	}
	local := map[string]versioned[taskRecord]{}
	for _, l := range locals {
		local[l.rec.Ref] = l
	}
	var winners []taskRecord
	for ref, r := range remote {
		l, ok := local[ref]
		if ok && legacyRef.MatchString(ref) && l.rec.CreatedAt != r.rec.CreatedAt {
			return 0, nil, fmt.Errorf("%s %w", ref, errLegacyRefClash)
		}
		if !ok || newer(l, r) {
			winners = append(winners, r.rec)
		}
	}
	slices.SortFunc(winners, func(a, b taskRecord) int {
		return cmp.Or(cmp.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.Ref, b.Ref))
	})
	for _, w := range winners {
		if id, ok := ids[w.Ref]; ok {
			const sameClaim = `status = 'in_progress' AND (status, assignee, started_at) IS (?, ?, ?)`
			claim := []any{w.Status, w.Assignee, w.StartedAt}
			_, err = tx.Exec(`UPDATE issues SET
				lease_expires_at = CASE WHEN `+sameClaim+` THEN lease_expires_at END,
				lease_ttl = CASE WHEN `+sameClaim+` THEN lease_ttl END,
				title = ?, description = ?, status = ?, priority = ?, assignee = ?,
				started_at = ?, created_at = ?, updated_at = ?, closed_at = ?, close_reason = ? WHERE id = ?`,
				append(append(claim, claim...), w.Title, w.Description, w.Status, w.Priority, w.Assignee,
					w.StartedAt, w.CreatedAt, w.UpdatedAt, w.ClosedAt, w.CloseReason, id)...)
		} else {
			err = tx.QueryRow(`INSERT INTO issues (ref, title, description, status, priority, assignee,
				started_at, created_at, updated_at, closed_at, close_reason) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				RETURNING id`, w.Ref, w.Title, w.Description, w.Status, w.Priority, w.Assignee,
				w.StartedAt, w.CreatedAt, w.UpdatedAt, w.ClosedAt, w.CloseReason).Scan(&id)
			ids[w.Ref] = id
		}
		if err != nil {
			return 0, nil, fmt.Errorf("import %s: %w", w.Ref, err)
		}
	}
	for _, w := range winners {
		if _, err := tx.Exec("DELETE FROM deps WHERE issue_id = ?", ids[w.Ref]); err != nil {
			return 0, nil, err
		}
		for _, n := range w.Needs {
			if dep, ok := ids[n]; ok {
				if _, err := tx.Exec("INSERT OR IGNORE INTO deps (issue_id, depends_on_id) VALUES (?, ?)", ids[w.Ref], dep); err != nil {
					return 0, nil, err
				}
			}
		}
	}
	if len(winners) == 0 {
		return 0, nil, nil
	}
	warnings, err := breakCycles(tx)
	return len(winners), warnings, err
}

// breakCycles removes dependency cycles that only exist once two machines'
// edges are put together. What it drops depends only on the merged graph and
// its updated_at values, so every machine that merges the same versions drops
// the same edge and writes the same new version of that task.
func breakCycles(tx dbtx) ([]string, error) {
	edges, err := readEdges(tx)
	if err != nil {
		return nil, err
	}
	graph := map[string][]string{}
	for _, e := range edges {
		graph[e[0]] = append(graph[e[0]], e[1])
	}
	updated := map[string]int64{}
	rows, err := tx.Query("SELECT ref, updated_at FROM issues")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ref string
		var at int64
		if err := rows.Scan(&ref, &at); err != nil {
			rows.Close()
			return nil, err
		}
		updated[ref] = at
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var warnings []string
	for {
		cycle := findCycle(graph)
		if cycle == nil {
			return warnings, nil
		}
		pick, newest := 0, int64(0)
		for i, ref := range cycle {
			newest = max(newest, updated[ref])
			if p := cycle[pick]; updated[ref] < updated[p] || (updated[ref] == updated[p] && ref < p) {
				pick = i
			}
		}
		from, to := cycle[pick], cycle[(pick+1)%len(cycle)]
		graph[from] = slices.DeleteFunc(graph[from], func(n string) bool { return n == to })
		updated[from] = newest + 1
		if _, err := tx.Exec(`DELETE FROM deps WHERE issue_id = (SELECT id FROM issues WHERE ref = ?)
			AND depends_on_id = (SELECT id FROM issues WHERE ref = ?)`, from, to); err != nil {
			return nil, err
		}
		if _, err := tx.Exec("UPDATE issues SET updated_at = ? WHERE ref = ?", newest+1, from); err != nil {
			return nil, err
		}
		warnings = append(warnings, fmt.Sprintf("%s no longer waits for %s: together with the other machine's dependencies it formed a cycle", from, to))
	}
}

// findCycle returns the first cycle met walking refs in sorted order, as the
// refs along it: each waits for the next, and the last for the first.
func findCycle(graph map[string][]string) []string {
	nodes := make([]string, 0, len(graph))
	for n := range graph {
		nodes = append(nodes, n)
		slices.Sort(graph[n])
	}
	slices.Sort(nodes)
	const (
		visiting = 1
		done     = 2
	)
	state := map[string]int{}
	var path []string
	var visit func(n string) []string
	visit = func(n string) []string {
		state[n] = visiting
		path = append(path, n)
		for _, m := range graph[n] {
			switch state[m] {
			case visiting:
				return slices.Clone(path[slices.Index(path, m):])
			case 0:
				if c := visit(m); c != nil {
					return c
				}
			}
		}
		path = path[:len(path)-1]
		state[n] = done
		return nil
	}
	for _, n := range nodes {
		if state[n] == 0 {
			if c := visit(n); c != nil {
				return c
			}
		}
	}
	return nil
}

func importMemories(tx dbtx, remote map[string]versioned[memoryRecord]) (int, error) {
	locals, err := readMemoryRecords(tx)
	if err != nil {
		return 0, err
	}
	local := map[string]versioned[memoryRecord]{}
	for _, l := range locals {
		local[l.rec.Ref] = l
	}
	var winners []memoryRecord
	for ref, r := range remote {
		if l, ok := local[ref]; !ok || newer(l, r) {
			winners = append(winners, r.rec)
		}
	}
	slices.SortFunc(winners, func(a, b memoryRecord) int {
		return cmp.Or(cmp.Compare(a.UpdatedAt, b.UpdatedAt), cmp.Compare(a.Ref, b.Ref))
	})
	for _, w := range winners {
		key := sql.NullString{String: w.Key, Valid: w.Key != ""}
		if _, err := tx.Exec(`INSERT INTO memories (ref, key, text, updated_at, deleted_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (ref) DO UPDATE SET key = excluded.key, text = excluded.text,
				updated_at = excluded.updated_at, deleted_at = excluded.deleted_at`,
			w.Ref, key, w.Text, w.UpdatedAt, w.DeletedAt); err != nil {
			return 0, fmt.Errorf("import %s: %w", w.Ref, err)
		}
	}
	return len(winners), nil
}
