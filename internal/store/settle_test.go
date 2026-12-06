package store

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

// pipelineFor closes a write action against a synced pull request and returns
// the chain it produced, which is the state every test here starts from.
func pipelineFor(t *testing.T, st *Store, pipeline string) (*PR, []*Action) {
	t.Helper()

	trackRepo(t, st, "scottlaird/roz")
	setPipeline(t, st, "scottlaird/roz", pipeline)
	pr := trackPR(t, st, "scottlaird/roz", 1)
	write := addAction(t, st, "write the endpoint", "write")

	result := closeIt(t, st, CloseRequest{ID: write.ID, PR: pr.ID})
	return pr, result.Created
}

func settle(t *testing.T, st *Store) []Settled {
	t.Helper()

	settled, err := st.Settle(context.Background(), ActorPredicate)
	if err != nil {
		t.Fatalf("Settle() returned error: %v", err)
	}
	return settled
}

// TestSettleClosesTheStepGitHubFinished is the whole point: nobody says the
// pull request is out of draft, GitHub does, and the action goes away.
func TestSettleClosesTheStepGitHubFinished(t *testing.T) {
	st := newStore(t)
	pr, chain := pipelineFor(t, st, PipelineDirect)

	// Nothing is satisfied yet: an unsynced pull request closes nothing.
	if settled := settle(t, st); len(settled) != 0 {
		t.Fatalf("Settle() closed %v before anything was observed", settledIDs(settled))
	}

	observe(t, st, pr, func(p *PR) {
		p.IsDraft = sql.NullBool{Bool: false, Valid: true}
	})

	settled := settle(t, st)
	if len(settled) != 1 || settled[0].Action.ID != chain[0].ID {
		t.Fatalf("Settle() closed %v, want [%s]", settledIDs(settled), chain[0].ID)
	}
	if settled[0].Action.State != ActionDone {
		t.Errorf("state = %q, want %q", settled[0].Action.State, ActionDone)
	}
	if settled[0].PR != pr.ID {
		t.Errorf("PR = %q, want %q", settled[0].PR, pr.ID)
	}
}

func settledIDs(settled []Settled) []string {
	return IDsOf(settled, func(s Settled) string { return s.Action.ID })
}

// TestSettleAdvancesTheChain: closing a step frees the next, and if that one
// is satisfied too it goes in the same pass. Merging a pull request that was
// already approved should not need three polls to catch up.
func TestSettleAdvancesTheChain(t *testing.T) {
	st := newStore(t)
	pr, chain := pipelineFor(t, st, PipelineDirect) // undraft → merge

	observe(t, st, pr, func(p *PR) {
		p.IsDraft = sql.NullBool{Bool: false, Valid: true}
		p.State = sql.NullString{String: PRStateMerged, Valid: true}
	})

	settled := settle(t, st)
	if !equalStrings(settledIDs(settled), []string{chain[0].ID, chain[1].ID}) {
		t.Fatalf("Settle() closed %v, want the whole chain %v",
			settledIDs(settled), []string{chain[0].ID, chain[1].ID})
	}
}

// TestSettleFreesWhatTheStepBlocked: settling runs the same cascade a manual
// close does, so anything waiting behind a step is released.
func TestSettleFreesWhatTheStepBlocked(t *testing.T) {
	st := newStore(t)
	pr, chain := pipelineFor(t, st, PipelineDirect)

	waiting := addAction(t, st, "tell the team", "announce")
	blockOn(t, st, waiting, chain[0])

	observe(t, st, pr, func(p *PR) {
		p.IsDraft = sql.NullBool{Bool: false, Valid: true}
	})

	settled := settle(t, st)
	if len(settled) != 1 {
		t.Fatalf("Settle() closed %v, want one step", settledIDs(settled))
	}
	// The next step of the chain is freed too, so what matters is that the
	// unrelated action waiting on the same step is among them.
	if !contains(IDs(settled[0].Result.Unblocked), waiting.ID) {
		t.Errorf("freed %v, want it to include %s", IDs(settled[0].Result.Unblocked), waiting.ID)
	}
	if got := stateOf(t, st, waiting.ID); got != ActionReady {
		t.Errorf("state = %q, want %q", got, ActionReady)
	}
}

