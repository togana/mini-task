package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

func line(is *Issue) string {
	s := fmt.Sprintf("%-9s P%d  %-11s  %s", is.ID, is.Priority, is.Status, is.Title)
	if is.Status == statusInProgress && is.Assignee != "" {
		s += "  @" + is.Assignee
		if is.StartedAt != nil {
			s += " for " + span(time.Since(*is.StartedAt))
		}
	}
	if len(is.BlockedBy) > 0 && is.Status != statusClosed {
		s += "  (blocked by " + strings.Join(is.BlockedBy, ", ") + ")"
	}
	return s
}

func span(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

func stamp(t time.Time) string { return t.Local().Format(time.DateTime) }

func printList(issues []*Issue, empty string) {
	if len(issues) == 0 {
		fmt.Println(empty)
		return
	}
	for _, is := range issues {
		fmt.Println(line(is))
	}
}

func noteReclaimed(rs []Reclaimed) {
	for _, r := range rs {
		fmt.Fprintf(os.Stderr, "reclaimed %s from %q (lease expired %s)\n", r.ID, r.PreviousOwner, r.LeaseExpiredAt.Local().Format("15:04:05"))
	}
}

type refList struct {
	normalize func(string) (string, error)
	refs      []string
}

func (r *refList) String() string { return "" }
func (r *refList) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		ref, err := r.normalize(part)
		if err != nil {
			return err
		}
		r.refs = append(r.refs, ref)
	}
	return nil
}

