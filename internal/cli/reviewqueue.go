package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/scottlaird/roz/codeowners"
	"github.com/scottlaird/roz/github"
	"github.com/scottlaird/roz/internal/store"
	"github.com/scottlaird/roz/reviewqueue"
)

const (
	flagQueueRepo          = "repo"
	flagQueueTeam          = "team"
	flagQueueMaxRuleOwners = "max-rule-owners"
	flagQueueShowSkipped   = "show-skipped"
	flagQueuePost          = "post"
	flagQueueStaleAfter    = "stale-after"
	flagQueueVerbose       = "verbose"
	flagQueueFormat        = "format"
	flagQueueShowReasons   = "show-reasons"
	flagQueueJiraURL       = "jira-url"
	flagQueueIssueTracker  = "issue-tracker"
	flagQueueTable         = "table"
	flagQueuePageSize      = "page-size"
	flagQueueIgnoreTeam    = "ignore-team"
	flagQueueSLOWarn       = "slo-warn"
	flagQueueSLOBreach     = "slo-breach"
	flagQueueSection       = "section"
	flagQueueMergeUnder    = "merge-under"
	flagQueuePreferred     = "preferred-reviewers"

	// envSlackWebhook is where --post finds its Slack incoming webhook. An
	// environment variable rather than a flag, so the URL stays out of shell
	// history and process listings.
	envSlackWebhook = "ROZ_SLACK_WEBHOOK_URL"
)

func newReviewQueueCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "review-queue",
		Short: "List the open pull requests waiting on a team",
		Long: "Reads a repository's open pull requests straight from GitHub and\n" +
			"lists those that are a team's to review, with who each is waiting on.\n\n" +
			"A pull request is the team's when its current diff touches a file whose\n" +
			"CODEOWNERS rule names the team, or when a team member is requested or\n" +
			"assigned by name. Drafts and approved pull requests are left out: neither\n" +
			"is waiting on a reviewer. Review requests alone don't count: GitHub never takes\n" +
			"back a CODEOWNERS request when the files that caused it leave the diff.\n" +
			"Rules naming more than --max-rule-owners owners are catch-alls and don't\n" +
			"count either.\n\n" +
			"A pull request stacked on others -- its base branch is another open pull\n" +
			"request's head -- is held back, listed on one line at the end, until every\n" +
			"pull request under it is approved.\n\n" +
			"A pull request can carry review requests that no longer apply: GitHub never\n" +
			"withdraws one. --ignore-team leaves a team out of \"waiting on\" everywhere,\n" +
			"for a gate that has been retired.\n\n" +
			"Jira keys in titles, and issue links in descriptions, are linked using\n" +
			"roz's jira_base_url and limited to its jira_prefixes, as on the pages.\n\n" +
			"Prints Slack mrkdwn. --post sends it to the incoming webhook in\n" +
			envSlackWebhook + " instead. Reads roz's config if there is a database,\n" +
			"and writes nothing to it.",
		Example: "  roz review-queue --team org/storage --repo org/service\n" +
			"  roz review-queue --team org/storage --repo org/service --show-skipped",
		RunE: runReviewQueue,
	}
	f := cmd.Flags()
	f.StringSlice(flagQueueRepo, nil, "repository to scan, owner/name (repeatable, required)")
	f.String(flagQueueTeam, "", "team whose queue this is, org/slug (required)")
	f.Int(flagQueueMaxRuleOwners, 3, "ignore CODEOWNERS rules naming more owners than this; 0 means no limit")
	f.Bool(flagQueueShowSkipped, false, "also list pull requests the team is requested on but that aren't its, and why")
	f.Bool(flagQueuePost, false, "post to the Slack webhook in "+envSlackWebhook+" rather than printing")
	f.Duration(flagQueueStaleAfter, 60*24*time.Hour, "fold pull requests idle longer than this into one line; 0 folds nothing")
	f.BoolP(flagQueueVerbose, "v", false, "report progress on stderr")
	f.Bool(flagQueueShowReasons, false, "say why each pull request is the team's, for checking the filter")
	f.String(flagQueueJiraURL, "", "Jira base to link Jira keys to, e.g. https://example.atlassian.net/browse (default: roz's jira_base_url)")
	f.String(flagQueueIssueTracker, reviewqueue.TrackerJira, "tracker a bare ABC-123 in a title belongs to: jira, linear or github (github reads no bare keys); links in the body name their own tracker")
	f.String(flagQueueTable, "simple", `with --format blocks: "simple" tables, or "data" for Slack's paginated, sortable data tables`)
	f.Int(flagQueuePageSize, 10, "rows per page in a data table")
	f.StringSlice(flagQueueIgnoreTeam, nil, "team never to show as waited on, org/slug (repeatable)")
	f.StringSlice(flagQueuePreferred, nil, "teams to name as waited on, in order of preference, comma-separated or repeated: "+
		"each tier is the first of these that helps with the files still outstanding, until all are covered; the queue's own team only for files it owns (default: the fewest approvals still needed)")
	f.Duration(flagQueueSLOWarn, 48*time.Hour, "mark pull requests idle longer than this with a yellow circle; 0 marks none")
	f.StringSlice(flagQueueSection, nil, "sections to show, in order, comma-separated or repeated: "+sectionList()+" (default: "+strings.Join(reviewqueue.DefaultSections, ",")+")")
	f.Duration(flagQueueSLOBreach, 7*24*time.Hour, "mark pull requests idle longer than this with a red circle; 0 marks none")
	f.Int(flagQueueMergeUnder, 0, "show each repository with at least this many pull requests on its own and the rest together in one block, numbered repo#123; 0 shows every repository on its own")
	f.String(flagQueueFormat, "mrkdwn", `"mrkdwn" for a text message, or "blocks" for a Block Kit payload with tables (paste into Block Kit Builder to preview)`)
	_ = cmd.MarkFlagRequired(flagQueueRepo)
	_ = cmd.MarkFlagRequired(flagQueueTeam)
	return cmd
}

