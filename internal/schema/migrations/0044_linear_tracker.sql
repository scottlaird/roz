-- Linear is a third tracker, beside Jira and GitHub. See #329.
--
-- tracker_issue.tracker is a CHECK constraint, and SQLite cannot change one in
-- place: the table has to be rebuilt.
--
-- Three tables reference tracker_issue(id). Dropping the old table with their
-- rows still in place counts a deferred foreign key violation for every one of
-- them, and renaming the new table over it does not clear the count, so the
-- commit fails even though nothing is wrong by then (see 0002). Their rows are
-- set aside first and put back after, so the drop has nothing to violate.
-- Every row survives unchanged: ids, keys and links are copied, not rebuilt.

CREATE TEMP TABLE saved_project_tracker_issue AS SELECT * FROM project_tracker_issue;
CREATE TEMP TABLE saved_action_tracker_issue  AS SELECT * FROM action_tracker_issue;
CREATE TEMP TABLE saved_pr_tracker_issue      AS SELECT * FROM pr_tracker_issue;

DELETE FROM project_tracker_issue;
DELETE FROM action_tracker_issue;
DELETE FROM pr_tracker_issue;

CREATE TABLE tracker_issue_new (
  id         TEXT PRIMARY KEY,          -- 'jira:ABC-12' | 'github:owner/repo#123' | 'linear:ENG-12'
  tracker    TEXT NOT NULL CHECK (tracker IN ('jira','github','linear')),
  key        TEXT NOT NULL,             -- the tracker's own identifier, as it writes it
  summary    TEXT NOT NULL DEFAULT '',  -- observed from here down
  status     TEXT,
  iteration  TEXT,                      -- Jira's sprint, GitHub's milestone, Linear's cycle
  assignee   TEXT,                      -- display name; empty string means unassigned
  synced_at  TEXT,                      -- when the tracker was last read for this issue
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  closed_at  TEXT,
  UNIQUE (tracker, key),
  CHECK (id = tracker || ':' || key)
) STRICT;

INSERT INTO tracker_issue_new
  (id, tracker, key, summary, status, iteration, assignee, synced_at, created_at, updated_at, closed_at)
SELECT id, tracker, key, summary, status, iteration, assignee, synced_at, created_at, updated_at, closed_at
FROM tracker_issue;

DROP TABLE tracker_issue;
ALTER TABLE tracker_issue_new RENAME TO tracker_issue;

CREATE INDEX tracker_issue_closed_at ON tracker_issue(closed_at) WHERE closed_at IS NOT NULL;

INSERT INTO project_tracker_issue SELECT * FROM saved_project_tracker_issue;
INSERT INTO action_tracker_issue  SELECT * FROM saved_action_tracker_issue;
INSERT INTO pr_tracker_issue      SELECT * FROM saved_pr_tracker_issue;

DROP TABLE saved_project_tracker_issue;
DROP TABLE saved_action_tracker_issue;
DROP TABLE saved_pr_tracker_issue;

-- Where a Linear key becomes a link: the workspace's URL name, as in
-- https://linear.app/<workspace>/issue/ENG-12. Empty renders keys as text.
ALTER TABLE config ADD COLUMN linear_workspace TEXT NOT NULL DEFAULT '';
