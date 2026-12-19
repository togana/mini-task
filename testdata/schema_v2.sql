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
