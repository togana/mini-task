package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	statusOpen       = "open"
	statusInProgress = "in_progress"
	statusClosed     = "closed"
)

var migrations = []struct {
	version int
	sql     string
	fn      func(tx *sql.Tx) error
}{
	{2, `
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
`, nil},
	{3, `
ALTER TABLE issues ADD COLUMN ref TEXT NOT NULL DEFAULT '';
UPDATE issues SET ref = 'mt-' || id;
CREATE UNIQUE INDEX issues_ref ON issues (ref);
`, nil},
	{4, `
ALTER TABLE memories ADD COLUMN ref TEXT NOT NULL DEFAULT '';
ALTER TABLE memories ADD COLUMN deleted_at INTEGER;
`, fillMemoryRefs},
}

var schemaVersion = migrations[len(migrations)-1].version

const hasOpenBlocker = `EXISTS (SELECT 1 FROM deps d JOIN issues b ON b.id = d.depends_on_id
	WHERE d.issue_id = issues.id AND b.status <> 'closed')`

// A local write always moves updated_at past the version it replaces, even
// within the same second or behind another machine's clock, so that sync,
// where the larger updated_at wins, keeps it.
const bumpUpdated = `updated_at = MAX(?, updated_at + 1)`

const backToOpen = `status = 'open', assignee = '', lease_expires_at = NULL, lease_ttl = NULL, started_at = NULL`

const issueCols = `id, ref, title, description, status, priority, assignee,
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

type Reclaimed struct {
	ID             string    `json:"id"`
	Title          string    `json:"title"`
	PreviousOwner  string    `json:"previous_owner"`
	LeaseExpiredAt time.Time `json:"lease_expired_at"`
}

type Memory struct {
	ID        string    `json:"id"`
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

func randomSuffix() string { return strings.ToLower(rand.Text()[:6]) }

var (
	newRef       = func() string { return "mt-" + randomSuffix() }
	newMemoryRef = func() string { return "mm-" + randomSuffix() }
)

// keyRef derives a keyed memory's ref from its key, so that remembering the
// same key on two machines makes the same memory.
func keyRef(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "mm-" + strings.ToLower(base32.StdEncoding.EncodeToString(sum[:])[:6])
}

func normalizeRef(s string) (string, error) { return normalizePrefixed(s, "mt-", "task") }

func normalizeMemoryRef(s string) (string, error) { return normalizePrefixed(s, "mm-", "memory") }

func normalizePrefixed(s, prefix, what string) (string, error) {
	t := strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "#"), prefix)
	if t == "" {
		return "", fmt.Errorf("invalid %s id %q (expected %s<id>)", what, s, prefix)
	}
	return prefix + t, nil
}

func lookup(q dbtx, ref string) (int64, error) {
	var id int64
	err := q.QueryRow("SELECT id FROM issues WHERE ref = ?", ref).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%s not found", ref)
	}
	return id, err
}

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
		if err := s.inTx(s.migrate); err != nil {
			db.Close()
			return nil, fmt.Errorf("prepare schema: %w", err)
		}
	}
	return s, nil
}

func (s *Store) migrate(tx *sql.Tx) error {
	var v int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	for _, m := range migrations {
		if m.version <= v {
			continue
		}
		if _, err := tx.Exec(m.sql); err != nil {
			return fmt.Errorf("schema %d: %w", m.version, err)
		}
		if m.fn != nil {
			if err := m.fn(tx); err != nil {
				return fmt.Errorf("schema %d: %w", m.version, err)
			}
		}
	}
	_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion))
	return err
}

func fillMemoryRefs(tx *sql.Tx) error {
	rows, err := tx.Query("SELECT id, key FROM memories ORDER BY key IS NULL, id")
	if err != nil {
		return err
	}
	refs := map[int64]string{}
	used := map[string]bool{}
	for rows.Next() {
		var id int64
		var key sql.NullString
		if err := rows.Scan(&id, &key); err != nil {
			rows.Close()
			return err
		}
		ref := keyRef(key.String)
		if !key.Valid {
			for ref = newMemoryRef(); used[ref]; ref = newMemoryRef() {
			}
		}
		refs[id], used[ref] = ref, true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for id, ref := range refs {
		if _, err := tx.Exec("UPDATE memories SET ref = ? WHERE id = ?", ref, id); err != nil {
			return err
		}
	}
	_, err = tx.Exec("CREATE UNIQUE INDEX memories_ref ON memories (ref)")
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
	if err := r.Scan(&is.num, &is.ID, &is.Title, &is.Description, &is.Status, &is.Priority, &is.Assignee,
		&lease, &ttl, &started, &created, &updated, &closed, &is.CloseReason); err != nil {
		return nil, err
	}
	is.CreatedAt, is.UpdatedAt = unix(created), unix(updated)
	is.LeaseExpiresAt, is.StartedAt, is.ClosedAt = optUnix(lease), optUnix(started), optUnix(closed)
	return &is, nil
}

func optUnix(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := unix(n.Int64)
	return &t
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
	if err != nil {
		return nil, err
	}
	return is, annotate(q, []*Issue{is})
}

func annotate(q dbtx, issues []*Issue) error {
	rows, err := q.Query(`SELECT d.issue_id, b.ref FROM deps d JOIN issues b ON b.id = d.depends_on_id
		WHERE b.status <> 'closed' ORDER BY d.depends_on_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	m := map[int64][]string{}
	for rows.Next() {
		var a int64
		var b string
		if err := rows.Scan(&a, &b); err != nil {
			return err
		}
		m[a] = append(m[a], b)
	}
	for _, is := range issues {
		is.BlockedBy = m[is.num]
	}
	return rows.Err()
}