func cmdCreate(args []string) error {
	o := newOpts("create", "<title>")
	var prio int
	var desc string
	needs := refList{normalize: normalizeRef}
	o.fs.IntVar(&prio, "p", 2, "priority, 0 (critical) to 4 (backlog)")
	o.fs.StringVar(&desc, "d", "", "description")
	o.fs.Var(&needs, "needs", "task this one must wait for (repeatable, or comma-separated)")
	pos, err := o.parse(args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return o.fail("a title is required")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	is, err := s.Create(strings.Join(pos, " "), desc, prio, needs.refs)
	if err != nil {
		return err
	}
	return o.emit(is, func() { fmt.Println("created", line(is)) })
}

func cmdShow(args []string) error {
	o := newOpts("show", "<id>")
	id, err := o.parseID(args)
	if err != nil {
		return err
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	d, err := s.Get(id)
	if err != nil {
		return err
	}
	return o.emit(d, func() {
		fmt.Println(line(d.Issue))
		if d.Description != "" {
			fmt.Println("\n" + d.Description)
		}
		fmt.Println("\ncreated:", stamp(d.CreatedAt))
		if d.StartedAt != nil {
			end := time.Now()
			if d.ClosedAt != nil {
				end = *d.ClosedAt
			}
			fmt.Printf("started: %s by %s (%s)\n", stamp(*d.StartedAt), d.Assignee, span(end.Sub(*d.StartedAt)))
		}
		if d.LeaseExpiresAt != nil {
			fmt.Println("lease:   until", stamp(*d.LeaseExpiresAt))
		}
		if d.ClosedAt != nil {
			fmt.Println("closed: ", stamp(*d.ClosedAt), d.CloseReason)
		}
		for _, r := range d.DependsOn {
			fmt.Printf("\nwaits for  %-9s %-11s %s", r.ID, r.Status, r.Title)
		}
		for _, r := range d.Blocks {
			fmt.Printf("\nblocks     %-9s %-11s %s", r.ID, r.Status, r.Title)
		}
		if len(d.DependsOn)+len(d.Blocks) > 0 {
			fmt.Println()
		}
	})
}

func cmdList(args []string) error {
	o := newOpts("list", "")
	var f ListFilter
	var mine bool
	o.fs.StringVar(&f.Status, "status", "", "only this status: open, in_progress or closed")
	o.fs.StringVar(&f.Assignee, "assignee", "", "only tasks held by this actor")
	o.fs.BoolVar(&mine, "mine", false, "only tasks held by you")
	o.fs.BoolVar(&f.All, "all", false, "include closed tasks")
	o.fs.StringVar(&f.Sort, "sort", "", "order by priority (default), created, started or closed; times oldest first")
	if _, err := o.parse(args); err != nil {
		return err
	}
	switch f.Status {
	case "", statusOpen, statusInProgress, statusClosed:
	default:
		return o.fail("unknown status %q", f.Status)
	}
	if mine {
		f.Assignee = o.who()
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	issues, err := s.List(f)
	if err != nil {
		return err
	}
	return o.emit(issues, func() { printList(issues, "No tasks.") })
}

func cmdUpdate(args []string) error {
	o := newOpts("update", "<id>")
	var title, desc string
	var prio int
	o.fs.StringVar(&title, "title", "", "new title")
	o.fs.StringVar(&desc, "d", "", "new description")
	o.fs.IntVar(&prio, "p", 0, "new priority, 0 (critical) to 4 (backlog)")
	id, err := o.parseID(args)
	if err != nil {
		return err
	}
	var c Changes
	set := map[string]bool{}
	o.fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["title"] {
		c.Title = &title
	}
	if set["d"] {
		c.Description = &desc
	}
	if set["p"] {
		c.Priority = &prio
	}
	if c.Title == nil && c.Description == nil && c.Priority == nil {
		return o.fail("nothing to change: pass --title, -d or -p")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	is, err := s.Update(id, c)
	if err != nil {
		return err
	}
	return o.emit(is, func() { fmt.Println("updated", line(is)) })
}

func cmdClose(args []string) error {
	o := newOpts("close", "<id>")
	var reason string
	var force bool
	o.fs.StringVar(&reason, "reason", "", "what was done, and why that way")
	o.fs.BoolVar(&force, "force", false, "close even if another actor holds the task")
	id, err := o.parseID(args)
	if err != nil {
		return err
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	is, unblocked, err := s.CloseIssue(id, o.who(), reason, force)
	if err != nil {
		return err
	}
	n, err := s.DecisionCount(is.ID)
	if err != nil {
		return err
	}
	out := struct {
		*Issue
		Unblocked []*Issue `json:"unblocked"`
		Decisions int      `json:"decisions"`
	}{is, unblocked, n}
	return o.emit(out, func() {
		fmt.Println("closed", line(is))
		for _, u := range unblocked {
			fmt.Println("now ready:", line(u))
		}
		if n == 0 {
			fmt.Println(noDecisionsHint(is.ID))
		}
	})
}

func noDecisionsHint(task string) string {
	return fmt.Sprintf(`No decisions were recorded on %s. If you chose between ways forward, record them: mini-task decide "..." --why "..." --task %s`, task, task)
}

func cmdReopen(args []string) error {
	o := newOpts("reopen", "<id>")
	id, err := o.parseID(args)
	if err != nil {
		return err
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	is, err := s.Reopen(id)
	if err != nil {
		return err
	}
	return o.emit(is, func() { fmt.Println("reopened", line(is)) })
}

func cmdDep(args []string) error {
	o := newOpts("dep", "add|rm <task> <blocker>")
	pos, err := o.parse(args)
	if err != nil {
		return err
	}
	if len(pos) != 3 || (pos[0] != "add" && pos[0] != "rm") {
		return o.fail("expected: add|rm <task> <blocker>")
	}
	task, err := normalizeRef(pos[1])
	if err != nil {
		return err
	}
	blocker, err := normalizeRef(pos[2])
	if err != nil {
		return err
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	if pos[0] == "add" {
		err = s.AddDep(task, blocker)
	} else {
		err = s.RemoveDep(task, blocker)
	}
	if err != nil {
		return err
	}
	out := map[string]string{"action": pos[0], "task": task, "blocker": blocker}
	return o.emit(out, func() {
		if pos[0] == "add" {
			fmt.Printf("%s now waits for %s\n", task, blocker)
		} else {
			fmt.Printf("%s no longer waits for %s\n", task, blocker)
		}
	})
}

func cmdReady(args []string) error {
	o := newOpts("ready", "")
	var claim bool
	var ttl time.Duration
	var limit int
	o.fs.BoolVar(&claim, "claim", false, "claim the first ready task instead of listing")
	o.fs.DurationVar(&ttl, "ttl", defaultTTL(), "lease length when claiming")
	o.fs.IntVar(&limit, "limit", 0, "list at most this many tasks (0 = all)")
	if _, err := o.parse(args); err != nil {
		return err
	}
	if ttl <= 0 {
		return o.fail("--ttl must be positive")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	if claim {
		is, reclaimed, err := s.ClaimNext(o.who(), ttl, defaultGrace())
		if err != nil {
			return err
		}
		noteReclaimed(reclaimed)
		// JSON: the claimed task, or null when nothing is ready.
		return o.emit(is, func() {
			if is == nil {
				fmt.Println("No ready tasks.")
				return
			}
			fmt.Println("claimed", line(is))
		})
	}
	issues, reclaimed, err := s.Ready(defaultGrace())
	if err != nil {
		return err
	}
	noteReclaimed(reclaimed)
	if limit > 0 && len(issues) > limit {
		issues = issues[:limit]
	}
	return o.emit(issues, func() { printList(issues, "No ready tasks.") })
}

func cmdClaim(args []string) error {
	o := newOpts("claim", "<id>")
	var ttl time.Duration
	o.fs.DurationVar(&ttl, "ttl", defaultTTL(), "lease length")
	id, err := o.parseID(args)
	if err != nil {
		return err
	}
	if ttl <= 0 {
		return o.fail("--ttl must be positive")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	is, err := s.Claim(id, o.who(), ttl)
	if err != nil {
		return err
	}
	return o.emit(is, func() { fmt.Println("claimed", line(is)) })
}

func cmdHeartbeat(args []string) error {
	o := newOpts("heartbeat", "[id]")
	var ttl time.Duration
	var quiet bool
	o.fs.DurationVar(&ttl, "ttl", 0, "new lease length (default: the length the claim was made with)")
	o.fs.BoolVar(&quiet, "quiet", false, "print nothing; without an id, also never fail (for hooks)")
	pos, err := o.parse(args)
	if err != nil {
		return err
	}
	var ref string
	switch len(pos) {
	case 0:
	case 1:
		if ref, err = normalizeRef(pos[0]); err != nil {
			return err
		}
	default:
		return o.fail("expected at most one task id")
	}
	if ttl < 0 {
		return o.fail("--ttl must be positive")
	}
	hookMode := quiet && ref == ""
	s, err := openStore()
	if err != nil {
		if hookMode {
			return nil
		}
		return err
	}
	defer s.Close()
	held, err := s.Heartbeat(o.who(), ref, ttl)
	if err != nil {
		if hookMode {
			return nil
		}
		return err
	}
	if quiet {
		return nil
	}
	return o.emit(held, func() {
		if len(held) == 0 {
			fmt.Println("You hold no tasks.")
			return
		}
		for _, is := range held {
			fmt.Printf("%s lease extended to %s\n", is.ID, is.LeaseExpiresAt.Local().Format("15:04:05"))
		}
	})
}

func cmdRelease(args []string) error {
	o := newOpts("release", "<id>")
	var force bool
	o.fs.BoolVar(&force, "force", false, "release even if another actor holds the task")
	id, err := o.parseID(args)
	if err != nil {
		return err
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	is, err := s.Release(id, o.who(), force)
	if err != nil {
		return err
	}
	return o.emit(is, func() { fmt.Println("released", line(is)) })
}

func cmdReclaim(args []string) error {
	o := newOpts("reclaim", "")
	var grace time.Duration
	o.fs.DurationVar(&grace, "older-than", defaultGrace(), "only leases that expired at least this long ago")
	if _, err := o.parse(args); err != nil {
		return err
	}
	if grace < 0 {
		return o.fail("--older-than must not be negative")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	reclaimed, err := s.Reclaim(grace)
	if err != nil {
		return err
	}
	return o.emit(reclaimed, func() {
		if len(reclaimed) == 0 {
			fmt.Println("Nothing to reclaim.")
			return
		}
		for _, r := range reclaimed {
			fmt.Printf("reclaimed %s from %q: %s\n", r.ID, r.PreviousOwner, r.Title)
		}
	})
}

func decisionLine(d *Decision) string {
	var b strings.Builder
	b.WriteString(d.ID)
	if d.Kind == kindRetraction {
		b.WriteString(" retracts " + strings.Join(d.Supersedes, ", "))
		if d.Why != "" {
			b.WriteString(" — " + d.Why)
		}
		return b.String()
	}
	if d.Key != "" {
		fmt.Fprintf(&b, " [%s]", d.Key)
	}
	b.WriteString(" " + d.Text)
	if d.Why != "" {
		b.WriteString(" — " + d.Why)
	}
	var notes []string
	if d.Task != "" {
		notes = append(notes, d.Task)
	}
	if d.Evidence != "" {
		notes = append(notes, d.Evidence)
	}
	if len(d.Supersedes) > 0 {
		notes = append(notes, "supersedes "+strings.Join(d.Supersedes, ", "))
	}
	if len(d.SupersededBy) > 0 {
		notes = append(notes, "superseded by "+strings.Join(d.SupersededBy, ", "))
	}
	if len(notes) > 0 {
		b.WriteString(" (" + strings.Join(notes, "; ") + ")")
	}
	return b.String()
}

func printDecided(d *Decision) {
	fmt.Println("decided", decisionLine(d))
	if len(d.Supersedes) > 0 {
		fmt.Println("no longer in effect:", strings.Join(d.Supersedes, ", "))
	}
}

func cmdDecide(args []string) error {
	o := newOpts("decide", "<what was decided>")
	var in DecisionInput
	var task string
	supersedes := refList{normalize: normalizeDecisionRef}
	o.fs.StringVar(&in.Why, "why", "", "why, and what was not chosen (required)")
	o.fs.StringVar(&task, "task", "", "the task this decision was made on")
	o.fs.StringVar(&in.Evidence, "evidence", "", "where it can be checked, such as \"PR #12\"")
	o.fs.StringVar(&in.Key, "key", "", "name for a standing decision; deciding the same key again supersedes it")
	o.fs.Var(&supersedes, "supersedes", "decision this one replaces (repeatable, or comma-separated)")
	pos, err := o.parse(args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return o.fail("say what was decided")
	}
	if strings.TrimSpace(in.Why) == "" {
		return o.fail("--why is required: a decision without its reason cannot be revisited")
	}
	if task != "" {
		if in.Task, err = normalizeRef(task); err != nil {
			return err
		}
	}
	in.Text, in.Supersedes, in.Actor = strings.Join(pos, " "), supersedes.refs, o.who()
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	d, err := s.Decide(in)
	if err != nil {
		return err
	}
	return o.emit(d, func() { printDecided(d) })
}

func cmdRemember(args []string) error {
	o := newOpts("remember", "<text>")
	var in DecisionInput
	o.fs.StringVar(&in.Key, "key", "", "name for this decision; remembering the same key again supersedes it")
	o.fs.StringVar(&in.Why, "why", "", "why")
	o.fs.StringVar(&in.Evidence, "evidence", "", "where it can be checked")
	pos, err := o.parse(args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return o.fail("text is required")
	}
	in.Text, in.Actor = strings.Join(pos, " "), o.who()
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	d, err := s.Decide(in)
	if err != nil {
		return err
	}
	return o.emit(d, func() { printDecided(d) })
}

func cmdForget(args []string) error {
	o := newOpts("forget", "<key|id>")
	var why string
	o.fs.StringVar(&why, "why", "", "why it no longer holds")
	pos, err := o.parse(args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return o.fail("expected one decision key or id")
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	d, err := s.Forget(pos[0], o.who(), why)
	if err != nil {
		return err
	}
	return o.emit(d, func() { fmt.Println("retracted", strings.Join(d.Supersedes, ", "), "with", d.ID) })
}

func cmdDecisions(args []string) error { return listDecisions("decisions", args) }

func cmdMemories(args []string) error { return listDecisions("memories", args) }

func listDecisions(name string, args []string) error {
	o := newOpts(name, "")
	var f DecisionFilter
	var task string
	o.fs.BoolVar(&f.All, "all", false, "also superseded decisions and retractions")
	o.fs.StringVar(&task, "task", "", "only decisions on this task")
	if _, err := o.parse(args); err != nil {
		return err
	}
	if task != "" {
		ref, err := normalizeRef(task)
		if err != nil {
			return err
		}
		f.Tasks = []string{ref}
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	ds, err := s.Decisions(f)
	if err != nil {
		return err
	}
	return o.emit(ds, func() {
		if len(ds) == 0 {
			fmt.Println("No decisions.")
			return
		}
		for _, d := range ds {
			fmt.Println(decisionLine(d))
		}
	})
}

func parseSince(v string, now time.Time) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	if n, ok := strings.CutSuffix(v, "d"); ok {
		if days, err := strconv.Atoi(n); err == nil && days >= 0 {
			return now.AddDate(0, 0, -days), nil
		}
	}
	if d, err := time.ParseDuration(v); err == nil && d >= 0 {
		return now.Add(-d), nil
	}
	if t, err := time.ParseInLocation(time.DateOnly, v, time.Local); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("--since %q: expected a span such as 7d or 12h, or a date such as 2026-12-01", v)
}

func logLine(e LogEntry) string {
	rest := e.ID + "  " + e.Title
	switch {
	case e.Decision != nil:
		rest = decisionLine(e.Decision)
	case e.Event == "closed" && e.Reason != "":
		rest += " — " + e.Reason
	}
	return fmt.Sprintf("%s  %-9s  %s", stamp(e.At), e.Event, rest)
}

func cmdLog(args []string) error {
	o := newOpts("log", "")
	var since string
	tasks := refList{normalize: normalizeRef}
	var markdown bool
	o.fs.StringVar(&since, "since", "", "only what happened in this span (7d, 12h) or since this date (2026-12-01)")
	o.fs.Var(&tasks, "task", "only this task and the decisions made on it (repeatable, or comma-separated)")
	o.fs.BoolVar(&markdown, "markdown", false, "for a pull request: each --task with how it was closed and the decisions in effect")
	if _, err := o.parse(args); err != nil {
		return err
	}
	if markdown && len(tasks.refs) == 0 {
		return o.fail("--markdown needs at least one --task")
	}
	if markdown && since != "" {
		return o.fail("--markdown shows whole tasks; leave out --since")
	}
	from, err := parseSince(since, time.Now())
	if err != nil {
		return o.fail("%v", err)
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	if markdown {
		md, err := taskMarkdown(s, tasks.refs)
		if err != nil {
			return err
		}
		fmt.Print(md)
		return nil
	}
	entries, err := s.Log(from, tasks.refs)
	if err != nil {
		return err
	}
	return o.emit(entries, func() {
		if len(entries) == 0 {
			fmt.Println("Nothing happened in that span.")
			return
		}
		for _, e := range entries {
			fmt.Println(logLine(e))
		}
	})
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func mdDecision(d *Decision) string {
	s := oneLine(d.Text)
	if d.Why != "" {
		s += " — " + oneLine(d.Why)
	}
	if d.Evidence != "" && !fromMemory(d.Evidence) {
		s += " (" + oneLine(d.Evidence) + ")"
	}
	return s
}

func taskMarkdown(s *Store, refs []string) (string, error) {
	var b strings.Builder
	for i, ref := range refs {
		d, err := s.Get(ref)
		if err != nil {
			return "", err
		}
		ds, err := s.Decisions(DecisionFilter{Tasks: []string{ref}})
		if err != nil {
			return "", err
		}
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "### %s\n\n", oneLine(d.Title))
		switch {
		case d.Status != statusClosed:
			fmt.Fprintf(&b, "**Status:** %s, not closed yet\n", strings.ReplaceAll(d.Status, "_", " "))
		case d.CloseReason != "":
			fmt.Fprintf(&b, "**What was done:** %s\n", strings.TrimSpace(d.CloseReason))
		default:
			b.WriteString("**What was done:** (closed without a reason)\n")
		}
		if len(ds) > 0 {
			b.WriteString("\n**Decisions:**\n\n")
			for _, x := range ds {
				b.WriteString("- " + mdDecision(x) + "\n")
			}
		}
	}
	return b.String(), nil
}

const workflow = `# mini-task

This project tracks work with mini-task, shared by every agent working on it in parallel.
You are %q.

## When the user asks you to do something

Record the request in mini-task before you start, even when the user does not mention it:

1. Split it into tasks: mini-task create "title" [-p 0-4] [-d "details"] [--needs <id>]
   Use --needs when a task must wait for another. Something done in one step is one task.
2. Take your tasks in order: mini-task claim <id>
   A task waiting for another of yours can be claimed once you close that one.
   If another agent already holds one, leave it to them.
3. Each time you choose between ways forward, record it then, not at the end:
   mini-task decide "what you chose" --why "why, and what you did not choose" --task <id>
4. When a task is done: mini-task close <id> --reason "what was done, and why that way"
5. When you open a pull request, paste into its description what
   mini-task log --task <id> --markdown   prints for its tasks (repeat --task for each).
   Do not write task ids in commit messages: they mean nothing outside mini-task.
6. At the end, tell the user what you closed and what is still open.

Only for a quick question or a change too small to track, skip this and just answer.

## When asked to work through queued tasks

1. mini-task ready --claim --json       take the next unblocked task ("null" = none left: stop)
2. Do the work for that task only, recording each choice with mini-task decide --task <id>.
3. mini-task close <id> --reason "..."  what was done and why; this may unblock other tasks
4. Go back to 1.

## The decision log

mini-task keeps the decisions made on this project: one line each, with its reason and time.
Lines are never rewritten or deleted; a later decision supersedes an earlier one.

- A choice made on a task: mini-task decide "..." --why "..." --task <id> [--evidence "PR #12"]
- A decision for the whole project has no --task. Give it a --key if it may change:
  deciding with the same --key again supersedes the one in effect.
- Changed your mind: mini-task decide "..." --why "..." --supersedes <md-id>
  No longer holds: mini-task forget <key|md-id>
- Below are the decisions in effect for the project and for your claimed tasks.
  Decisions on closed tasks: mini-task log [--since 7d] [--task <id>]

## Rules

- Work only on tasks you claimed. Other agents work in parallel on the others.
- Your harness's own todo or plan list is fine for progress within a turn. mini-task is the
  record that outlives the session and that other agents see. Do not keep task lists in markdown files.
- If "mini-task heartbeat <id>" fails, the task was taken back from you: stop working on it.
- Cannot finish? "mini-task release <id>" gives it back for someone else.
- Found extra work? mini-task create "title" [-p 0-4] [-d "details"] [--needs <id>]
  and "mini-task dep add <task> <blocker>" when one must wait for another.
- Look around: mini-task list, mini-task show <id>, mini-task decisions. Add --json to any command.
`

func cmdPrime(args []string) error {
	o := newOpts("prime", "")
	var hook bool
	o.fs.BoolVar(&hook, "hook", false, "for a session-start hook: sync quietly first; without a database, print a hint and succeed")
	if _, err := o.parse(args); err != nil {
		return err
	}
	// Claude Code runs the hooks of one event in parallel, so a sync hook of
	// its own could finish after prime has printed.
	var syncErr error
	if dir, err := os.Getwd(); hook && err == nil {
		syncErr = quietSync(dir)
	}
	s, err := openStore()
	if err != nil {
		// A clone of a project that uses mini-task gets the hook with the
		// committed settings, but not the database, which is never committed.
		switch {
		case hook && errors.Is(err, errNoDatabase):
			fmt.Println("This project uses mini-task, but this checkout has no task database yet. Run 'mini-task init' to create one.")
			return nil
		case hook:
			fmt.Printf("This project uses mini-task, but its task database cannot be opened: %v\n", err)
			return nil
		}
		return err
	}
	defer s.Close()
	actor := o.who()
	mine, err := s.List(ListFilter{Status: statusInProgress, Assignee: actor, Leased: true})
	if err != nil {
		return err
	}
	tasks := []string{""}
	for _, is := range mine {
		tasks = append(tasks, is.ID)
	}
	ds, err := s.Decisions(DecisionFilter{Tasks: tasks})
	if err != nil {
		return err
	}
	st, err := s.Stats()
	if err != nil {
		return err
	}
	// Only a notice: a state that cannot be read is no reason to fail the hook.
	sync, _ := s.SyncState()
	alert := syncAlert(sync, s.now())
	var syncOut any
	if sync != nil {
		syncOut = struct {
			*SyncState
			Alert string `json:"alert,omitempty"`
		}{sync, alert}
	}
	out := struct {
		Actor      string      `json:"actor"`
		InProgress []*Issue    `json:"in_progress"`
		Decisions  []*Decision `json:"decisions"`
		Stats      Stats       `json:"stats"`
		Sync       any         `json:"sync"`
	}{actor, mine, ds, st, syncOut}
	return o.emit(out, func() {
		switch {
		case errors.Is(syncErr, errLegacyRefClash):
			fmt.Printf("mini-task sync has stopped: %v. Run 'mini-task sync' for details.\n\n", syncErr)
		case alert != "":
			fmt.Println(alert)
			fmt.Println()
		}
		fmt.Printf(workflow, actor)
		fmt.Println("\n## Your claimed tasks")
		fmt.Println()
		printList(mine, "None. Claim one with: mini-task ready --claim --json")
		var project, onTasks []*Decision
		for _, d := range ds {
			if d.Task == "" {
				project = append(project, d)
			} else {
				onTasks = append(onTasks, d)
			}
		}
		fmt.Println("\n## Decisions in effect")
		fmt.Println()
		if len(project) == 0 {
			fmt.Println("None yet.")
		}
		for _, d := range project {
			fmt.Println("- " + decisionLine(d))
		}
		if len(onTasks) > 0 {
			fmt.Println("\nOn your claimed tasks:")
			fmt.Println()
			for _, d := range onTasks {
				fmt.Println("- " + decisionLine(d))
			}
		}
		fmt.Printf("\n## Status\n\n%d ready, %d blocked, %d in progress, %d closed\n", st.Ready, st.Blocked, st.InProgress, st.Closed)
	})
}

func cmdWhere(args []string) error {
	o := newOpts("where", "")
	if _, err := o.parse(args); err != nil {
		return err
	}
	path, err := dbPath()
	if err != nil {
		return err
	}
	_, statErr := os.Stat(path)
	out := map[string]any{"database": path, "initialized": statErr == nil, "actor": o.who()}
	return o.emit(out, func() {
		fmt.Println("database:", path)
		if statErr != nil {
			fmt.Println("          (not created yet: run 'mini-task init')")
		}
		fmt.Println("actor:   ", o.who())
	})
}

func cmdSync(args []string) error {
	o := newOpts("sync", "")
	var quiet bool
	o.fs.BoolVar(&quiet, "quiet", false, "for hooks: do nothing until the sync branch exists, print nothing, never fail")
	if _, err := o.parse(args); err != nil {
		return err
	}
	dir, err := os.Getwd()
	if quiet {
		if err == nil {
			quietSync(dir)
		}
		return nil
	}
	if err != nil {
		return err
	}
	s, err := openStore()
	if err != nil {
		return err
	}
	defer s.Close()
	res, err := syncRepo(context.Background(), s, dir)
	if syncStarted(dir) {
		s.RecordSync(err)
	}
	if err != nil {
		return err
	}
	return o.emit(res, func() {
		for _, w := range res.Warnings {
			fmt.Fprintln(os.Stderr, "warning:", w)
		}
		pushed := "origin/mini-task-sync is up to date"
		if res.Pushed {
			pushed = "pushed " + res.Commit[:7] + " to origin/mini-task-sync"
		}
		fmt.Printf("imported %d tasks, %d decisions; %s\n", res.Tasks, res.Decisions, pushed)
	})
}
