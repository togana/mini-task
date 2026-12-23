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

- Run ` + "`mini-task prime`" + ` at the start of a session for the workflow and the decisions in effect.
- When asked to do something, split it into tasks with ` + "`mini-task create`" + ` first, then ` + "`mini-task claim <id>`" + ` and ` + "`mini-task close <id> --reason \"...\"`" + ` each one.
- To work through queued tasks, repeat ` + "`mini-task ready --claim --json`" + ` until it returns null.
- Each time you choose between ways forward, record it then: ` + "`mini-task decide \"...\" --why \"...\" --task <id>`" + `. Leave out ` + "`--task`" + ` for a decision on the whole project, and give it a ` + "`--key`" + ` if a later decision may replace it.
- Close a task with a reason that says what was done and why that way. ` + "`mini-task log`" + ` shows tasks and decisions as one timeline.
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
	var scope string
	o.fs.StringVar(&scope, "scope", "project", "where the hooks go: project (.claude/settings.json, to commit) or local (.claude/settings.local.json of the main checkout, for you alone)")
	pos, err := o.parse(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || pos[0] != "claude" {
		return o.fail("expected: claude")
	}
	if scope != "project" && scope != "local" {
		return o.fail("--scope must be project or local, not %q", scope)
	}
	path, err := claudeSettings(scope)
	if err != nil {
		return err
	}
	if scope == "local" {
		if err := ignoreLocalSettings(filepath.Dir(filepath.Dir(path))); err != nil {
			return err
		}
	}
	added, removed, err := setupClaude(path)
	if err != nil {
		return err
	}
	out := map[string]any{"settings": path, "added": added, "removed": removed}
	return o.emit(out, func() {
		if len(added) == 0 && len(removed) == 0 {
			fmt.Println("hooks already installed:", path)
			return
		}
		fmt.Println("updated", path)
		for _, a := range added {
			fmt.Println("  added hook:", a)
		}
		for _, r := range removed {
			fmt.Println("  removed hook:", r)
		}
	})
}

// claudeSettings is the settings file for a scope. Claude Code reads the local
// settings of the main checkout in every worktree, so local goes there: in a
// worktree the file would reach no other one, and go away with it.
func claudeSettings(scope string) (string, error) {
	if scope == "local" {
		root, err := mainRoot()
		return filepath.Join(root, localSettings), err
	}
	root, err := worktreeRoot()
	return filepath.Join(root, ".claude", "settings.json"), err
}

var localSettings = filepath.Join(".claude", "settings.local.json")

// ignoreLocalSettings keeps the local settings out of git without a change to
// commit. Claude Code does this only for a file it created itself.
func ignoreLocalSettings(root string) error {
	exclude, ok := gitOutput("-C", root, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
	if !ok {
		return nil // not a git repository
	}
	if _, ignored := gitOutput("-C", root, "check-ignore", "--no-index", localSettings); ignored {
		return nil
	}
	old, err := os.ReadFile(exclude)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	text := string(old)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if err := os.MkdirAll(filepath.Dir(exclude), 0o755); err != nil {
		return err
	}
	return os.WriteFile(exclude, []byte(text+"**/.claude/settings.local.json\n"), 0o644)
}

func setupClaude(path string) (added, removed []string, err error) {
	cfg := map[string]any{}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, nil, err
	case len(strings.TrimSpace(string(data))) > 0:
		if err := json.Unmarshal(data, &cfg); err != nil {
			return nil, nil, fmt.Errorf("%s is not valid JSON, leaving it untouched: %w", path, err)
		}
	}
	hooks, ok := cfg["hooks"].(map[string]any)
	if !ok {
		if cfg["hooks"] != nil {
			return nil, nil, fmt.Errorf("%s: \"hooks\" is not an object, leaving the file untouched", path)
		}
		hooks = map[string]any{}
	}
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
	add("SessionStart", "", primeHook)
	add("PostToolUse", "*", "mini-task heartbeat --quiet")
	if removeHookCommand(hooks, "Stop", oldSyncHook) {
		removed = append(removed, "Stop: "+oldSyncHook)
	}
	if len(added) == 0 && len(removed) == 0 {
		return nil, nil, nil
	}
	cfg["hooks"] = hooks
	buf, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, nil, err
	}
	return added, removed, os.WriteFile(path, append(buf, '\n'), 0o644)
}

const primeHook = "mini-task prime --hook"

// oldSyncHook is the Stop hook that setup wrote while mini-task had sync.
// setup takes it out again, and nothing else, so hooks someone added stay.
const oldSyncHook = "mini-task sync --quiet || true"

// removeHookCommand takes every hook running command out of event, then the
// entries and the event that this leaves empty, and says whether it found one.
func removeHookCommand(hooks map[string]any, event, command string) bool {
	entries, ok := hooks[event].([]any)
	if !ok {
		return false
	}
	found := false
	var keep []any
	for _, e := range entries {
		entry, isEntry := e.(map[string]any)
		inner, isList := entry["hooks"].([]any)
		if !isEntry || !isList {
			keep = append(keep, e)
			continue
		}
		var rest []any
		for _, h := range inner {
			if hook, _ := h.(map[string]any); hook["command"] == command {
				found = true
				continue
			}
			rest = append(rest, h)
		}
		switch {
		case len(rest) == len(inner):
			keep = append(keep, e)
		case len(rest) > 0:
			entry["hooks"] = rest
			keep = append(keep, entry)
		}
	}
	switch {
	case !found:
	case len(keep) == 0:
		delete(hooks, event)
	default:
		hooks[event] = keep
	}
	return found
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
