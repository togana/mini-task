package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupScope(t *testing.T) {
	isolateGit(t)
	main, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git(t, main, "init", "--quiet")
	git(t, main, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--quiet", "--allow-empty", "-m", "init")
	wt := filepath.Join(main, "wt")
	git(t, main, "worktree", "add", "--quiet", wt)
	mainLocal := filepath.Join(main, ".claude", "settings.local.json")
	wtProject := filepath.Join(wt, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(mainLocal), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mainLocal, []byte(`{"enabledPlugins":{"p@m":true},"outputStyle":"s"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(wt)

	if code := run([]string{"setup", "claude", "--scope", "user"}); code == 0 {
		t.Fatal("an unknown scope was accepted")
	}
	for range 2 {
		if code := run([]string{"setup", "claude", "--scope", "local"}); code != 0 {
			t.Fatalf("setup --scope local exited %d", code)
		}
	}
	data, err := os.ReadFile(mainLocal)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{primeHook, "mini-task heartbeat --quiet", `"p@m": true`, `"outputStyle": "s"`} {
		if strings.Count(string(data), want) != 1 {
			t.Errorf("want %q once in the main checkout's local settings:\n%s", want, data)
		}
	}
	if got, err := os.ReadDir(filepath.Join(wt, ".claude")); err == nil {
		t.Errorf("--scope local wrote to the worktree: %v", got)
	}
	if got := git(t, main, "status", "--porcelain", "--untracked-files=all", ".claude"); got != "" {
		t.Errorf("git sees the local settings: %s", got)
	}
	exclude, _ := os.ReadFile(filepath.Join(main, ".git", "info", "exclude"))
	if n := strings.Count(string(exclude), "settings.local.json"); n != 1 {
		t.Errorf("exclude has %d lines for the local settings, want 1:\n%s", n, exclude)
	}

	if code := run([]string{"setup", "claude"}); code != 0 {
		t.Fatalf("setup exited %d", code)
	}
	if data, _ := os.ReadFile(wtProject); !strings.Contains(string(data), primeHook) {
		t.Errorf("without --scope the hooks are not in the worktree's settings.json: %s", data)
	}
}