func runReviewQueue(cmd *cobra.Command, _ []string) error {
	f := cmd.Flags()
	repos, _ := f.GetStringSlice(flagQueueRepo)
	teamRef, _ := f.GetString(flagQueueTeam)
	maxRuleOwners, _ := f.GetInt(flagQueueMaxRuleOwners)
	showSkipped, _ := f.GetBool(flagQueueShowSkipped)
	post, _ := f.GetBool(flagQueuePost)
	staleAfter, _ := f.GetDuration(flagQueueStaleAfter)
	verbose, _ := f.GetBool(flagQueueVerbose)
	format, _ := f.GetString(flagQueueFormat)
	showReasons, _ := f.GetBool(flagQueueShowReasons)
	jiraURL, _ := f.GetString(flagQueueJiraURL)
	issueTracker, _ := f.GetString(flagQueueIssueTracker)
	if err := reviewqueue.ValidateIssueTracker(issueTracker); err != nil {
		return fmt.Errorf("--%s: %w", flagQueueIssueTracker, err)
	}
	table, _ := f.GetString(flagQueueTable)
	pageSize, _ := f.GetInt(flagQueuePageSize)
	ignoreRefs, _ := f.GetStringSlice(flagQueueIgnoreTeam)
	preferredRefs, _ := f.GetStringSlice(flagQueuePreferred)
	sloWarn, _ := f.GetDuration(flagQueueSLOWarn)
	sloBreach, _ := f.GetDuration(flagQueueSLOBreach)
	sections, _ := f.GetStringSlice(flagQueueSection)
	mergeUnder, _ := f.GetInt(flagQueueMergeUnder)
	if err := reviewqueue.ValidateSections(sections); err != nil {
		return fmt.Errorf("--%s: %w", flagQueueSection, err)
	}
	if table != "simple" && table != "data" {
		return fmt.Errorf(`--table must be "simple" or "data", not %q`, table)
	}
	if format != "mrkdwn" && format != "blocks" {
		return fmt.Errorf(`--format must be "mrkdwn" or "blocks", not %q`, format)
	}
	logf := func(format string, args ...any) {
		if verbose {
			fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...)
		}
	}

	team := codeowners.NormalizeOwner(teamRef)
	if !team.IsTeam() {
		return fmt.Errorf("--team %q is not org/slug", teamRef)
	}
	var ignore []codeowners.Owner
	for _, ref := range ignoreRefs {
		o := codeowners.NormalizeOwner(ref)
		if !o.IsTeam() {
			return fmt.Errorf("--%s %q is not org/slug", flagQueueIgnoreTeam, ref)
		}
		ignore = append(ignore, o)
	}
	var preferred []codeowners.Owner
	for _, ref := range preferredRefs {
		o := codeowners.NormalizeOwner(ref)
		if !o.IsTeam() {
			return fmt.Errorf("--%s %q is not org/slug", flagQueuePreferred, ref)
		}
		preferred = append(preferred, o)
	}
	webhook := os.Getenv(envSlackWebhook)
	if post && webhook == "" {
		return fmt.Errorf("--post needs a Slack incoming webhook URL in %s", envSlackWebhook)
	}

	issues, err := issueSettings(cmd, jiraURL)
	if err != nil {
		return err
	}
	logf("Issues: bare keys are %s; Jira base %q, Linear workspace %q, projects %v",
		issueTracker, issues.jiraBase, issues.linearWorkspace, issues.prefixes)

	ctx := cmd.Context()
	gh := github.New()
	cfg := reviewqueue.Config{
		Team: team, MaxRuleOwners: maxRuleOwners, IssueTracker: issueTracker, IssuePrefixes: issues.prefixes, IgnoreTeams: ignore,
		IncludeMemberAuthored: slices.Contains(sections, reviewqueue.SectionMemberAuthored),
		PreferredReviewers:    preferred,
	}

	var message, diagnostics strings.Builder
	var blocks []any
	opts := reviewqueue.Options{
		Now: time.Now(), StaleAfter: staleAfter, ShowReasons: showReasons,
		JiraURL: issues.jiraBase, LinearWorkspace: issues.linearWorkspace,
		DataTables: table == "data", PageSize: pageSize,
		SLOWarn: sloWarn, SLOBreach: sloBreach, Sections: sections,
	}
	var queues []reviewqueue.Queue
	for _, repo := range repos {
		items, skipped, err := reviewqueue.Build(ctx, gh, repo, cfg, logf)
		if err != nil {
			return err
		}
		queues = append(queues, reviewqueue.Queue{Repo: repo, Items: items})
		if showSkipped && len(skipped) > 0 {
			fmt.Fprintf(&diagnostics, "%s: %d requested but not the team's\n", repo, len(skipped))
			diagnostics.WriteString(reviewqueue.FormatSkipped(skipped))
		}
	}
	for _, q := range reviewqueue.Merge(team, queues, opts, mergeUnder) {
		message.WriteString(reviewqueue.FormatQueue(q, team, opts))
		blocks = append(blocks, reviewqueue.BlocksQueue(q, team, opts)["blocks"].([]any)...)
	}

	// A payload with blocks still needs text: it is what notifications and
	// clients that can't draw the blocks show.
	payload := map[string]any{"text": message.String(), "unfurl_links": false}
	if format == "blocks" {
		payload["text"] = fmt.Sprintf("Pull requests waiting on %s", team.String())
		payload["blocks"] = blocks
	}

	out := cmd.OutOrStdout()
	switch {
	case post:
		if err := postToSlack(webhook, payload); err != nil {
			return err
		}
		fmt.Fprintln(out, "posted")
	case format == "blocks":
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{"blocks": blocks}); err != nil {
			return err
		}
	default:
		fmt.Fprint(out, message.String())
	}
	if diagnostics.Len() > 0 {
		fmt.Fprint(cmd.ErrOrStderr(), diagnostics.String())
	}
	return nil
}