func cleanTitle(title string) (string, error) {
	t := strings.TrimSpace(title)
	if t == "" {
		return "", errors.New("title must not be empty")
	}
	return t, nil
}

func checkPriority(p int) error {
	if p < 0 || p > 4 {
		return errors.New("priority must be 0 (critical) to 4 (backlog)")
	}
	return nil
}

func (s *Store) Create(title, description string, priority int, needs []string) (*Issue, error) {
	title, err := cleanTitle(title)
	if err != nil {
		return nil, err
	}
	if err := checkPriority(priority); err != nil {
		return nil, err
	}
	var out *Issue
	err = s.inTx(func(tx *sql.Tx) error {
		ref, id, err := insertIssue(tx, title, description, priority, s.now().Unix())
		if err != nil {
			return err
		}
		for _, n := range needs {
			if err := addDep(tx, ref, n); err != nil {
				return err
			}
		}
		out, err = getIssue(tx, id)
		return err
	})
	return out, err
}

func insertIssue(tx dbtx, title, description string, priority int, now int64) (string, int64, error) {
	for range 10 {
		ref := newRef()
		var id int64
		err := tx.QueryRow(`INSERT INTO issues (ref, title, description, priority, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (ref) DO NOTHING RETURNING id`,
			ref, title, description, priority, now, now).Scan(&id)
		if !errors.Is(err, sql.ErrNoRows) {
			return ref, id, err
		}
	}
	return "", 0, errors.New("could not find an unused task id")
}

func (s *Store) Get(ref string) (*IssueDetail, error) {
	id, err := lookup(s.db, ref)
	if err != nil {
		return nil, err
	}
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
			var r DepRef
			if err := rows.Scan(&r.ID, &r.Title, &r.Status); err != nil {
				return err
			}
			*dst = append(*dst, r)
		}
		return rows.Err()
	}
	if err := load(&d.DependsOn, `SELECT b.ref, b.title, b.status FROM deps d JOIN issues b ON b.id = d.depends_on_id WHERE d.issue_id = ? ORDER BY b.id`); err != nil {
		return nil, err
	}
	if err := load(&d.Blocks, `SELECT b.ref, b.title, b.status FROM deps d JOIN issues b ON b.id = d.issue_id WHERE d.depends_on_id = ? ORDER BY b.id`); err != nil {
		return nil, err
	}
	return d, nil
}

type ListFilter struct {
	Status   string
	Assignee string
	Leased   bool
	All      bool
	Sort     string
}

const byPriority = "CASE status WHEN 'in_progress' THEN 0 WHEN 'open' THEN 1 ELSE 2 END, priority, id"

