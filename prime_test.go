package main

import (
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runPrimeHook(t *testing.T, dbDir string) (string, int) {
	t.Helper()
	isolateGit(t)
	t.Chdir(t.TempDir())
	t.Setenv("MINI_TASK_DIR", dbDir)
	return runCaptured(t, "prime", "--hook")
}

func runCaptured(t *testing.T, args ...string) (string, int) {
	t.Helper()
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

func TestPrimeHookSaysWhyTheDatabaseDoesNotOpen(t *testing.T) {
	missing := t.TempDir()

	newer := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(newer, dbName))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	db.Close()

	broken := t.TempDir()
	if err := os.WriteFile(filepath.Join(broken, dbName), []byte("not sqlite"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name, dir, want string
	}{
		{"missing", missing, "Run 'mini-task init'"},
		{"newer", newer, "update mini-task"},
		{"broken", broken, "not a database"},
	} {
		out, code := runPrimeHook(t, c.dir)
		if code != 0 {
			t.Errorf("%s: exit %d, want 0 so the session still starts", c.name, code)
		}
		if !strings.Contains(out, c.want) {
			t.Errorf("%s: prime --hook printed %q, want it to contain %q", c.name, out, c.want)
		}
		if c.name != "missing" && strings.Contains(out, "mini-task init") {
			t.Errorf("%s: prime --hook suggests init for a database that exists: %q", c.name, out)
		}
	}
}
