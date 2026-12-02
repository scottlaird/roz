package cli

import (
	"strings"

	"github.com/spf13/cobra"

	"github.com/scottlaird/roz/internal/store"
)

// trackerHelp is --tracker's help, which is also what the MCP tools show.
const trackerHelp = "which tracker the key belongs to: jira, github or linear. " +
	"Unset, owner/repo#123 is github and anything else is linear; a Jira issue needs --tracker jira"

// addTrackerFlag registers --tracker where a command needs one.
//
// It has no default value. An unset tracker is resolved per key by
// trackerResolver: a GitHub key says whose it is, but a Linear key and a Jira
// key share one shape (ABC-123) — the same key can exist in both after a
// migration — so a bare one is taken to be Linear's, the tracker new issues
// are filed in, and Jira has to be asked for.
func addTrackerFlag(cmd *cobra.Command) {
	cmd.Flags().String(flagTracker, "", trackerHelp)
}

// trackerResolver says which tracker a bare issue key belongs to. An explicit
// --tracker always wins; without one, the key decides.
type trackerResolver struct {
	explicit string
}

// newTrackerResolver reads --tracker, refusing an unknown one up front so a
// typo fails before anything is written.
func newTrackerResolver(cmd *cobra.Command) (*trackerResolver, error) {
	r := &trackerResolver{}
	if !cmd.Flags().Changed(flagTracker) {
		if calledAsJira(cmd) {
			r.explicit = store.TrackerJira
		}
		return r, nil
	}
	tracker, err := cmd.Flags().GetString(flagTracker)
	if err != nil {
		return nil, err
	}
	if err := store.ValidateTracker(tracker); err != nil {
		return nil, err
	}
	r.explicit = tracker
	return r, nil
}

// For returns the tracker for one key.
func (r *trackerResolver) For(key string) (string, error) {
	if r.explicit != "" {
		return r.explicit, nil
	}
	return defaultTracker(key), nil
}

// defaultTracker resolves a key nobody named a tracker for: GitHub when the
// key is GitHub-shaped, and Linear otherwise.
func defaultTracker(key string) string {
	if isGitHubIssueKey(key) {
		return store.TrackerGitHub
	}
	return store.TrackerLinear
}

// isGitHubIssueKey reports whether a key is owner/repo#123, which no other
// tracker's keys look like.
func isGitHubIssueKey(key string) bool {
	repo, number, found := strings.Cut(key, "#")
	return found && strings.Contains(repo, "/") && number != ""
}

// jiraAliases are the command names that predate --tracker and say Jira in
// themselves. Reached through one of them, an unset --tracker means Jira:
// `roz project link-jira --issue CDSS-1` silently linking a Linear issue
// would be the alias lying.
//
// Only a leaf command's alias is visible: cobra reports CalledAs for the
// command that runs and not for the ones above it, so the `jira` alias of
// `issue` cannot be honored here and resolves like `issue` itself.
var jiraAliases = map[string]bool{"link-jira": true, "unlink-jira": true}

// calledAsJira reports whether the command was invoked by one of jiraAliases.
func calledAsJira(cmd *cobra.Command) bool {
	return jiraAliases[cmd.CalledAs()]
}