type issueConfig struct {
	jiraBase        string
	linearWorkspace string
	prefixes        []string
}

// issueSettings resolves where Jira and Linear keys link and which projects
// count, the way the rendered pages do: roz's config, then
// ROZ_JIRA_BASE_URL, ROZ_JIRA_PREFIXES and ROZ_LINEAR_WORKSPACE, then
// --jira-url. A database that isn't there is not an error -- the queue needs
// nothing else from it -- it just means no config.
// sectionList names every section for the flag's help.
func sectionList() string {
	var names []string
	for _, s := range reviewqueue.SectionNames() {
		names = append(names, s.Name)
	}
	return strings.Join(names, ", ")
}

func issueSettings(cmd *cobra.Command, override string) (issueConfig, error) {
	var resolved issueConfig
	if st, err := openStore(cmd); err == nil {
		defer st.Close()
		s, err := pageSettings(cmd.Context(), st)
		if err != nil {
			return issueConfig{}, err
		}
		resolved = issueConfig{jiraBase: s.jiraBase, linearWorkspace: s.linearWorkspace, prefixes: s.jiraPrefixes}
	} else {
		if v := os.Getenv("ROZ_JIRA_BASE_URL"); v != "" {
			resolved.jiraBase = v
		}
		if v := os.Getenv("ROZ_JIRA_PREFIXES"); v != "" {
			resolved.prefixes = splitPrefixes(v)
		}
		if v := os.Getenv("ROZ_LINEAR_WORKSPACE"); v != "" {
			resolved.linearWorkspace = v
		}
	}
	if override != "" {
		if err := store.ValidateJiraBaseURL(override); err != nil {
			return issueConfig{}, err
		}
		resolved.jiraBase = override
	}
	if resolved.linearWorkspace != "" {
		if err := store.ValidateLinearWorkspace(resolved.linearWorkspace); err != nil {
			return issueConfig{}, err
		}
	}
	return resolved, nil
}

// postToSlack sends a message payload to an incoming webhook.
func postToSlack(webhook string, payload map[string]any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	resp, err := http.Post(webhook, "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("posting to Slack: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		reply, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("posting to Slack: %s: %s", resp.Status, strings.TrimSpace(string(reply)))
	}
	return nil
}
