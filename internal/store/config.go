package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// ConfigID is the only key the config table accepts, and the subject id every
// settings event carries. There is one row by construction: the CHECK in the
// schema says so, and the migration seeds it.
const ConfigID = "config"

// Config is the settings the database carries rather than the command line.
//
// The test for belonging here is whether a value is a property of this queue
// rather than of one invocation: the Jira host does not change between two
// commands run a minute apart, and having to say so twice is how it ends up
// said differently. Which database to open is the counter-example, and stays
// a flag — it cannot be read out of a database that has not been chosen yet.
//
// Every column is authored. Nothing here is observed: sync learns facts about
// pull requests, not about how the page should be addressed.
type Config struct {
	ID string `db:"id" kind:"identity"`

	Owner        string `db:"owner"`
	JiraBaseURL  string `db:"jira_base_url"`
	JiraPrefixes string `db:"jira_prefixes" format:"json"` // JSON array of project keys

	CreatedAt string `db:"created_at" kind:"created"`
	UpdatedAt string `db:"updated_at" kind:"auto"`

	// PollWindowDays is how long after a pull request ends to keep asking
	// GitHub about it. Zero polls only what is still open.
	//
	// A property of this queue rather than of one invocation, which is the
	// test for belonging here: how far back to look does not change between
	// two commands run a minute apart.
	PollWindowDays int64 `db:"poll_window_days"`

	// WeekStart is the day a week is labelled from — what "Week of ..." means
	// in a heading, and nothing else. ReviewDay is the day the review is
	// actually done, which decides the window: the seven days ending at it.
	//
	// Two settings rather than one because they answer different questions and
	// routinely disagree — reviewing on a Friday while thinking of weeks as
	// starting on Monday is ordinary. See WeekOf for what falls out of that.
	//
	// ReviewDay is a window definition and not a schedule. Nothing fires on
	// it; the report is run when somebody runs it.
	WeekStart string `db:"week_start"`
	ReviewDay string `db:"review_day"`

	// InactivePriority is the project priority at which work stops being
	// active: the queue leaves out actions whose project is at this priority
	// or higher. 0 is no cutoff.
	//
	// A property of the queue rather than of a project, because it is what
	// the numbers mean -- "P5 is maybe someday" -- and that is said once, not
	// per project.
	InactivePriority int64 `db:"inactive_priority"`

	// LinearWorkspace is the URL name of the Linear workspace, the part of
	// https://linear.app/<workspace>/issue/ENG-12 between the host and /issue.
	// Empty renders Linear keys as text.
	//
	// A name rather than a base URL, unlike Jira's, because Linear has one host:
	// a full URL would be a second place for that host to be written wrong.
	LinearWorkspace string `db:"linear_workspace"`
}

func (c *Config) table() string       { return "config" }
func (c *Config) subjectType() string { return "config" }
func (c *Config) subjectID() string   { return c.ID }

// Clone returns a copy to mutate, leaving the original as the before image
// for Tx.Update.
func (c *Config) Clone() *Config {
	clone := *c
	return &clone
}

// Config reads the settings.
//
// It reads them afresh each time rather than caching on the Store, because
// `roz serve` outlives a `roz config set` in another terminal and should
// render the page the way it is configured now.
func (s *Store) Config(ctx context.Context) (*Config, error) {
	return scanConfig(ctx, s.db)
}

// LoadConfig reads the settings inside a unit of work, which is what a caller
// about to change them wants: the before image and the update are then the
// same transaction.
func (t *Tx) LoadConfig(ctx context.Context) (*Config, error) {
	return scanConfig(ctx, t.tx)
}

// queryRower is the part of *sql.DB and *sql.Tx this file needs.
type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func scanConfig(ctx context.Context, q queryRower) (*Config, error) {
	var c Config
	fields, err := fieldsOfStruct(&c)
	if err != nil {
		return nil, err
	}

	columns := make([]string, len(fields))
	dest := make([]any, len(fields))
	for i, f := range fields {
		columns[i] = f.column
		dest[i] = f.pointerOf(&c)
	}

	query := fmt.Sprintf("SELECT %s FROM config WHERE id = ?", strings.Join(columns, ", "))
	switch err := q.QueryRowContext(ctx, query, ConfigID).Scan(dest...); {
	case errors.Is(err, sql.ErrNoRows):
		// The migration seeds the row, so this means someone deleted it.
		// Saying that is more use than an empty struct that reads as "nothing
		// is configured".
		return nil, fmt.Errorf("the config row is missing; the database has been modified by hand")
	case err != nil:
		return nil, fmt.Errorf("reading config: %w", err)
	}
	return &c, nil
}