// TestAbsenceIsNotCompletion: a pull request nobody has synced satisfies
// nothing, so an unreachable repository cannot empty the queue.
func TestAbsenceIsNotCompletion(t *testing.T) {
	st := newStore(t)
	_, chain := pipelineFor(t, st, PipelineReview)

	if settled := settle(t, st); len(settled) != 0 {
		t.Errorf("Settle() closed %v with nothing observed", settledIDs(settled))
	}
	for _, a := range chain {
		if got := stateOf(t, st, a.ID); got == ActionDone {
			t.Errorf("%s closed itself on no evidence", a.ID)
		}
	}
}

// TestSettleIgnoresHumanVerbs: a write action is not something GitHub can
// finish, however much it observes about the pull request.
func TestSettleIgnoresHumanVerbs(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	trackRepo(t, st, "scottlaird/roz")
	pr := trackPR(t, st, "scottlaird/roz", 1)
	observe(t, st, pr, func(p *PR) {
		p.State = sql.NullString{String: PRStateMerged, Valid: true}
		p.IsDraft = sql.NullBool{Bool: false, Valid: true}
	})

	a := addAction(t, st, "review someone else's", "review")
	tx, err := st.Begin(ctx, ActorHuman)
	if err != nil {
		t.Fatalf("Begin() returned error: %v", err)
	}
	if err := tx.LinkPR(ctx, a, pr.ID, RoleSubject); err != nil {
		t.Fatalf("LinkPR() returned error: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit() returned error: %v", err)
	}

	if settled := settle(t, st); len(settled) != 0 {
		t.Errorf("Settle() closed %v, want nothing: review is human-closed", settledIDs(settled))
	}
}

// TestSettleIgnoresActionsWithNoSubject: a predicate verb with nothing to
// read cannot close, and that is not an error — it may be linked later.
func TestSettleIgnoresActionsWithNoSubject(t *testing.T) {
	st := newStore(t)
	addAction(t, st, "merge something, eventually", "merge")

	if settled := settle(t, st); len(settled) != 0 {
		t.Errorf("Settle() closed %v, want nothing", settledIDs(settled))
	}
}

// TestSettleClosesOutOfOrder: reality outranks the plan. A merged pull
// request means the merge happened, whatever the chain expected first.
func TestSettleClosesOutOfOrder(t *testing.T) {
	st := newStore(t)
	pr, chain := pipelineFor(t, st, PipelineReview)

	observe(t, st, pr, func(p *PR) {
		p.State = sql.NullString{String: PRStateMerged, Valid: true}
	})

	merge := chain[len(chain)-1]
	settled := settle(t, st)
	if len(settled) == 0 || settled[0].Action.ID != merge.ID {
		t.Fatalf("Settle() closed %v, want the merge step %s first", settledIDs(settled), merge.ID)
	}
	if got := stateOf(t, st, merge.ID); got != ActionDone {
		t.Errorf("merge state = %q, want %q", got, ActionDone)
	}
	for _, a := range chain[:len(chain)-1] {
		if got := stateOf(t, st, a.ID); got == ActionDone {
			t.Errorf("%s (%s) closed as done, want it retired rather than completed", a.ID, a.Verb)
		}
	}
}

// reasonOf reads why an action closed.
func reasonOf(t *testing.T, st *Store, id string) string {
	t.Helper()
	ctx := context.Background()
	tx, err := st.Begin(ctx, ActorHuman)
	if err != nil {
		t.Fatalf("Begin() returned error: %v", err)
	}
	defer tx.Rollback()
	a, err := tx.LoadAction(ctx, id)
	if err != nil {
		t.Fatalf("LoadAction() returned error: %v", err)
	}
	return a.ClosedReason.String
}

