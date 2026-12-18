package main

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	statusOpen       = "open"
	statusInProgress = "in_progress"
	statusClosed     = "closed"
)

const schema = `
CREATE TABLE IF NOT EXISTS issues (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	title            TEXT NOT NULL,
	description      TEXT NOT NULL DEFAULT '',
	status           TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'in_progress', 'closed')),
	priority         INTEGER NOT NULL DEFAULT 2 CHECK (priority BETWEEN 0 AND 4),
	assignee         TEXT NOT NULL DEFAULT '',
	lease_expires_at INTEGER,
	lease_ttl        INTEGER,
	started_at       INTEGER,
	created_at       INTEGER NOT NULL,
	updated_at       INTEGER NOT NULL,
	closed_at        INTEGER,
	close_reason     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS issues_status ON issues (status, priority, id);

-- issue_id cannot start until depends_on_id is closed.
CREATE TABLE IF NOT EXISTS deps (
	issue_id      INTEGER NOT NULL REFERENCES issues (id) ON DELETE CASCADE,
	depends_on_id INTEGER NOT NULL REFERENCES issues (id) ON DELETE CASCADE,
	PRIMARY KEY (issue_id, depends_on_id)
);
CREATE INDEX IF NOT EXISTS deps_reverse ON deps (depends_on_id);

CREATE TABLE IF NOT EXISTS memories (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	key        TEXT UNIQUE,
	text       TEXT NOT NULL,
	updated_at INTEGER NOT NULL
);
PRAGMA user_version = 2;
`

const schemaVersion = 2

// openBlocker is true for an issue that still has an unfinished dependency.
// It expects the outer row to be reachable as "issues" or the given alias.
func openBlocker(alias string) string {
	return `EXISTS (SELECT 1 FROM deps d JOIN issues b ON b.id = d.depends_on_id
		WHERE d.issue_id = ` + alias + `.id AND b.status <> 'closed')`
}

const issueCols = `id, title, description, status, priority, assignee,
	lease_expires_at, lease_ttl, started_at, created_at, updated_at, closed_at, close_reason`

type Issue struct {
	num            int64
	ID             string     `json:"id"`
	Title          string     `json:"title"`
	Description    string     `json:"description,omitempty"`
	Status         string     `json:"status"`
	Priority       int        `json:"priority"`
	Assignee       string     `json:"assignee,omitempty"`
	LeaseExpiresAt *time.Time `json:"lease_expires_at,omitempty"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	ClosedAt       *time.Time `json:"closed_at,omitempty"`
	CloseReason    string     `json:"close_reason,omitempty"`
	BlockedBy      []string   `json:"blocked_by,omitempty"`
}

type DepRef struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

type IssueDetail struct {
	*Issue
	DependsOn []DepRef `json:"depends_on"`
	Blocks    []DepRef `json:"blocks"`
}

// Reclaimed describes a claim taken back from a worker that stopped heartbeating.
type Reclaimed struct {
	ID             string    `json:"id"`
	Title          string    `json:"title"`
	PreviousOwner  string    `json:"previous_owner"`
	LeaseExpiredAt time.Time `json:"lease_expired_at"`
}

type Memory struct {
	ID        int64     `json:"id"`
	Key       string    `json:"key,omitempty"`
	Text      string    `json:"text"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Stats struct {
	Ready      int `json:"ready"`
	Blocked    int `json:"blocked"`
	InProgress int `json:"in_progress"`
	Closed     int `json:"closed"`
}

type Store struct {
	db  *sql.DB
	now func() time.Time
}

type dbtx interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func ref(id int64) string { return "mt-" + strconv.FormatInt(id, 10) }

func parseRef(s string) (int64, error) {
	t := strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "#"), "mt-")
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid task id %q (expected mt-<number>)", s)
	}
	return n, nil
}

// OpenStore opens the database, creating the schema on first use.
//
// Every transaction takes the write lock when it begins (_txlock=immediate), so
// a read-then-write such as "find the next ready task and claim it" is
// serialized across processes; busy_timeout makes the others wait their turn.
func OpenStore(path string) (*Store, error) {
	dsn := path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, now: time.Now}
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if v > schemaVersion {
		db.Close()
		return nil, fmt.Errorf("%s was written by a newer mini-task (schema %d, this binary knows %d)", path, v, schemaVersion)
	}
	if v < schemaVersion {
		if err := s.inTx(migrate); err != nil {
			db.Close()
			return nil, fmt.Errorf("prepare schema: %w", err)
		}
	}
	return s, nil
}

