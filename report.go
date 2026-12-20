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

type reportSection struct {
	name  string
	items []string
}

func each[T any](xs []T, f func(T) string) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = f(x)
	}
	return out
}

// writeSections leaves out a section with nothing in it.
func writeSections(b *strings.Builder, heading, bullet string, sections []reportSection) {
	for _, sec := range sections {
		if len(sec.items) == 0 {
			continue
		}
		fmt.Fprintf(b, heading, sec.name)
		for _, it := range sec.items {
			b.WriteString(bullet + it + "\n")
		}
	}
}

func (r *Report) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: since %s\n", r.Repo, stamp(r.Since))
	writeSections(&b, "\n%s\n", "  ", []reportSection{
		{"Done", each(r.Done, func(is *Issue) string {
			if is.CloseReason == "" {
				return is.ID + "  " + is.Title
			}
			return is.ID + "  " + is.Title + " — " + oneLine(is.CloseReason)
		})},
		{"Decided", each(r.Decided, decisionLine)},
		{"In progress", each(r.InProgress, line)},
		{"Blocked", each(r.Blocked, line)},
	})
	return b.String()
}

// markdown leaves out ids, which mean nothing to whoever reads the report.
func (r *Report) markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "## %s\n\nSince %s.\n", r.Repo, stamp(r.Since))
	writeSections(&b, "\n### %s\n\n", "- ", []reportSection{
		{"Done", each(r.Done, func(is *Issue) string {
			if is.CloseReason == "" {
				return oneLine(is.Title)
			}
			return oneLine(is.Title) + ": " + oneLine(is.CloseReason)
		})},
		{"Decided", each(r.Decided, func(d *Decision) string {
			if d.Task == "" {
				return mdDecision(d)
			}
			return mdDecision(d) + " — on: " + oneLine(r.title(d.Task))
		})},
		{"In progress", each(r.InProgress, func(is *Issue) string {
			switch {
			case is.Assignee == "":
				return oneLine(is.Title)
			case is.StartedAt == nil:
				return fmt.Sprintf("%s (%s)", oneLine(is.Title), is.Assignee)
			}
			return fmt.Sprintf("%s (%s, for %s)", oneLine(is.Title), is.Assignee, span(time.Since(*is.StartedAt)))
		})},
		{"Blocked", each(r.Blocked, func(is *Issue) string {
			waits := each(is.BlockedBy, func(ref string) string { return oneLine(r.title(ref)) })
			return oneLine(is.Title) + " — waits for: " + strings.Join(waits, ", ")
		})},
	})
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
