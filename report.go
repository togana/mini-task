package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Report is what a daily report needs, laid out without summarizing: anyone
// who wants prose can hand it to a model themselves.
type Report struct {
	Repo       string      `json:"repo"`
	Since      time.Time   `json:"since"`
	Done       []*Issue    `json:"done"`
	Decided    []*Decision `json:"decided"`
	InProgress []*Issue    `json:"in_progress"`
	Blocked    []*Issue    `json:"blocked"`
	titles     map[string]string
}

func (r *Report) empty() bool {
	return len(r.Done)+len(r.Decided)+len(r.InProgress)+len(r.Blocked) == 0
}

func (s *Store) Report(since time.Time) (*Report, error) {
	all, err := s.List(ListFilter{All: true, Sort: "closed"})
	if err != nil {
		return nil, err
	}
	r := &Report{Since: since, Done: []*Issue{}, InProgress: []*Issue{}, Blocked: []*Issue{}, titles: map[string]string{}}
	for _, is := range all {
		r.titles[is.ID] = is.Title
		switch {
		case is.Status == statusClosed:
			if !is.ClosedAt.Before(since) {
				r.Done = append(r.Done, is)
			}
		case is.Status == statusInProgress:
			r.InProgress = append(r.InProgress, is)
		case len(is.BlockedBy) > 0:
			r.Blocked = append(r.Blocked, is)
		}
	}
	r.Decided, err = queryDecisions(s.db, "created_at >= ? AND "+liveDecision, since.Unix())
	return r, err
}

// repoName names the repository, not the worktree, so that reports from
// several repositories can be told apart once joined.
func repoName() string {
	if common, ok := gitOutput("rev-parse", "--path-format=absolute", "--git-common-dir"); ok && filepath.Base(common) == ".git" {
		return filepath.Base(filepath.Dir(common))
	}
	if root, err := worktreeRoot(); err == nil {
		return filepath.Base(root)
	}
	return "mini-task"
}

func (r *Report) title(ref string) string {
	if t, ok := r.titles[ref]; ok {
		return t
	}
	return ref
}

func (r *Report) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: since %s\n", r.Repo, stamp(r.Since))
	section := func(name string, lines []string) {
		if len(lines) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n%s\n", name)
		for _, l := range lines {
			b.WriteString("  " + l + "\n")
		}
	}
	var lines []string
	for _, is := range r.Done {
		l := is.ID + "  " + is.Title
		if is.CloseReason != "" {
			l += " — " + oneLine(is.CloseReason)
		}
		lines = append(lines, l)
	}
	section("Done", lines)
	lines = nil
	for _, d := range r.Decided {
		lines = append(lines, decisionLine(d))
	}
	section("Decided", lines)
	lines = nil
	for _, is := range r.InProgress {
		lines = append(lines, line(is))
	}
	section("In progress", lines)
	lines = nil
	for _, is := range r.Blocked {
		lines = append(lines, line(is))
	}
	section("Blocked", lines)
	return b.String()
}

// markdown leaves out ids, which mean nothing to whoever reads the report.
func (r *Report) markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "## %s\n\nSince %s.\n", r.Repo, stamp(r.Since))
	section := func(name string, items []string) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n### %s\n\n", name)
		for _, it := range items {
			b.WriteString("- " + it + "\n")
		}
	}
	var items []string
	for _, is := range r.Done {
		it := oneLine(is.Title)
		if is.CloseReason != "" {
			it += ": " + oneLine(is.CloseReason)
		}
		items = append(items, it)
	}
	section("Done", items)
	items = nil
	for _, d := range r.Decided {
		it := strings.TrimPrefix(strings.TrimSuffix(mdDecision(d), "\n"), "- ")
		if d.Task != "" {
			it += " — on: " + oneLine(r.title(d.Task))
		}
		items = append(items, it)
	}
	section("Decided", items)
	items = nil
	for _, is := range r.InProgress {
		it := oneLine(is.Title)
		if is.Assignee != "" {
			it += " (" + is.Assignee
			if is.StartedAt != nil {
				it += ", for " + span(time.Since(*is.StartedAt))
			}
			it += ")"
		}
		items = append(items, it)
	}
	section("In progress", items)
	items = nil
	for _, is := range r.Blocked {
		var waits []string
		for _, ref := range is.BlockedBy {
			waits = append(waits, oneLine(r.title(ref)))
		}
		items = append(items, oneLine(is.Title)+" — waits for: "+strings.Join(waits, ", "))
	}
	section("Blocked", items)
	return b.String()
}

func cmdReport(args []string) error {
	o := newOpts("report", "")
	var since string
	var markdown bool
	o.fs.StringVar(&since, "since", "1d", "what was done and decided in this span (1d, 12h) or since this date")
	o.fs.BoolVar(&markdown, "markdown", false, "print Markdown, headed by the repository name")
	if _, err := o.parse(args); err != nil {
		return err
	}
	from, err := parseSince(since, time.Now())
	if err != nil {
		return o.fail("%v", err)
	}
	s, err := openStore()
	// Run over many repositories in a loop, most of which may not use mini-task.
	if errors.Is(err, errNoDatabase) {
		return nil
	}
	if err != nil {
		return err
	}
	defer s.Close()
	r, err := s.Report(from)
	if err != nil {
		return err
	}
	r.Repo = repoName()
	if !o.json && r.empty() {
		return nil
	}
	return o.emit(r, func() {
		if markdown {
			fmt.Fprint(os.Stdout, r.markdown())
		} else {
			fmt.Fprint(os.Stdout, r.text())
		}
	})
}