// SaveConfig writes changed settings, validating them first, and logs one
// event per column that moved.
//
// Validation lives here rather than in the command for the same reason the
// field kinds do: this is the only path to the row, so the CLI and the MCP
// server cannot disagree about what a usable base URL is.
func (t *Tx) SaveConfig(ctx context.Context, before, after *Config) ([]Change, error) {
	if err := after.Validate(); err != nil {
		return nil, err
	}
	return t.Update(ctx, before, after)
}

// Validate checks the settings are usable.
//
// Empty is always allowed. Unset means "do not link", which is the honest
// state for a queue that has nothing to do with Jira, and refusing it would
// make the feature mandatory.
func (c *Config) Validate() error {
	if err := ValidateJiraBaseURL(c.JiraBaseURL); err != nil {
		return err
	}
	if err := ValidateLinearWorkspace(c.LinearWorkspace); err != nil {
		return err
	}
	if c.InactivePriority < 0 || c.InactivePriority > 9 {
		return fmt.Errorf("inactive priority %d is not a priority: 1 to 9, or 0 for no cutoff",
			c.InactivePriority)
	}
	prefixes, err := c.Prefixes()
	if err != nil {
		return err
	}
	for _, p := range prefixes {
		if err := ValidateJiraPrefix(p); err != nil {
			return err
		}
	}
	return nil
}

// linearWorkspacePattern is what Linear allows in a workspace's URL name.
var linearWorkspacePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// ValidateLinearWorkspace checks a workspace URL name. Empty is allowed and
// means "do not link".
//
// A pasted URL is refused rather than trimmed down to the name: guessing which
// path segment was meant is how a link ends up pointing at the wrong place.
func ValidateLinearWorkspace(workspace string) error {
	if workspace == "" || linearWorkspacePattern.MatchString(workspace) {
		return nil
	}
	return fmt.Errorf("linear workspace %q is not a workspace URL name: "+
		"use the part of https://linear.app/<workspace>/... after the host, e.g. acme", workspace)
}

// LinearIssueURL addresses a Linear issue, or returns "" when no workspace is
// configured or the key is empty.
func LinearIssueURL(workspace, key string) string {
	if workspace == "" || key == "" {
		return ""
	}
	return "https://linear.app/" + workspace + "/issue/" + key
}

// ValidateJiraBaseURL checks that a key appended to the base would produce a
// usable link.
//
// A relative or scheme-less value is refused rather than repaired: it renders
// as a link that looks right and resolves against whatever host the page
// happens to be served from, which is the failure that is hardest to notice.
func ValidateJiraBaseURL(base string) error {
	if base == "" {
		return nil
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return fmt.Errorf("jira base URL %q is not a URL: %w", base, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("jira base URL %q needs an http or https scheme, "+
			"e.g. https://example.atlassian.net/browse", base)
	}
	if parsed.Host == "" {
		return fmt.Errorf("jira base URL %q has no host", base)
	}
	return nil
}

// jiraPrefixPattern is the project half of the key pattern the linker
// matches, anchored: a prefix that could never appear in a key would silently
// link nothing.
var jiraPrefixPattern = regexp.MustCompile(`^[A-Z][A-Z0-9]+$`)

// ValidateJiraPrefix checks a project key prefix, e.g. CDSS.
func ValidateJiraPrefix(prefix string) error {
	if !jiraPrefixPattern.MatchString(prefix) {
		return fmt.Errorf("jira prefix %q is not a project key: "+
			"two or more characters, upper case, starting with a letter, e.g. CDSS", prefix)
	}
	return nil
}

// Prefixes decodes the project keys worth linking.
func (c *Config) Prefixes() ([]string, error) {
	if c.JiraPrefixes == "" {
		return nil, nil
	}
	var prefixes []string
	if err := json.Unmarshal([]byte(c.JiraPrefixes), &prefixes); err != nil {
		return nil, fmt.Errorf("config.jira_prefixes is not a JSON array of strings: %w", err)
	}
	return prefixes, nil
}

// SetPrefixes replaces the project keys worth linking.
//
// Keys are upper-cased and de-duplicated, and the order given is kept:
// nothing reads the list in order, but reordering it on the way in would show
// up in the log as a change nobody made.
func (c *Config) SetPrefixes(prefixes []string) error {
	seen := make(map[string]bool, len(prefixes))
	cleaned := []string{}
	for _, p := range prefixes {
		p = strings.ToUpper(strings.TrimSpace(p))
		if p == "" || seen[p] {
			continue
		}
		if err := ValidateJiraPrefix(p); err != nil {
			return err
		}
		seen[p] = true
		cleaned = append(cleaned, p)
	}

	encoded, err := json.Marshal(cleaned)
	if err != nil {
		return fmt.Errorf("encoding jira prefixes: %w", err)
	}
	c.JiraPrefixes = string(encoded)
	return nil
}