// migrate brings a new or older database to schemaVersion. It re-reads the
// version inside the transaction, so two processes racing to migrate do the
// work once.
func migrate(tx *sql.Tx) error {
	var v int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v == 0 {
		_, err := tx.Exec(schema)
		return err
	}
	if v == 1 {
		if _, err := tx.Exec("ALTER TABLE issues ADD COLUMN started_at INTEGER"); err != nil {
			return err
		}
	}
	_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion))
	return err
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) inTx(fn func(tx *sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func unix(n int64) time.Time { return time.Unix(n, 0).UTC() }

func scanIssue(r interface{ Scan(dest ...any) error }) (*Issue, error) {
	var is Issue
	var lease, ttl, started, closed sql.NullInt64
	var created, updated int64
	if err := r.Scan(&is.num, &is.Title, &is.Description, &is.Status, &is.Priority, &is.Assignee,
		&lease, &ttl, &started, &created, &updated, &closed, &is.CloseReason); err != nil {
		return nil, err
	}
	is.ID = ref(is.num)
	is.CreatedAt, is.UpdatedAt = unix(created), unix(updated)
	if lease.Valid {
		t := unix(lease.Int64)
		is.LeaseExpiresAt = &t
	}
	if started.Valid {
		t := unix(started.Int64)
		is.StartedAt = &t
	}
	if closed.Valid {
		t := unix(closed.Int64)
		is.ClosedAt = &t
	}
	return &is, nil
}

func queryIssues(q dbtx, query string, args ...any) ([]*Issue, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Issue{}
	for rows.Next() {
		is, err := scanIssue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, is)
	}
	return out, rows.Err()
}

func getIssue(q dbtx, id int64) (*Issue, error) {
	is, err := scanIssue(q.QueryRow("SELECT "+issueCols+" FROM issues WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%s not found", ref(id))
	}
	if err != nil {
		return nil, err
	}
	blockers, err := openBlockers(q, id)
	if err != nil {
		return nil, err
	}
	is.BlockedBy = blockers
	return is, nil
}

func openBlockers(q dbtx, id int64) ([]string, error) {
	rows, err := q.Query(`SELECT b.id FROM deps d JOIN issues b ON b.id = d.depends_on_id
		WHERE d.issue_id = ? AND b.status <> 'closed' ORDER BY b.id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, ref(n))
	}
	return out, rows.Err()
}

// annotate fills BlockedBy for a list of issues with one query.
func annotate(q dbtx, issues []*Issue) error {
	rows, err := q.Query(`SELECT d.issue_id, d.depends_on_id FROM deps d JOIN issues b ON b.id = d.depends_on_id
		WHERE b.status <> 'closed' ORDER BY d.depends_on_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	m := map[int64][]string{}
	for rows.Next() {
		var a, b int64
		if err := rows.Scan(&a, &b); err != nil {
			return err
		}
		m[a] = append(m[a], ref(b))
	}
	for _, is := range issues {
		is.BlockedBy = m[is.num]
	}
	return rows.Err()
}

// ---- issues ----

func (s *Store) Create(title, description string, priority int, needs []int64) (*Issue, error) {
	if strings.TrimSpace(title) == "" {
		return nil, errors.New("title must not be empty")
	}
	if priority < 0 || priority > 4 {
		return nil, errors.New("priority must be 0 (critical) to 4 (backlog)")
	}
	var out *Issue
	err := s.inTx(func(tx *sql.Tx) error {
		now := s.now().Unix()
		res, err := tx.Exec(`INSERT INTO issues (title, description, priority, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
			strings.TrimSpace(title), description, priority, now, now)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		for _, n := range needs {
			if err := addDep(tx, id, n); err != nil {
				return err
			}
		}
		out, err = getIssue(tx, id)
		return err
	})
	return out, err
}

func (s *Store) Get(id int64) (*IssueDetail, error) {
	is, err := getIssue(s.db, id)
	if err != nil {
		return nil, err
	}
	d := &IssueDetail{Issue: is, DependsOn: []DepRef{}, Blocks: []DepRef{}}
	load := func(dst *[]DepRef, query string) error {
		rows, err := s.db.Query(query, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n int64
			var r DepRef
			if err := rows.Scan(&n, &r.Title, &r.Status); err != nil {
				return err
			}
			r.ID = ref(n)
			*dst = append(*dst, r)
		}
		return rows.Err()
	}
	if err := load(&d.DependsOn, `SELECT b.id, b.title, b.status FROM deps d JOIN issues b ON b.id = d.depends_on_id WHERE d.issue_id = ? ORDER BY b.id`); err != nil {
		return nil, err
	}
	if err := load(&d.Blocks, `SELECT b.id, b.title, b.status FROM deps d JOIN issues b ON b.id = d.issue_id WHERE d.depends_on_id = ? ORDER BY b.id`); err != nil {
		return nil, err
	}
	return d, nil
}

type ListFilter struct {
	Status   string
	Assignee string
	All      bool
	Sort     string // "" or "priority", "created", "started", "closed"
}

// listOrder maps a sort name to its ORDER BY. Time sorts are oldest first;
// tasks without that time go last.
var listOrder = map[string]string{
	"":         "CASE status WHEN 'in_progress' THEN 0 WHEN 'open' THEN 1 ELSE 2 END, priority, id",
	"priority": "CASE status WHEN 'in_progress' THEN 0 WHEN 'open' THEN 1 ELSE 2 END, priority, id",
	"created":  "created_at, id",
	"started":  "started_at IS NULL, started_at, id",
	"closed":   "closed_at IS NULL, closed_at, id",
}

func (s *Store) List(f ListFilter) ([]*Issue, error) {
	where, args := []string{"1 = 1"}, []any{}
	switch {
	case f.Status != "":
		where, args = append(where, "status = ?"), append(args, f.Status)
	case !f.All:
		where = append(where, "status <> 'closed'")
	}
	if f.Assignee != "" {
		where, args = append(where, "assignee = ?"), append(args, f.Assignee)
	}
	order, ok := listOrder[f.Sort]
	if !ok {
		return nil, fmt.Errorf("unknown sort %q (use priority, created, started or closed)", f.Sort)
	}
	issues, err := queryIssues(s.db, "SELECT "+issueCols+" FROM issues WHERE "+strings.Join(where, " AND ")+
		" ORDER BY "+order, args...)
	if err != nil {
		return nil, err
	}
	return issues, annotate(s.db, issues)
}

type Changes struct {
	Title       *string
	Description *string
	Priority    *int
}

func (s *Store) Update(id int64, c Changes) (*Issue, error) {
	var out *Issue
	err := s.inTx(func(tx *sql.Tx) error {
		if _, err := getIssue(tx, id); err != nil {
			return err
		}
		set, args := []string{"updated_at = ?"}, []any{s.now().Unix()}
		if c.Title != nil {
			if strings.TrimSpace(*c.Title) == "" {
				return errors.New("title must not be empty")
			}
			set, args = append(set, "title = ?"), append(args, strings.TrimSpace(*c.Title))
		}
		if c.Description != nil {
			set, args = append(set, "description = ?"), append(args, *c.Description)
		}
		if c.Priority != nil {
			if *c.Priority < 0 || *c.Priority > 4 {
				return errors.New("priority must be 0 (critical) to 4 (backlog)")
			}
			set, args = append(set, "priority = ?"), append(args, *c.Priority)
		}
		if _, err := tx.Exec("UPDATE issues SET "+strings.Join(set, ", ")+" WHERE id = ?", append(args, id)...); err != nil {
			return err
		}
		var err error
		out, err = getIssue(tx, id)
		return err
	})
	return out, err
}

// CloseIssue marks a task done and reports which tasks it unblocked. A task
// another worker holds can only be closed with force.
func (s *Store) CloseIssue(id int64, actor, reason string, force bool) (*Issue, []*Issue, error) {
	var out *Issue
	var unblocked []*Issue
	err := s.inTx(func(tx *sql.Tx) error {
		is, err := getIssue(tx, id)
		if err != nil {
			return err
		}
		switch {
		case is.Status == statusClosed:
			return fmt.Errorf("%s is already closed", is.ID)
		case is.Status == statusInProgress && is.Assignee != actor && !force:
			return fmt.Errorf("%s is claimed by %q, not by you (%q); use --force to close it anyway", is.ID, is.Assignee, actor)
		}
		now := s.now().Unix()
		if _, err := tx.Exec(`UPDATE issues SET status = 'closed', closed_at = ?, close_reason = ?, updated_at = ?,
			lease_expires_at = NULL, lease_ttl = NULL WHERE id = ?`, now, reason, now, id); err != nil {
			return err
		}
		if out, err = getIssue(tx, id); err != nil {
			return err
		}
		unblocked, err = queryIssues(tx, `SELECT `+issueCols+` FROM issues WHERE status = 'open'
			AND EXISTS (SELECT 1 FROM deps x WHERE x.issue_id = issues.id AND x.depends_on_id = ?)
			AND NOT `+openBlocker("issues")+` ORDER BY priority, id`, id)
		return err
	})
	return out, unblocked, err
}

func (s *Store) Reopen(id int64) (*Issue, error) {
	var out *Issue
	err := s.inTx(func(tx *sql.Tx) error {
		is, err := getIssue(tx, id)
		if err != nil {
			return err
		}
		if is.Status != statusClosed {
			return fmt.Errorf("%s is not closed (status: %s)", is.ID, is.Status)
		}
		if _, err := tx.Exec(`UPDATE issues SET status = 'open', assignee = '', closed_at = NULL, close_reason = '',
			started_at = NULL, updated_at = ? WHERE id = ?`, s.now().Unix(), id); err != nil {
			return err
		}
		out, err = getIssue(tx, id)
		return err
	})
	return out, err
}

// ---- dependencies ----

func addDep(tx dbtx, id, dependsOn int64) error {
	if id == dependsOn {
		return fmt.Errorf("%s cannot depend on itself", ref(id))
	}
	for _, n := range []int64{id, dependsOn} {
		var one int
		if err := tx.QueryRow("SELECT 1 FROM issues WHERE id = ?", n).Scan(&one); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%s not found", ref(n))
		} else if err != nil {
			return err
		}
	}
	// Would dependsOn (directly or transitively) already wait for id?
	var one int
	err := tx.QueryRow(`WITH RECURSIVE up (id) AS (
			SELECT ? UNION SELECT d.depends_on_id FROM deps d JOIN up ON d.issue_id = up.id)
		SELECT 1 FROM up WHERE id = ? LIMIT 1`, dependsOn, id).Scan(&one)
	if err == nil {
		return fmt.Errorf("%s already waits for %s: adding this would create a cycle", ref(dependsOn), ref(id))
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = tx.Exec("INSERT OR IGNORE INTO deps (issue_id, depends_on_id) VALUES (?, ?)", id, dependsOn)
	return err
}

func (s *Store) AddDep(id, dependsOn int64) error {
	return s.inTx(func(tx *sql.Tx) error { return addDep(tx, id, dependsOn) })
}

func (s *Store) RemoveDep(id, dependsOn int64) error {
	return s.inTx(func(tx *sql.Tx) error {
		res, err := tx.Exec("DELETE FROM deps WHERE issue_id = ? AND depends_on_id = ?", id, dependsOn)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%s does not depend on %s", ref(id), ref(dependsOn))
		}
		return nil
	})
}

// ---- ready work, claims and leases ----

const readyQuery = `SELECT ` + issueCols + ` FROM issues WHERE status = 'open' AND NOT EXISTS (
	SELECT 1 FROM deps d JOIN issues b ON b.id = d.depends_on_id
	WHERE d.issue_id = issues.id AND b.status <> 'closed') ORDER BY priority, id`

// reclaim returns in_progress tasks whose lease expired at least grace ago to
// the open pool. The grace window keeps a briefly paused worker from being
// robbed of live work.
func (s *Store) reclaim(tx dbtx, grace time.Duration) ([]Reclaimed, error) {
	cutoff := s.now().Add(-grace).Unix()
	rows, err := tx.Query(`SELECT id, title, assignee, lease_expires_at FROM issues
		WHERE status = 'in_progress' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ? ORDER BY id`, cutoff)
	if err != nil {
		return nil, err
	}
	out := []Reclaimed{}
	for rows.Next() {
		var n, exp int64
		var r Reclaimed
		if err := rows.Scan(&n, &r.Title, &r.PreviousOwner, &exp); err != nil {
			rows.Close()
			return nil, err
		}
		r.ID, r.LeaseExpiredAt = ref(n), unix(exp)
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	_, err = tx.Exec(`UPDATE issues SET status = 'open', assignee = '', lease_expires_at = NULL, lease_ttl = NULL,
		started_at = NULL, updated_at = ? WHERE status = 'in_progress' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?`,
		s.now().Unix(), cutoff)
	return out, err
}

func (s *Store) Reclaim(grace time.Duration) ([]Reclaimed, error) {
	var out []Reclaimed
	err := s.inTx(func(tx *sql.Tx) (err error) {
		out, err = s.reclaim(tx, grace)
		return err
	})
	return out, err
}

// Ready lists claimable tasks, first taking back claims of dead workers.
func (s *Store) Ready(grace time.Duration) ([]*Issue, []Reclaimed, error) {
	var issues []*Issue
	var reclaimed []Reclaimed
	err := s.inTx(func(tx *sql.Tx) (err error) {
		if reclaimed, err = s.reclaim(tx, grace); err != nil {
			return err
		}
		issues, err = queryIssues(tx, readyQuery)
		return err
	})
	return issues, reclaimed, err
}

func (s *Store) claim(tx dbtx, id int64, actor string, ttl time.Duration) (bool, error) {
	now := s.now()
	res, err := tx.Exec(`UPDATE issues SET status = 'in_progress', assignee = ?, lease_expires_at = ?, lease_ttl = ?,
		started_at = ?, updated_at = ? WHERE id = ? AND status = 'open' AND NOT `+openBlocker("issues"),
		actor, now.Add(ttl).Unix(), int64(ttl/time.Second), now.Unix(), now.Unix(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Claim takes one specific task. Only an open, unblocked task can be claimed,
// so of several workers racing for it exactly one succeeds.
func (s *Store) Claim(id int64, actor string, ttl time.Duration) (*Issue, error) {
	if actor == "" {
		return nil, errors.New("actor must not be empty")
	}
	var out *Issue
	err := s.inTx(func(tx *sql.Tx) error {
		ok, err := s.claim(tx, id, actor, ttl)
		if err != nil {
			return err
		}
		is, err := getIssue(tx, id)
		if err != nil {
			return err
		}
		if !ok {
			switch {
			case is.Status == statusClosed:
				return fmt.Errorf("%s is already closed", is.ID)
			case is.Status == statusInProgress:
				return fmt.Errorf("%s is already claimed by %q", is.ID, is.Assignee)
			default:
				return fmt.Errorf("%s is blocked by %s", is.ID, strings.Join(is.BlockedBy, ", "))
			}
		}
		out = is
		return nil
	})
	return out, err
}

// ClaimNext claims the highest-priority ready task, or returns nil when there
// is none.
func (s *Store) ClaimNext(actor string, ttl, grace time.Duration) (*Issue, []Reclaimed, error) {
	if actor == "" {
		return nil, nil, errors.New("actor must not be empty")
	}
	var out *Issue
	var reclaimed []Reclaimed
	err := s.inTx(func(tx *sql.Tx) (err error) {
		if reclaimed, err = s.reclaim(tx, grace); err != nil {
			return err
		}
		var id int64
		err = tx.QueryRow(`SELECT id FROM (` + readyQuery + `) LIMIT 1`).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if ok, err := s.claim(tx, id, actor, ttl); err != nil || !ok {
			return err
		}
		out, err = getIssue(tx, id)
		return err
	})
	return out, reclaimed, err
}

// Heartbeat pushes the lease forward on one task (id > 0) or on every task the
// actor holds (id == 0). ttl == 0 keeps the length the claim was made with.
// Heartbeating a task you no longer hold is an error: the worker should stop.
func (s *Store) Heartbeat(actor string, id int64, ttl time.Duration) ([]*Issue, error) {
	var out []*Issue
	err := s.inTx(func(tx *sql.Tx) error {
		secs := int64(ttl / time.Second)
		query := `UPDATE issues SET
			lease_ttl = CASE WHEN ? > 0 THEN ? ELSE lease_ttl END,
			lease_expires_at = ? + CASE WHEN ? > 0 THEN ? ELSE COALESCE(lease_ttl, 1800) END
			WHERE status = 'in_progress' AND assignee = ?`
		args := []any{secs, secs, s.now().Unix(), secs, secs, actor}
		if id > 0 {
			query, args = query+" AND id = ?", append(args, id)
		}
		res, err := tx.Exec(query, args...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 && id > 0 {
			is, err := getIssue(tx, id)
			if err != nil {
				return err
			}
			if is.Status == statusInProgress {
				return fmt.Errorf("%s is held by %q, not by you (%q): stop working on it", is.ID, is.Assignee, actor)
			}
			return fmt.Errorf("%s is no longer yours (status: %s): stop working on it", is.ID, is.Status)
		}
		sel, selArgs := "SELECT "+issueCols+" FROM issues WHERE status = 'in_progress' AND assignee = ?", []any{actor}
		if id > 0 {
			sel, selArgs = sel+" AND id = ?", append(selArgs, id)
		}
		out, err = queryIssues(tx, sel+" ORDER BY id", selArgs...)
		return err
	})
	return out, err
}

// Release gives a claimed task back to the open pool.
func (s *Store) Release(id int64, actor string, force bool) (*Issue, error) {
	var out *Issue
	err := s.inTx(func(tx *sql.Tx) error {
		is, err := getIssue(tx, id)
		if err != nil {
			return err
		}
		if is.Status != statusInProgress {
			return fmt.Errorf("%s is not in progress (status: %s)", is.ID, is.Status)
		}
		if is.Assignee != actor && !force {
			return fmt.Errorf("%s is claimed by %q, not by you (%q); use --force to release it anyway", is.ID, is.Assignee, actor)
		}
		if _, err := tx.Exec(`UPDATE issues SET status = 'open', assignee = '', lease_expires_at = NULL, lease_ttl = NULL,
			started_at = NULL, updated_at = ? WHERE id = ?`, s.now().Unix(), id); err != nil {
			return err
		}
		out, err = getIssue(tx, id)
		return err
	})
	return out, err
}

func (s *Store) Stats() (Stats, error) {
	var st Stats
	err := s.db.QueryRow(`SELECT
		COALESCE(SUM(status = 'open' AND NOT `+openBlocker("issues")+`), 0),
		COALESCE(SUM(status = 'open' AND `+openBlocker("issues")+`), 0),
		COALESCE(SUM(status = 'in_progress'), 0),
		COALESCE(SUM(status = 'closed'), 0) FROM issues`).Scan(&st.Ready, &st.Blocked, &st.InProgress, &st.Closed)
	return st, err
}

// ---- memories ----

func (s *Store) Remember(key, text string) (*Memory, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("memory text must not be empty")
	}
	var out *Memory
	err := s.inTx(func(tx *sql.Tx) error {
		now := s.now().Unix()
		var id int64
		if key == "" {
			res, err := tx.Exec("INSERT INTO memories (text, updated_at) VALUES (?, ?)", text, now)
			if err != nil {
				return err
			}
			if id, err = res.LastInsertId(); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(`INSERT INTO memories (key, text, updated_at) VALUES (?, ?, ?)
				ON CONFLICT (key) DO UPDATE SET text = excluded.text, updated_at = excluded.updated_at`, key, text, now); err != nil {
				return err
			}
			if err := tx.QueryRow("SELECT id FROM memories WHERE key = ?", key).Scan(&id); err != nil {
				return err
			}
		}
		out = &Memory{ID: id, Key: key, Text: text, UpdatedAt: unix(now)}
		return nil
	})
	return out, err
}

// Forget removes a memory by key, or by number when no key matches.
func (s *Store) Forget(keyOrID string) error {
	return s.inTx(func(tx *sql.Tx) error {
		res, err := tx.Exec("DELETE FROM memories WHERE key = ?", keyOrID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
		if id, perr := strconv.ParseInt(keyOrID, 10, 64); perr == nil {
			if res, err = tx.Exec("DELETE FROM memories WHERE id = ?", id); err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				return nil
			}
		}
		return fmt.Errorf("no memory with key or number %q", keyOrID)
	})
}

func (s *Store) Memories() ([]Memory, error) {
	rows, err := s.db.Query("SELECT id, COALESCE(key, ''), text, updated_at FROM memories ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Memory{}
	for rows.Next() {
		var m Memory
		var at int64
		if err := rows.Scan(&m.ID, &m.Key, &m.Text, &at); err != nil {
			return nil, err
		}
		m.UpdatedAt = unix(at)
		out = append(out, m)
	}
	return out, rows.Err()
}
