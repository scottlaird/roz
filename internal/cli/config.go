package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/scottlaird/roz/internal/store"
)

const (
	flagOwner       = "owner"
	flagJiraBaseURL = "jira-base-url"
	flagPollWindow  = "poll-window-days"
	flagWeekStart   = "week-start"
	flagReviewDay   = "review-day"
	flagJiraPrefix  = "jira-prefix"
	flagInactive    = "inactive-priority"
	flagLinearWS    = "linear-workspace"
)

// configFieldFlags are the settable columns. All authored: there is nothing
// here for sync to write.
var configFieldFlags = []string{flagOwner, flagJiraBaseURL, flagJiraPrefix, flagLinearWS,
	flagPollWindow, flagWeekStart, flagReviewDay, flagInactive}

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Settings the database carries, rather than every invocation",
		Long: "The Jira host, the project keys worth linking, the Linear workspace,\n" +
			"and the name on the page. These are properties of the queue, not of\n" +
			"one command, so they live in the database with everything else and\n" +
			"are visible to anything reading it.\n\n" +
			"`show` also prints the identifier prefixes, which are a property of\n" +
			"the queue in the same sense but not a setting: they are chosen at\n" +
			"`init` and write-once afterwards, since changing one would orphan\n" +
			"every identifier already issued. `set` does not offer them.\n\n" +
			"There is one row and no way to make a second. Changing a setting is\n" +
			"logged like any other change, so `roz watch` shows it and the log\n" +
			"says when the page started linking somewhere new.\n\n" +
			"Which database to open stays a flag: it cannot be read out of a\n" +
			"database that has not been chosen yet.",
	}
	cmd.AddCommand(newConfigShowCmd(), newConfigSetCmd())
	return cmd
}

func newConfigShowCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Print the settings",
		Args:  cobra.NoArgs,
		RunE:  runConfigShow,
	}
	addOutputFlag(cmd)
	return cmd
}

func runConfigShow(cmd *cobra.Command, _ []string) error {
	format, err := outputFrom(cmd)
	if err != nil {
		return err
	}
	st, err := openStore(cmd)
	if err != nil {
		return err
	}
	defer st.Close()

	cfg, err := st.Config(cmd.Context())
	if err != nil {
		return err
	}

	encoded, err := store.MarshalRecordWith(cfg, prefixesOf(st))
	if err != nil {
		return err
	}
	// What the two week settings actually produce, which is the only way to
	// see that they disagree on purpose. week_start and review_day are each
	// legible on their own and say nothing together, and the window they make
	// is what a report is bounded by.
	week, err := store.WeekOf(time.Now(), cfg.WeekStart, cfg.ReviewDay)
	if err != nil {
		return err
	}
	encoded, err = withKeys(encoded, map[string]string{
		"this_week": fmt.Sprintf("%s (%s to %s)", week.Title(),
			week.Start.Format("Mon 2 Jan"), week.End.Format("Mon 2 Jan")),
	})
	if err != nil {
		return err
	}
	if format == outputJSON {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), string(encoded))
		return err
	}
	return writeDetail(cmd.OutOrStdout(), encoded)
}

// prefixesOf is what a database calls its projects and actions, printed
// beside the settings because that is where somebody looks for them.
//
// They are not columns of config and deliberately are not: they belong to the
// sequence table, which is the authority on what has been issued, and copying
// them into config would give two answers a chance to disagree. Read-only for
// the same reason `config set` does not offer them — they are chosen at init
// and write-once afterwards.
func prefixesOf(st *store.Store) map[string]any {
	return map[string]any{
		"project_prefix": st.Prefix(store.EntityProject),
		"action_prefix":  st.Prefix(store.EntityAction),
	}
}

func newConfigSetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "set",
		Short: "Change a setting",
		Long: "Only the settings given are touched, and one event is logged per\n" +
			"column that actually moved — so setting a value it already has writes\n" +
			"nothing.\n\n" +
			"--jira-prefix replaces the whole list rather than adding to it, since\n" +
			"otherwise there would be no way to remove one. Pass it once per key,\n" +
			"or pass --jira-prefix \"\" to link no keys at all.",
		Args: cobra.NoArgs,
		RunE: runConfigSet,
	}
	f := cmd.Flags()
	f.String(flagOwner, "", "whose queue this is; shown on the page")
	f.String(flagJiraBaseURL, "",
		"where a Jira key becomes a link, e.g. https://example.atlassian.net/browse; "+
			"empty renders keys as plain text")
	f.StringArray(flagJiraPrefix, nil,
		"a project key worth linking, e.g. CDSS; repeat for more, and replaces the whole list. "+
			"Without one, no key is linked: the pattern also matches UTF-8 and SHA-256.")
	f.String(flagLinearWS, "",
		"the Linear workspace's URL name, as in https://linear.app/<workspace>/issue/ENG-12, "+
			"so Linear keys become links; empty renders them as plain text")
	f.String(flagWeekStart, "monday",
		"the day a week is labelled from: what \"Week of ...\" means in a heading")
	f.String(flagReviewDay, "friday",
		"the day the review is done, which ends the window; a window definition, not a schedule")
	f.Int64(flagPollWindow, 14,
		"how many days after a pull request ends to keep polling it; 0 polls only what is open")
	f.Int64(flagInactive, 0,
		"the project priority at which work stops being active: the queue leaves out actions on "+
			"projects at this priority or higher, e.g. 5; 0 for no cutoff")
	addActorFlag(cmd)
	return cmd
}

func runConfigSet(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()
	f := cmd.Flags()

	var given bool
	for _, flag := range configFieldFlags {
		given = given || f.Changed(flag)
	}
	if !given {
		return fmt.Errorf("nothing to set: pass one of --%s", strings.Join(configFieldFlags, ", --"))
	}

	actor, err := actorFrom(cmd)
	if err != nil {
		return err
	}
	st, err := openStore(cmd)
	if err != nil {
		return err
	}
	defer st.Close()

	tx, err := st.Begin(ctx, actor)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	before, err := tx.LoadConfig(ctx)
	if err != nil {
		return err
	}
	after := before.Clone()
	if err := applyConfigFlags(cmd, after); err != nil {
		return err
	}

	changes, err := tx.SaveConfig(ctx, before, after)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	if len(changes) == 0 {
		fmt.Fprintln(out, "config unchanged")
		return nil
	}
	for _, change := range changes {
		fmt.Fprintf(out, "config %s\n", change)
	}
	return nil
}

func applyConfigFlags(cmd *cobra.Command, cfg *store.Config) error {
	f := cmd.Flags()

	if f.Changed(flagOwner) {
		v, err := f.GetString(flagOwner)
		if err != nil {
			return err
		}
		cfg.Owner = v
	}
	for _, setting := range []struct {
		flag string
		into *string
	}{
		{flagWeekStart, &cfg.WeekStart},
		{flagReviewDay, &cfg.ReviewDay},
	} {
		if !f.Changed(setting.flag) {
			continue
		}
		v, err := f.GetString(setting.flag)
		if err != nil {
			return err
		}
		// Validated here rather than left to the CHECK, so a typo is answered
		// with the seven days rather than with a constraint.
		if err := store.ValidateWeekday("--"+setting.flag, v); err != nil {
			return err
		}
		*setting.into = strings.ToLower(strings.TrimSpace(v))
	}
	if f.Changed(flagJiraBaseURL) {
		v, err := f.GetString(flagJiraBaseURL)
		if err != nil {
			return err
		}
		// Trailing slashes are stripped here rather than at every use, so the
		// stored value is the one the log and `config show` report.
		cfg.JiraBaseURL = strings.TrimSuffix(v, "/")
	}
	if f.Changed(flagLinearWS) {
		v, err := f.GetString(flagLinearWS)
		if err != nil {
			return err
		}
		// Checked by Config.Validate, which SaveConfig runs.
		cfg.LinearWorkspace = strings.TrimSpace(v)
	}
	if f.Changed(flagJiraPrefix) {
		v, err := f.GetStringArray(flagJiraPrefix)
		if err != nil {
			return err
		}
		if err := cfg.SetPrefixes(v); err != nil {
			return err
		}
	}
	if f.Changed(flagPollWindow) {
		v, err := f.GetInt64(flagPollWindow)
		if err != nil {
			return err
		}
		if v < 0 {
			// The CHECK would refuse it too; saying so here names the flag
			// rather than the constraint.
			return fmt.Errorf("--%s cannot be negative", flagPollWindow)
		}
		cfg.PollWindowDays = v
	}
	if f.Changed(flagInactive) {
		v, err := f.GetInt64(flagInactive)
		if err != nil {
			return err
		}
		// Range-checked by Config.Validate, which SaveConfig runs.
		cfg.InactivePriority = v
	}
	return nil
}