// TestSettleRetiresReviewStepsAfterMerge is the solo-repository case: the
// author merges without announcing or asking for review. Merge completes;
// send_for_review and wait_review can never be answered, so they leave the
// queue as obsolete rather than waiting for ever.
func TestSettleRetiresReviewStepsAfterMerge(t *testing.T) {
	st := newStore(t)
	pr, chain := pipelineFor(t, st, PipelineReview) // undraft → send_for_review → wait_review → merge

	observe(t, st, pr, func(p *PR) {
		p.IsDraft = sql.NullBool{Bool: false, Valid: true}
		p.State = sql.NullString{String: PRStateMerged, Valid: true}
	})

	settle(t, st)

	want := map[string]string{
		"undraft":         ClosedCompleted,
		"send_for_review": ClosedObsolete,
		"wait_review":     ClosedObsolete,
		"merge":           ClosedCompleted,
	}
	for _, a := range chain {
		if got := reasonOf(t, st, a.ID); got != want[a.Verb] {
			t.Errorf("%s (%s) closed_reason = %q, want %q", a.ID, a.Verb, got, want[a.Verb])
		}
	}

	if settled := settle(t, st); len(settled) != 0 {
		t.Errorf("the second pass closed %v, want nothing left", settledIDs(settled))
	}
}

// TestSettleRetiresTheChainOfAClosedPullRequest: closed without merging, the
// merge step is as unanswerable as the rest.
func TestSettleRetiresTheChainOfAClosedPullRequest(t *testing.T) {
	st := newStore(t)
	pr, chain := pipelineFor(t, st, PipelineReview)

	observe(t, st, pr, func(p *PR) {
		p.IsDraft = sql.NullBool{Bool: true, Valid: true}
		p.State = sql.NullString{String: PRStateClosed, Valid: true}
	})

	settle(t, st)
	for _, a := range chain {
		if got := reasonOf(t, st, a.ID); got != ClosedObsolete {
			t.Errorf("%s (%s) closed_reason = %q, want %q", a.ID, a.Verb, got, ClosedObsolete)
		}
	}
}

// TestSettleLeavesAnOpenPullRequestsChain: an unanswered review on a pull
// request that is still open is the queue working, not a stale step.
func TestSettleLeavesAnOpenPullRequestsChain(t *testing.T) {
	st := newStore(t)
	pr, chain := pipelineFor(t, st, PipelineReview)

	observe(t, st, pr, func(p *PR) {
		p.IsDraft = sql.NullBool{Bool: false, Valid: true}
		p.State = sql.NullString{String: "OPEN", Valid: true}
	})

	settle(t, st)
	for _, a := range chain[1:] {
		if got := stateOf(t, st, a.ID); got == ActionDone || got == ActionDropped {
			t.Errorf("%s (%s) is %s on an open pull request", a.ID, a.Verb, got)
		}
	}
}

// TestSettleKeepsAddressingCommentsAfterMerge: review threads can land and be
// resolved after a merge, so that step is not retired with the rest.
func TestSettleKeepsAddressingCommentsAfterMerge(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	trackRepo(t, st, "scottlaird/roz")
	pr := trackPR(t, st, "scottlaird/roz", 1)
	observe(t, st, pr, func(p *PR) {
		p.State = sql.NullString{String: PRStateMerged, Valid: true}
		p.UnresolvedThreads = sql.NullInt64{Int64: 2, Valid: true}
	})

	a := addAction(t, st, "answer the late comments", "address_comments")
	tx, err := st.Begin(ctx, ActorHuman)
	if err != nil {
		t.Fatalf("Begin() returned error: %v", err)
	}
	if err := tx.LinkPR(ctx, a, pr.ID, RoleSubject); err != nil {
		t.Fatalf("LinkPR() returned error: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit() returned error: %v", err)
	}

	if settled := settle(t, st); len(settled) != 0 {
		t.Errorf("Settle() closed %v, want address_comments left open", settledIDs(settled))
	}
}

// TestSettleIsLoggedAsPredicate: sync reports what GitHub says; the predicate
// decides what it means, and the log should not confuse the two.
func TestSettleIsLoggedAsPredicate(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	pr, chain := pipelineFor(t, st, PipelineDirect)

	observe(t, st, pr, func(p *PR) {
		p.IsDraft = sql.NullBool{Bool: false, Valid: true}
	})
	settle(t, st)

	events, err := st.Events(ctx, EventQuery{})
	if err != nil {
		t.Fatalf("Events() returned error: %v", err)
	}

	var found bool
	for _, e := range events {
		if e.SubjectID == chain[0].ID && e.Field == "closed_reason" {
			found = true
			if e.Actor != string(ActorPredicate) {
				t.Errorf("actor = %q, want %q", e.Actor, ActorPredicate)
			}
		}
	}
	if !found {
		t.Errorf("no closing event for %s", chain[0].ID)
	}
}

