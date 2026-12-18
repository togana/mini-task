package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	agentsStart = "<!-- mini-task:start -->"
	agentsEnd   = "<!-- mini-task:end -->"
)

const agentsSection = agentsStart + `
## Task tracking

This project tracks work with ` + "`mini-task`" + `. Do not keep task lists in markdown.

- Run ` + "`mini-task prime`" + ` at the start of a session for the workflow and project memories.
- When asked to do something, split it into tasks with ` + "`mini-task create`" + ` first, then ` + "`mini-task claim <id>`" + ` and ` + "`mini-task close <id> --reason \"...\"`" + ` each one.
- To work through queued tasks, repeat ` + "`mini-task ready --claim --json`" + ` until it returns null.
- Store durable project facts with ` + "`mini-task remember \"...\"`" + `.
` + agentsEnd + "\n"

func cmdInit(args []string) error {
	o := newOpts("init", "")
	var noAgents bool
	o.fs.BoolVar(&noAgents, "no-agents", false, "do not add a section to AGENTS.md")
	if _, err := o.parse(args); err != nil {
		return err
	}
	dir, err := dataDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// The database is local working state, not something to commit.
	ignore := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(ignore); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(ignore, []byte("*\n"), 0o644); err != nil {
			return err
		}
	}
	path := filepath.Join(dir, dbName)
	_, statErr := os.Stat(path)
	existed := statErr == nil
	s, err := OpenStore(path)
	if err != nil {
		return err
	}
	s.Close()

	agents := ""
	if !noAgents {
		root, err := worktreeRoot()
		if err != nil {
			return err
		}
		agents = filepath.Join(root, "AGENTS.md")
		if err := writeAgentsSection(agents); err != nil {
			return err
		}
	}
	out := map[string]any{"database": path, "created": !existed, "agents_file": agents}
	return o.emit(out, func() {
		if existed {
			fmt.Println("database already exists:", path)
		} else {
			fmt.Println("created database:", path)
		}
		if agents != "" {
			fmt.Println("wrote task-tracking section:", agents)
		}
		fmt.Println("next: 'mini-task setup claude' installs Claude Code hooks; 'mini-task create \"...\"' adds a task")
	})
}

// writeAgentsSection adds the mini-task section to AGENTS.md, or replaces the
// one a previous run wrote. Text outside the markers is left alone.
func writeAgentsSection(path string) error {
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	text := string(old)
	start := strings.Index(text, agentsStart)
	end := strings.Index(text, agentsEnd)
	switch {
	case start >= 0 && end > start:
		rest := strings.TrimPrefix(text[end+len(agentsEnd):], "\n")
		text = text[:start] + agentsSection + rest
	case strings.TrimSpace(text) == "":
		text = agentsSection
	default:
		text = strings.TrimRight(text, "\n") + "\n\n" + agentsSection
	}
	return os.WriteFile(path, []byte(text), 0o644)
}

func cmdSetup(args []string) error {
	o := newOpts("setup", "claude")
	pos, err := o.parse(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || pos[0] != "claude" {
		return o.fail("expected: claude")
	}
	root, err := worktreeRoot()
	if err != nil {
		return err
	}
	path := filepath.Join(root, ".claude", "settings.json")
	added, err := setupClaude(path)
	if err != nil {
		return err
	}
	out := map[string]any{"settings": path, "added": added}
	return o.emit(out, func() {
		if len(added) == 0 {
			fmt.Println("hooks already installed:", path)
			return
		}
		fmt.Println("updated", path)
		for _, a := range added {
			fmt.Println("  added hook:", a)
		}
	})
}

// setupClaude merges two hooks into a Claude Code settings file and returns
// the ones it added:
//
//	SessionStart: mini-task prime --hook        (workflow and memories enter the context)
//	PostToolUse:  mini-task heartbeat --quiet   (claims stay alive while the agent works)
//
// Other settings are kept. Hooks that are already present are not added twice.
func setupClaude(path string) ([]string, error) {
	cfg := map[string]any{}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	case len(strings.TrimSpace(string(data))) > 0:
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("%s is not valid JSON, leaving it untouched: %w", path, err)
		}
	}
	hooks, ok := cfg["hooks"].(map[string]any)
	if !ok {
		if cfg["hooks"] != nil {
			return nil, fmt.Errorf("%s: \"hooks\" is not an object, leaving the file untouched", path)
		}
		hooks = map[string]any{}
	}
	var added []string
	add := func(event, matcher, command string) {
		entries, _ := hooks[event].([]any)
		if hasHookCommand(entries, command) {
			return
		}
		entry := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command}}}
		if matcher != "" {
			entry["matcher"] = matcher
		}
		hooks[event] = append(entries, entry)
		added = append(added, event+": "+command)
	}
	// Settings written by mini-task 0.1.0 used a prime hook that fails in a
	// checkout without a database; upgrade it in place.
	if entries, _ := hooks["SessionStart"].([]any); replaceHookCommand(entries, "mini-task prime", primeHook) {
		added = append(added, "SessionStart: "+primeHook+" (replaces mini-task prime)")
	}
	add("SessionStart", "", primeHook)
	add("PostToolUse", "*", "mini-task heartbeat --quiet")
	if len(added) == 0 {
		return nil, nil
	}
	cfg["hooks"] = hooks
	buf, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	return added, os.WriteFile(path, append(buf, '\n'), 0o644)
}

const primeHook = "mini-task prime --hook"

// replaceHookCommand rewrites every hook whose command is exactly old.
func replaceHookCommand(entries []any, old, new string) bool {
	replaced := false
	for _, e := range entries {
		entry, _ := e.(map[string]any)
		inner, _ := entry["hooks"].([]any)
		for _, h := range inner {
			if hook, _ := h.(map[string]any); hook != nil && hook["command"] == old {
				hook["command"] = new
				replaced = true
			}
		}
	}
	return replaced
}

func hasHookCommand(entries []any, command string) bool {
	for _, e := range entries {
		entry, _ := e.(map[string]any)
		inner, _ := entry["hooks"].([]any)
		for _, h := range inner {
			hook, _ := h.(map[string]any)
			if c, _ := hook["command"].(string); c == command {
				return true
			}
		}
	}
	return false
}
