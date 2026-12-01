package store

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

// linkJira gives a project a Jira issue, creating the issue if it is new.
func linkJira(t *testing.T, st *Store, title string, keys ...string) *Project {
	t.Helper()
	ctx := context.Background()

	p := insertProject(t, st, title)

	tx, err := st.Begin(ctx, ActorHuman)
	if err != nil {
		t.Fatalf("Begin() returned error: %v", err)
	}
	defer tx.Rollback()

	for _, key := range keys {
		if err := tx.LinkProjectIssue(ctx, p.ID, TrackerJira, key); err != nil {
			t.Fatalf("LinkProjectIssue() returned error: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit() returned error: %v", err)
	}
	return p
}

// observeJira fills in the tracker, since every observation in this file is a
// Jira one and repeating it would bury what each case is actually about.
func observeJira(t *testing.T, st *Store, observations ...TrackerObservation) *TrackerResult {
	t.Helper()

	for i := range observations {
		if observations[i].Tracker == "" {
			observations[i].Tracker = TrackerJira
		}
	}
	result, err := st.ObserveTrackerIssues(context.Background(), ActorJiraManual, observations)
	if err != nil {
		t.Fatalf("ObserveTrackerIssues() returned error: %v", err)
	}
	return result
}

// loadIssue takes the tracker's own key, and composes the id.
func loadIssue(t *testing.T, st *Store, key string) *TrackerIssue {
	t.Helper()
	ctx := context.Background()

	tx, err := st.Begin(ctx, ActorHuman)
	if err != nil {
		t.Fatalf("Begin() returned error: %v", err)
	}
	defer tx.Rollback()

	issue, err := tx.LoadTrackerIssue(ctx, IssueID(TrackerJira, key))
	if err != nil {
		t.Fatalf("LoadTrackerIssue(%s) returned error: %v", key, err)
	}
	return issue
}

func TestObserveTrackerIssues(t *testing.T) {
	st := newStore(t)
	linkJira(t, st, "Split the nodepool", "CDSS-1744")

	observeJira(t, st, TrackerObservation{
		Key:      "CDSS-1744",
		Status:   sql.NullString{String: "In Progress", Valid: true},
		Assignee: sql.NullString{String: "scott", Valid: true},
	})

	issue := loadIssue(t, st, "CDSS-1744")
	if issue.Status.String != "In Progress" || issue.Assignee.String != "scott" {
		t.Errorf("issue = %+v, want the observation applied", issue)
	}
	if !issue.SyncedAt.Valid {
		t.Error("synced_at was not stamped")
	}
}

// TestAProjectMayTrackSeveralIssues is why this is an entity at all: one piece
// of work maps to "allow scaling up" and "allow scaling down", and the column
// this replaced could hold one of them.
func TestAProjectMayTrackSeveralIssues(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	p := linkJira(t, st, "Walker resizing", "CDSS-1392", "CDSS-1393")

	tx, err := st.Begin(ctx, ActorHuman)
	if err != nil {
		t.Fatalf("Begin() returned error: %v", err)
	}
	defer tx.Rollback()

	keys, err := tx.IssueIDsForProject(ctx, p.ID)
	if err != nil {
		t.Fatalf("IssueIDsForProject() returned error: %v", err)
	}
	if !equalStrings(keys, []string{"jira:CDSS-1392", "jira:CDSS-1393"}) {
		t.Errorf("IssueIDsForProject() = %v, want both issues", keys)
	}
}

// TestUnreportedFieldsAreLeftAlone: absence is not a fact.
func TestUnreportedFieldsAreLeftAlone(t *testing.T) {
	st := newStore(t)
	linkJira(t, st, "Split the nodepool", "CDSS-1744")

	observeJira(t, st, TrackerObservation{
		Key:       "CDSS-1744",
		Iteration: sql.NullString{String: "Sprint 42", Valid: true},
	})
	observeJira(t, st, TrackerObservation{
		Key:    "CDSS-1744",
		Status: sql.NullString{String: "Done", Valid: true},
	})

	issue := loadIssue(t, st, "CDSS-1744")
	if issue.Iteration.String != "Sprint 42" {
		t.Errorf("sprint = %q, want it left alone by an observation that did not mention it",
			issue.Iteration.String)
	}
}

// TestAnEmptyValueIsAFact: unassigning an issue is something Jira said.
func TestAnEmptyValueIsAFact(t *testing.T) {
	st := newStore(t)
	linkJira(t, st, "Split the nodepool", "CDSS-1744")

	observeJira(t, st, TrackerObservation{
		Key:      "CDSS-1744",
		Assignee: sql.NullString{String: "scott", Valid: true},
	})
	observeJira(t, st, TrackerObservation{
		Key:      "CDSS-1744",
		Assignee: sql.NullString{String: "", Valid: true},
	})

	if got := loadIssue(t, st, "CDSS-1744").Assignee.String; got != "" {
		t.Errorf("assignee = %q, want it cleared by an explicit empty value", got)
	}
}

// TestAStatedTimeIsRecordedWhateverElseChanged: an import saying an issue was
// read on Tuesday is asserting when somebody looked, which is a fact about the
// reading rather than a report that nothing has happened since.
func TestAStatedTimeIsRecordedWhateverElseChanged(t *testing.T) {
	st := newStore(t)
	linkJira(t, st, "Split the nodepool", "CDSS-1744")

	observeJira(t, st, TrackerObservation{
		Key:    "CDSS-1744",
		Status: sql.NullString{String: "To Do", Valid: true},
	})
	first := loadIssue(t, st, "CDSS-1744").SyncedAt.String

	observeJira(t, st, TrackerObservation{
		Key:      "CDSS-1744",
		Status:   sql.NullString{String: "To Do", Valid: true},
		SyncedAt: "2027-01-01T00:00:00.000Z",
	})

	if got := loadIssue(t, st, "CDSS-1744").SyncedAt.String; got == first {
		t.Error("synced_at did not move when nothing else changed")
	}
}

// TestAReadingThatFoundNothingIsNotWritten: a poll every fifteen seconds would
// otherwise write a row and log an event per issue per cycle, and bury every
// real transition under a heartbeat.
func TestAReadingThatFoundNothingIsNotWritten(t *testing.T) {
	st := newStore(t)
	linkJira(t, st, "Split the nodepool", "CDSS-1744")

	observeJira(t, st, TrackerObservation{
		Key:    "CDSS-1744",
		Status: sql.NullString{String: "To Do", Valid: true},
	})
	before := loadIssue(t, st, "CDSS-1744")
	quiet := countEvents(t, st)

	result := observeJira(t, st, TrackerObservation{
		Key:    "CDSS-1744",
		Status: sql.NullString{String: "To Do", Valid: true},
	})
	if changes := result.Applied[0].Changes; len(changes) != 0 {
		t.Errorf("a reading that found nothing reported %v", changes)
	}
	if got := loadIssue(t, st, "CDSS-1744").SyncedAt.String; got != before.SyncedAt.String {
		t.Errorf("synced_at = %q, want it left at %q", got, before.SyncedAt.String)
	}
	if got := countEvents(t, st); got != quiet {
		t.Errorf("logged %d events, want none", got-quiet)
	}

	// It still moves when the reading found something.
	observeJira(t, st, TrackerObservation{
		Key:    "CDSS-1744",
		Status: sql.NullString{String: "In Progress", Valid: true},
	})
	if got := loadIssue(t, st, "CDSS-1744").SyncedAt.String; got == before.SyncedAt.String {
		t.Error("synced_at did not move when the status did")
	}
}

func countEvents(t *testing.T, st *Store) int {
	t.Helper()

	events, err := st.Events(context.Background(), EventQuery{})
	if err != nil {
		t.Fatalf("Events() returned error: %v", err)
	}
	return len(events)
}

// TestAnIssueNothingTracksIsStillRecorded: an issue is a record in its own
// right, so an observation about one nobody has claimed is stored rather than
// discarded. It was reported as unmatched and dropped before.
func TestAnIssueNothingTracksIsStillRecorded(t *testing.T) {
	st := newStore(t)

	result := observeJira(t, st, TrackerObservation{
		Key:    "CDSS-9999",
		Status: sql.NullString{String: "To Do", Valid: true},
	})

	if len(result.Applied) != 1 || !result.Applied[0].Created {
		t.Fatalf("Applied = %+v, want one newly created issue", result.Applied)
	}
	if len(result.Applied[0].Projects) != 0 {
		t.Errorf("Projects = %v, want none", result.Applied[0].Projects)
	}
	if got := loadIssue(t, st, "CDSS-9999").Status.String; got != "To Do" {
		t.Errorf("status = %q, want it stored even with nothing tracking it", got)
	}
}

// TestObserveTrackerIssuesReportsEveryProjectSharingAKey: two projects watching one
// epic is reasonable, and both should be named.
func TestObserveTrackerIssuesReportsEveryProjectSharingAKey(t *testing.T) {
	st := newStore(t)
	first := linkJira(t, st, "one half", "CDSS-1744")
	second := linkJira(t, st, "the other half", "CDSS-1744")

	result := observeJira(t, st, TrackerObservation{
		Key:    "CDSS-1744",
		Status: sql.NullString{String: "In Progress", Valid: true},
	})

	if len(result.Applied) != 1 {
		t.Fatalf("Applied = %+v, want one issue", result.Applied)
	}
	if !equalStrings(result.Applied[0].Projects, []string{first.ID, second.ID}) {
		t.Errorf("Projects = %v, want both %s and %s",
			result.Applied[0].Projects, first.ID, second.ID)
	}
}

// TestUnlinkKeepsTheIssue: what Jira said is not invalidated by nobody
// tracking it any more.
func TestUnlinkKeepsTheIssue(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	p := linkJira(t, st, "Split the nodepool", "CDSS-1744")

	tx, err := st.Begin(ctx, ActorHuman)
	if err != nil {
		t.Fatalf("Begin() returned error: %v", err)
	}
	if err := tx.UnlinkProjectIssue(ctx, p.ID, TrackerJira, "CDSS-1744"); err != nil {
		t.Fatalf("UnlinkProjectIssue() returned error: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit() returned error: %v", err)
	}

	if loadIssue(t, st, "CDSS-1744") == nil {
		t.Error("the issue went away with the link")
	}
}

// TestHumansMayNotObserveTrackerIssues: the whole reason for a separate actor is that
// observed columns are not a person's to write.
func TestHumansMayNotObserveTrackerIssues(t *testing.T) {
	st := newStore(t)
	linkJira(t, st, "Split the nodepool", "CDSS-1744")

	_, err := st.ObserveTrackerIssues(context.Background(), ActorHuman, []TrackerObservation{{
		Key:    "CDSS-1744",
		Status: sql.NullString{String: "Done", Valid: true},
	}})
	if err == nil {
		t.Fatal("ObserveTrackerIssues() as a human was accepted")
	}
	if !strings.Contains(err.Error(), "observed") {
		t.Errorf("error = %v, want it to say the fields are observed", err)
	}
}

// TestTrackerObservationsAreLoggedAsManual: the log must not claim Jira said
// something that was typed in by hand.
func TestTrackerObservationsAreLoggedAsManual(t *testing.T) {
	st := newStore(t)
	linkJira(t, st, "Split the nodepool", "CDSS-1744")

	observeJira(t, st, TrackerObservation{
		Key:    "CDSS-1744",
		Status: sql.NullString{String: "Done", Valid: true},
	})

	logged := events(t, st)
	var found bool
	for _, e := range logged {
		if e.SubjectID == IssueID(TrackerJira, "CDSS-1744") && e.Field == "status" {
			found = true
			if e.Actor != string(ActorJiraManual) {
				t.Errorf("actor = %q, want %q", e.Actor, ActorJiraManual)
			}
		}
	}
	if !found {
		t.Error("no status event was written against the issue")
	}
}

// TestIssueKeysAreScopedToTheirTracker: a sync asks about the issues of one
// tracker, and a Jira key means nothing to GitHub.
func TestIssueKeysAreScopedToTheirTracker(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)

	p := insertProject(t, st, "the work")
	tx, err := st.Begin(ctx, ActorHuman)
	if err != nil {
		t.Fatalf("Begin() returned error: %v", err)
	}
	for _, link := range []struct{ tracker, key string }{
		{TrackerGitHub, "owner/repo#7"},
		{TrackerGitHub, "owner/repo#3"},
		{TrackerJira, "CDSS-1744"},
	} {
		if err := tx.LinkProjectIssue(ctx, p.ID, link.tracker, link.key); err != nil {
			t.Fatalf("LinkProjectIssue() returned error: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit() returned error: %v", err)
	}

	got, err := st.IssueKeys(ctx, TrackerGitHub)
	if err != nil {
		t.Fatalf("IssueKeys() returned error: %v", err)
	}
	want := []string{"owner/repo#3", "owner/repo#7"}
	if len(got) != len(want) {
		t.Fatalf("IssueKeys() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("IssueKeys()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestOpenActionsForIssueIsTheUnionOverProjects: an issue may be tracked by
// more than one project, and nothing records which action belongs to which
// issue, so the answer is every open action on every project that tracks it.
func TestOpenActionsForIssueIsTheUnionOverProjects(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)

	first := insertProject(t, st, "the work")
	second := insertProject(t, st, "the other half")
	other := insertProject(t, st, "something else")

	tx, err := st.Begin(ctx, ActorHuman)
	if err != nil {
		t.Fatalf("Begin() returned error: %v", err)
	}
	for _, p := range []*Project{first, second} {
		if err := tx.LinkProjectIssue(ctx, p.ID, TrackerGitHub, "owner/repo#7"); err != nil {
			t.Fatalf("LinkProjectIssue() returned error: %v", err)
		}
	}
	if err := tx.LinkProjectIssue(ctx, other.ID, TrackerGitHub, "owner/repo#8"); err != nil {
		t.Fatalf("LinkProjectIssue() returned error: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit() returned error: %v", err)
	}

	open := actionOn(t, st, first, "finish it")
	alsoOpen := actionOn(t, st, second, "and this")
	actionOn(t, st, other, "not this")
	closed := actionOn(t, st, first, "already done")
	closeAction(t, st, closed)

	got, err := st.OpenActionsForIssue(ctx, IssueID(TrackerGitHub, "owner/repo#7"))
	if err != nil {
		t.Fatalf("OpenActionsForIssue() returned error: %v", err)
	}
	want := []string{open.ID, alsoOpen.ID}
	if len(got) != len(want) {
		t.Fatalf("OpenActionsForIssue() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("OpenActionsForIssue()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// actionOn adds an open action to a project.
func actionOn(t *testing.T, st *Store, p *Project, title string) *Action {
	t.Helper()
	ctx := context.Background()

	a := NewAction(title, "write")
	a.ProjectID = sql.NullString{String: p.ID, Valid: true}
	if err := st.AllocateAction(ctx, a); err != nil {
		t.Fatalf("AllocateAction() returned error: %v", err)
	}
	tx, err := st.Begin(ctx, ActorHuman)
	if err != nil {
		t.Fatalf("Begin() returned error: %v", err)
	}
	defer tx.Rollback()
	if err := tx.Insert(ctx, a); err != nil {
		t.Fatalf("Insert() returned error: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit() returned error: %v", err)
	}
	return a
}

func closeAction(t *testing.T, st *Store, a *Action) {
	t.Helper()

	if _, err := st.CloseAction(context.Background(), ActorHuman,
		CloseRequest{ID: a.ID}); err != nil {
		t.Fatalf("CloseAction() returned error: %v", err)
	}
}

// TestListTrackerIssuesClosed is the other half of the week in review, and
// reads closed_at rather than the status.
//
// The status is the tracker's own word — 'Done' here, 'CLOSED' from GitHub,
// 'Resolved' elsewhere — and deciding which of those counts as finished would
// be roz interpreting somebody else's workflow. A closing time means the same
// thing everywhere.
func TestListTrackerIssuesClosed(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)

	observeJira(t, st,
		TrackerObservation{Key: "CDSS-1", Status: text("Done"),
			ClosedAt: text("2026-08-07T09:00:00.000Z")},
		TrackerObservation{Key: "CDSS-2", Status: text("Done"),
			ClosedAt: text("2026-08-05T09:00:00.000Z")},
		// Closed as far as its tracker is concerned, and nobody has said when.
		// It is absent from every closure query, which is roz not having been
		// told rather than the issue being open.
		TrackerObservation{Key: "CDSS-3", Status: text("Done")},
		TrackerObservation{Key: "CDSS-4", Status: text("In Progress")},
	)

	tests := []struct {
		name   string
		filter IssueFilter
		want   []string
	}{
		{
			name:   "closed, oldest first",
			filter: IssueFilter{Closed: true},
			want:   []string{"jira:CDSS-2", "jira:CDSS-1"},
		},
		{
			name:   "a window",
			filter: IssueFilter{Since: "2026-08-06"},
			want:   []string{"jira:CDSS-1"},
		},
		{
			name:   "everything keeps id order",
			filter: IssueFilter{},
			want:   []string{"jira:CDSS-1", "jira:CDSS-2", "jira:CDSS-3", "jira:CDSS-4"},
		},
		{
			name:   "a tracker nothing was recorded for",
			filter: IssueFilter{Tracker: TrackerGitHub, Closed: true},
			want:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := st.ListTrackerIssues(ctx, tt.filter)
			if err != nil {
				t.Fatalf("ListTrackerIssues() returned error: %v", err)
			}
			ids := make([]string, len(got))
			for i, issue := range got {
				ids[i] = issue.ID
			}
			if !equalStrings(ids, tt.want) {
				t.Errorf("ListTrackerIssues(%+v) = %v, want %v", tt.filter, ids, tt.want)
			}
		})
	}
}

// TestAClosureIsNotUnsaidBySilence: an observation that says nothing about
// closure leaves it alone, the way every other field works — and here it is
// the right rule rather than merely the uniform one, since GitHub sends no
// closedAt for an open issue and reopening shows in the status.
func TestAClosureIsNotUnsaidBySilence(t *testing.T) {
	st := newStore(t)

	observeJira(t, st, TrackerObservation{
		Key: "CDSS-1", Status: text("Done"), ClosedAt: text("2026-08-07T09:00:00.000Z"),
	})
	observeJira(t, st, TrackerObservation{Key: "CDSS-1", Status: text("In Progress")})

	issue := loadIssue(t, st, "CDSS-1")
	if got := issue.ClosedAt.String; got != "2026-08-07T09:00:00.000Z" {
		t.Errorf("closed_at = %q after a silent observation, want it kept", got)
	}
	if issue.Status.String != "In Progress" {
		t.Errorf("status = %q, want the reopening to show there", issue.Status.String)
	}
}

func text(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }

func TestLinearIsATracker(t *testing.T) {
	if err := ValidateTracker(TrackerLinear); err != nil {
		t.Errorf("ValidateTracker(linear) returned error: %v", err)
	}
	err := ValidateTracker("trello")
	if err == nil {
		t.Fatal("ValidateTracker(trello) accepted an unknown tracker")
	}
	if !strings.Contains(err.Error(), "jira, github or linear") {
		t.Errorf("error does not name the alternatives: %v", err)
	}

	actor, err := ManualActorFor(TrackerLinear)
	if err != nil {
		t.Fatalf("ManualActorFor(linear) returned error: %v", err)
	}
	if actor != ActorLinearManual || actor == ActorJiraManual {
		t.Errorf("ManualActorFor(linear) = %q, want %q", actor, ActorLinearManual)
	}
}

// TestALinearKeyIsNotAJiraKey: the two trackers' keys have the same shape,
// and a team moving between them can have ABC-12 in both. They are different
// issues, so they have to be different rows.
func TestALinearKeyIsNotAJiraKey(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)

	if _, err := st.ObserveTrackerIssues(ctx, ActorJiraManual, []TrackerObservation{{
		Tracker: TrackerJira, Key: "ABC-12", Summary: sql.NullString{String: "old", Valid: true},
	}}); err != nil {
		t.Fatalf("observing the Jira issue: %v", err)
	}
	if _, err := st.ObserveTrackerIssues(ctx, ActorLinearManual, []TrackerObservation{{
		Tracker: TrackerLinear, Key: "ABC-12", Summary: sql.NullString{String: "new", Valid: true},
	}}); err != nil {
		t.Fatalf("observing the Linear issue: %v", err)
	}

	issues, err := st.ListTrackerIssues(ctx, IssueFilter{})
	if err != nil {
		t.Fatalf("ListTrackerIssues() returned error: %v", err)
	}
	summaries := map[string]string{}
	for _, issue := range issues {
		summaries[issue.ID] = issue.Summary
	}
	if summaries["jira:ABC-12"] != "old" || summaries["linear:ABC-12"] != "new" {
		t.Errorf("summaries = %v, want jira:ABC-12=old and linear:ABC-12=new", summaries)
	}
}

func TestLinearIssueURL(t *testing.T) {
	for _, c := range []struct{ workspace, key, want string }{
		{"acme", "ENG-12", "https://linear.app/acme/issue/ENG-12"},
		{"", "ENG-12", ""},
		{"acme", "", ""},
	} {
		if got := LinearIssueURL(c.workspace, c.key); got != c.want {
			t.Errorf("LinearIssueURL(%q, %q) = %q, want %q", c.workspace, c.key, got, c.want)
		}
	}
}

func TestValidateLinearWorkspace(t *testing.T) {
	for _, ok := range []string{"", "acme", "acme-corp", "a1"} {
		if err := ValidateLinearWorkspace(ok); err != nil {
			t.Errorf("ValidateLinearWorkspace(%q) returned error: %v", ok, err)
		}
	}
	for _, bad := range []string{"https://linear.app/acme", "Acme", "acme/issue", "-acme", "ac me"} {
		if err := ValidateLinearWorkspace(bad); err == nil {
			t.Errorf("ValidateLinearWorkspace(%q) accepted it", bad)
		}
	}
}