// TestSyncActorsMayNotSettle: closing writes authored columns, so the actor
// that observed the fact is exactly the one that may not act on it.
func TestSyncActorsMayNotSettle(t *testing.T) {
	st := newStore(t)

	_, err := st.Settle(context.Background(), ActorSyncGitHub)
	if err == nil || !strings.Contains(err.Error(), "authored fields") {
		t.Errorf("error = %v, want sync refused", err)
	}
}

// TestSettleIsIdempotent: polling twice must not try to close what it already
// closed, which would fail rather than do nothing.
func TestSettleIsIdempotent(t *testing.T) {
	st := newStore(t)
	pr, _ := pipelineFor(t, st, PipelineDirect)

	observe(t, st, pr, func(p *PR) {
		p.IsDraft = sql.NullBool{Bool: false, Valid: true}
	})

	if settled := settle(t, st); len(settled) == 0 {
		t.Fatal("nothing settled on the first pass")
	}
	if settled := settle(t, st); len(settled) != 0 {
		t.Errorf("the second pass closed %v, want nothing left", settledIDs(settled))
	}
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// TestSettleActionIsScopedToTheOneNamed: a command that linked one row should
// not close every satisfied action on the pull request. That is sync's job,
// and doing it here would make a targeted command quietly a broad one.
func TestSettleActionIsScopedToTheOneNamed(t *testing.T) {
	st := newStore(t)
	pr, chain := pipelineFor(t, st, PipelineDirect) // undraft → merge

	// Both steps are satisfied, so a full Settle would close both.
	observe(t, st, pr, func(p *PR) {
		p.IsDraft = sql.NullBool{Bool: false, Valid: true}
		p.State = sql.NullString{String: PRStateMerged, Valid: true}
	})

	settled, err := st.SettleAction(context.Background(), ActorPredicate, chain[1].ID)
	if err != nil {
		t.Fatalf("SettleAction() returned error: %v", err)
	}
	if !equalStrings(settledIDs(settled), []string{chain[1].ID}) {
		t.Errorf("SettleAction() closed %v, want only %s", settledIDs(settled), chain[1].ID)
	}

	// The other satisfied step is still open, waiting for a sync.
	ctx := context.Background()
	tx, err := st.Begin(ctx, ActorHuman)
	if err != nil {
		t.Fatalf("Begin() returned error: %v", err)
	}
	defer tx.Rollback()
	still, err := tx.LoadAction(ctx, chain[0].ID)
	if err != nil {
		t.Fatalf("LoadAction() returned error: %v", err)
	}
	if !still.IsOpen() {
		t.Errorf("%s was closed too, want it left for sync", chain[0].ID)
	}
}

// TestSettleActionFollowsWhatItFreed: what a closure unblocks is a consequence
// of the caller's act, so a freed successor that is already satisfied should
// not have to wait for a poll either.
func TestSettleActionFollowsWhatItFreed(t *testing.T) {
	st := newStore(t)
	pr, chain := pipelineFor(t, st, PipelineDirect) // undraft → merge, merge blocked

	observe(t, st, pr, func(p *PR) {
		p.IsDraft = sql.NullBool{Bool: false, Valid: true}
		p.State = sql.NullString{String: PRStateMerged, Valid: true}
	})

	settled, err := st.SettleAction(context.Background(), ActorPredicate, chain[0].ID)
	if err != nil {
		t.Fatalf("SettleAction() returned error: %v", err)
	}
	if !equalStrings(settledIDs(settled), []string{chain[0].ID, chain[1].ID}) {
		t.Errorf("SettleAction() closed %v, want the step and what it freed %v",
			settledIDs(settled), []string{chain[0].ID, chain[1].ID})
	}
}

// TestSettleActionOnAnUnobservedPullRequest: absence is not completion, so
// this is a no-op rather than a verdict.
func TestSettleActionOnAnUnobservedPullRequest(t *testing.T) {
	st := newStore(t)
	_, chain := pipelineFor(t, st, PipelineDirect)

	settled, err := st.SettleAction(context.Background(), ActorPredicate, chain[0].ID)
	if err != nil {
		t.Fatalf("SettleAction() returned error: %v", err)
	}
	if len(settled) != 0 {
		t.Errorf("SettleAction() closed %v against an unsynced pull request", settledIDs(settled))
	}
}