var listOrder = map[string]string{
	"":         byPriority,
	"priority": byPriority,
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
	if f.Leased {
		where = append(where, "lease_expires_at IS NOT NULL")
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

func (s *Store) Update(ref string, c Changes) (*Issue, error) {
	var out *Issue
	err := s.inTx(func(tx *sql.Tx) error {
		id, err := lookup(tx, ref)
		if err != nil {
			return err
		}
		set, args := []string{bumpUpdated}, []any{s.now().Unix()}
		if c.Title != nil {
			title, err := cleanTitle(*c.Title)
			if err != nil {
				return err
			}
			set, args = append(set, "title = ?"), append(args, title)
		}
		if c.Description != nil {
			set, args = append(set, "description = ?"), append(args, *c.Description)
		}
		if c.Priority != nil {
			if err := checkPriority(*c.Priority); err != nil {
				return err
			}
			set, args = append(set, "priority = ?"), append(args, *c.Priority)
		}
		if _, err := tx.Exec("UPDATE issues SET "+strings.Join(set, ", ")+" WHERE id = ?", append(args, id)...); err != nil {
			return err
		}
		out, err = getIssue(tx, id)
		return err
	})
	return out, err
}

func (s *Store) CloseIssue(ref, actor, reason string, force bool) (*Issue, []*Issue, error) {
	var out *Issue
	var unblocked []*Issue
	err := s.inTx(func(tx *sql.Tx) error {
		id, err := lookup(tx, ref)
		if err != nil {
			return err
		}
		is, err := getIssue(tx, id)
		if err != nil {
			return err
		}
		if is.Status == statusClosed {
			return fmt.Errorf("%s is already closed", is.ID)
		}
		if is.Status == statusInProgress && !force {
			if err := notYours(is, actor, "close"); err != nil {
				return err
			}
		}
		now := s.now().Unix()
		if _, err := tx.Exec(`UPDATE issues SET status = 'closed', closed_at = ?, close_reason = ?, `+bumpUpdated+`,
			lease_expires_at = NULL, lease_ttl = NULL WHERE id = ?`, now, reason, now, id); err != nil {
			return err
		}
		if out, err = getIssue(tx, id); err != nil {
			return err
		}
		unblocked, err = queryIssues(tx, `SELECT `+issueCols+` FROM issues WHERE status = 'open'
			AND EXISTS (SELECT 1 FROM deps x WHERE x.issue_id = issues.id AND x.depends_on_id = ?)
			AND NOT `+hasOpenBlocker+` ORDER BY priority, id`, id)
		return err
	})
	return out, unblocked, err
}

func (s *Store) Reopen(ref string) (*Issue, error) {
	var out *Issue
	err := s.inTx(func(tx *sql.Tx) error {
		id, err := lookup(tx, ref)
		if err != nil {
			return err
		}
		is, err := getIssue(tx, id)
		if err != nil {
			return err
		}
		if is.Status != statusClosed {
			return fmt.Errorf("%s is not closed (status: %s)", is.ID, is.Status)
		}
		if _, err := tx.Exec(`UPDATE issues SET `+backToOpen+`, closed_at = NULL, close_reason = '', `+bumpUpdated+`
			WHERE id = ?`, s.now().Unix(), id); err != nil {
			return err
		}
		out, err = getIssue(tx, id)
		return err
	})
	return out, err
}

func addDep(tx dbtx, ref, dependsOnRef string) error {
	if ref == dependsOnRef {
		return fmt.Errorf("%s cannot depend on itself", ref)
	}
	id, err := lookup(tx, ref)
	if err != nil {
		return err
	}
	dependsOn, err := lookup(tx, dependsOnRef)
	if err != nil {
		return err
	}
	var one int
	err = tx.QueryRow(`WITH RECURSIVE up (id) AS (
			SELECT ? UNION SELECT d.depends_on_id FROM deps d JOIN up ON d.issue_id = up.id)
		SELECT 1 FROM up WHERE id = ? LIMIT 1`, dependsOn, id).Scan(&one)
	if err == nil {
		return fmt.Errorf("%s already waits for %s: adding this would create a cycle", dependsOnRef, ref)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = tx.Exec("INSERT OR IGNORE INTO deps (issue_id, depends_on_id) VALUES (?, ?)", id, dependsOn)
	return err
}

func (s *Store) touch(tx dbtx, id int64) error {
	_, err := tx.Exec("UPDATE issues SET "+bumpUpdated+" WHERE id = ?", s.now().Unix(), id)
	return err
}

func (s *Store) AddDep(ref, dependsOnRef string) error {
	return s.inTx(func(tx *sql.Tx) error {
		if err := addDep(tx, ref, dependsOnRef); err != nil {
			return err
		}
		id, err := lookup(tx, ref)
		if err != nil {
			return err
		}
		return s.touch(tx, id)
	})
}

func (s *Store) RemoveDep(ref, dependsOnRef string) error {
	return s.inTx(func(tx *sql.Tx) error {
		id, err := lookup(tx, ref)
		if err != nil {
			return err
		}
		dependsOn, err := lookup(tx, dependsOnRef)
		if err != nil {
			return err
		}
		res, err := tx.Exec("DELETE FROM deps WHERE issue_id = ? AND depends_on_id = ?", id, dependsOn)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%s does not depend on %s", ref, dependsOnRef)
		}
		return s.touch(tx, id)
	})
}

const readyQuery = `SELECT ` + issueCols + ` FROM issues WHERE status = 'open' AND NOT ` + hasOpenBlocker + ` ORDER BY priority, id`

// reclaim returns in_progress tasks whose lease expired at least grace ago to
// the open pool. The grace window keeps a briefly paused worker from being
// robbed of live work.
func (s *Store) reclaim(tx dbtx, grace time.Duration) ([]Reclaimed, error) {
	cutoff := s.now().Add(-grace).Unix()
	rows, err := tx.Query(`SELECT ref, title, assignee, lease_expires_at FROM issues
		WHERE status = 'in_progress' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ? ORDER BY id`, cutoff)
	if err != nil {
		return nil, err
	}
	out := []Reclaimed{}
	for rows.Next() {
		var exp int64
		var r Reclaimed
		if err := rows.Scan(&r.ID, &r.Title, &r.PreviousOwner, &exp); err != nil {
			rows.Close()
			return nil, err
		}
		r.LeaseExpiredAt = unix(exp)
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	_, err = tx.Exec(`UPDATE issues SET `+backToOpen+`, `+bumpUpdated+`
		WHERE status = 'in_progress' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?`, s.now().Unix(), cutoff)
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
		started_at = ?, `+bumpUpdated+` WHERE id = ? AND status = 'open' AND NOT `+hasOpenBlocker,
		actor, now.Add(ttl).Unix(), int64(ttl/time.Second), now.Unix(), now.Unix(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Claim takes one specific task. Only an open, unblocked task can be claimed,
// so of several workers racing for it exactly one succeeds.
func (s *Store) Claim(ref, actor string, ttl time.Duration) (*Issue, error) {
	var out *Issue
	err := s.inTx(func(tx *sql.Tx) error {
		id, err := lookup(tx, ref)
		if err != nil {
			return err
		}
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

func (s *Store) ClaimNext(actor string, ttl, grace time.Duration) (*Issue, []Reclaimed, error) {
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

// Heartbeat pushes the lease forward on one task, or on every task the actor
// holds when ref is "". ttl == 0 keeps the length the claim was made with.
// Heartbeating a task you no longer hold is an error: the worker should stop.
func (s *Store) Heartbeat(actor, ref string, ttl time.Duration) ([]*Issue, error) {
	var out []*Issue
	err := s.inTx(func(tx *sql.Tx) error {
		held, heldArgs := "status = 'in_progress' AND assignee = ? AND lease_expires_at IS NOT NULL", []any{actor}
		var id int64
		if ref != "" {
			var err error
			if id, err = lookup(tx, ref); err != nil {
				return err
			}
			held, heldArgs = held+" AND id = ?", append(heldArgs, id)
		}
		secs := int64(ttl / time.Second)
		res, err := tx.Exec(`UPDATE issues SET
			lease_ttl = COALESCE(NULLIF(?, 0), lease_ttl),
			lease_expires_at = ? + COALESCE(NULLIF(?, 0), lease_ttl, 1800)
			WHERE `+held, append([]any{secs, s.now().Unix(), secs}, heldArgs...)...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 && ref != "" {
			is, err := getIssue(tx, id)
			if err != nil {
				return err
			}
			switch {
			case is.Status == statusInProgress && is.LeaseExpiresAt == nil:
				return fmt.Errorf("%s is claimed by %q on another machine: stop working on it", is.ID, is.Assignee)
			case is.Status == statusInProgress:
				return fmt.Errorf("%s is held by %q, not by you (%q): stop working on it", is.ID, is.Assignee, actor)
			}
			return fmt.Errorf("%s is no longer yours (status: %s): stop working on it", is.ID, is.Status)
		}
		out, err = queryIssues(tx, "SELECT "+issueCols+" FROM issues WHERE "+held+" ORDER BY id", heldArgs...)
		return err
	})
	return out, err
}

// A claim made on this machine always has a lease. An in_progress task
// without one was claimed on another machine, even under the same actor name,
// since the default actor is the checkout's folder name.
func notYours(is *Issue, actor, verb string) error {
	switch {
	case is.Assignee != actor:
		return fmt.Errorf("%s is claimed by %q, not by you (%q); use --force to %s it anyway", is.ID, is.Assignee, actor, verb)
	case is.LeaseExpiresAt == nil:
		return fmt.Errorf("%s is claimed by %q on another machine; use --force to %s it anyway", is.ID, is.Assignee, verb)
	}
	return nil
}

func (s *Store) Release(ref, actor string, force bool) (*Issue, error) {
	var out *Issue
	err := s.inTx(func(tx *sql.Tx) error {
		id, err := lookup(tx, ref)
		if err != nil {
			return err
		}
		is, err := getIssue(tx, id)
		if err != nil {
			return err
		}
		if is.Status != statusInProgress {
			return fmt.Errorf("%s is not in progress (status: %s)", is.ID, is.Status)
		}
		if !force {
			if err := notYours(is, actor, "release"); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`UPDATE issues SET `+backToOpen+`, `+bumpUpdated+` WHERE id = ?`, s.now().Unix(), id); err != nil {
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
		COALESCE(SUM(status = 'open' AND NOT `+hasOpenBlocker+`), 0),
		COALESCE(SUM(status = 'open' AND `+hasOpenBlocker+`), 0),
		COALESCE(SUM(status = 'in_progress'), 0),
		COALESCE(SUM(status = 'closed'), 0) FROM issues`).Scan(&st.Ready, &st.Blocked, &st.InProgress, &st.Closed)
	return st, err
}

func (s *Store) Remember(key, text string) (*Memory, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("memory text must not be empty")
	}
	var out *Memory
	err := s.inTx(func(tx *sql.Tx) error {
		now := s.now().Unix()
		var id int64
		if key == "" {
			for range 10 {
				err := tx.QueryRow(`INSERT INTO memories (ref, text, updated_at) VALUES (?, ?, ?)
					ON CONFLICT (ref) DO NOTHING RETURNING id`, newMemoryRef(), text, now).Scan(&id)
				if !errors.Is(err, sql.ErrNoRows) {
					if err != nil {
						return err
					}
					break
				}
			}
			if id == 0 {
				return errors.New("could not find an unused memory id")
			}
		} else if err := tx.QueryRow(`INSERT INTO memories (ref, key, text, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (key) DO UPDATE SET text = excluded.text, deleted_at = NULL,
				updated_at = MAX(excluded.updated_at, memories.updated_at + 1)
			RETURNING id`, keyRef(key), key, text, now).Scan(&id); err != nil {
			return err
		}
		ms, err := queryMemories(tx, "id = ?", id)
		if err != nil {
			return err
		}
		out = &ms[0]
		return nil
	})
	return out, err
}

// Forget leaves a tombstone instead of deleting the row, so that sync carries
// the forgetting to other machines.
func (s *Store) Forget(keyOrRef string) (string, error) {
	var ref string
	err := s.inTx(func(tx *sql.Tx) error {
		var deleted sql.NullInt64
		err := tx.QueryRow("SELECT ref, deleted_at FROM memories WHERE key = ?", keyOrRef).Scan(&ref, &deleted)
		if errors.Is(err, sql.ErrNoRows) {
			if r, nerr := normalizeMemoryRef(keyOrRef); nerr == nil {
				err = tx.QueryRow("SELECT ref, deleted_at FROM memories WHERE ref = ?", r).Scan(&ref, &deleted)
			}
		}
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("no memory with key or id %q", keyOrRef)
		case err != nil:
			return err
		case deleted.Valid:
			return fmt.Errorf("%s is already forgotten", ref)
		}
		now := s.now().Unix()
		_, err = tx.Exec("UPDATE memories SET deleted_at = ?, "+bumpUpdated+" WHERE ref = ?", now, now, ref)
		return err
	})
	return ref, err
}

func (s *Store) Memories() ([]Memory, error) { return queryMemories(s.db, "deleted_at IS NULL") }

func queryMemories(q dbtx, where string, args ...any) ([]Memory, error) {
	rows, err := q.Query("SELECT ref, COALESCE(key, ''), text, updated_at FROM memories WHERE "+where+" ORDER BY id", args...)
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
