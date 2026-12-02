package cli

import (
	"strings"
	"testing"

	"github.com/scottlaird/roz/internal/store"
)

func TestDefaultTracker(t *testing.T) {
	for _, tc := range []struct{ key, want string }{
		{"CDSS-1", store.TrackerLinear},
		{"ENG-1", store.TrackerLinear},
		{"owner/repo#1", store.TrackerGitHub},
		// Not GitHub-shaped, so nothing says otherwise: the default stands.
		{"repo#1", store.TrackerLinear},
		{"owner/repo#", store.TrackerLinear},
	} {
		if got := defaultTracker(tc.key); got != tc.want {
			t.Errorf("defaultTracker(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}
}

// TestObserveResolvesTheTracker drives the resolution through a real command:
// the key decides when --tracker is not given, and --tracker wins when it is.
func TestObserveResolvesTheTracker(t *testing.T) {
	db := initDB(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"CDSS-1"}, "linear:CDSS-1"},
		{[]string{"owner/repo#1"}, "github:owner/repo#1"},
		{[]string{"CDSS-2", "--tracker", "jira"}, "jira:CDSS-2"},
		{[]string{"ENG-1", "--tracker", "linear"}, "linear:ENG-1"},
	} {
		args := append([]string{"issue", "observe", "--db", db, "--summary", "s"}, tc.args...)
		if _, err := runCLI(t, args...); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		out, err := runCLI(t, "issue", "list", "--db", db)
		if err != nil {
			t.Fatalf("issue list returned error: %v", err)
		}
		if !strings.Contains(out, tc.want) {
			t.Errorf("%v: want %s in\n%s", tc.args, tc.want, out)
		}
	}
}

// TestObserveFeedSplitsByTracker: a feed whose keys resolve to different
// trackers records each under its own manual actor.
func TestObserveFeedSplitsByTracker(t *testing.T) {
	groups := byTracker([]store.TrackerObservation{
		{Tracker: "jira", Key: "ABC-1"},
		{Tracker: "linear", Key: "ENG-1"},
		{Tracker: "jira", Key: "ABC-2"},
	})
	if len(groups) != 2 || len(groups[0]) != 2 || groups[0][1].Key != "ABC-2" || groups[1][0].Key != "ENG-1" {
		t.Errorf("byTracker = %+v", groups)
	}
}

// TestJiraAliasesMeanJira: link-jira keeps meaning Jira when --tracker is
// unset, and --tracker still wins over it.
func TestJiraAliasesMeanJira(t *testing.T) {
	db := initDB(t)
	project := addProject(t, db, "Track the issues")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"project", "link-jira", "--db", db, "--project", project, "--issue", "CDSS-2"}, "jira:CDSS-2"},
		{[]string{"project", "link-issue", "--db", db, "--project", project, "--issue", "CDSS-3"}, "linear:CDSS-3"},
		{[]string{"project", "link-jira", "--db", db, "--project", project, "--issue", "CDSS-4", "--tracker", "linear"}, "linear:CDSS-4"},
	} {
		if _, err := runCLI(t, tc.args...); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		out, err := runCLI(t, "issue", "list", "--db", db)
		if err != nil {
			t.Fatalf("issue list returned error: %v", err)
		}
		if !strings.Contains(out, tc.want) {
			t.Errorf("%v: want %s in\n%s", tc.args, tc.want, out)
		}
	}
}
