package github

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ReadOpenPullRequests labels the listing of a repository's open pull
// requests, which is its own read: it is paged over a whole repository rather
// than keyed by pull request.
const ReadOpenPullRequests = "open_pull_requests"

// openPRPage caps one round trip. Each pull request carries up to a page of
// files, so this is kept well under GitHub's node limit rather than at 100.
const openPRPage = 25

// openPRMaxPages bounds the listing at the 1,000 results GitHub's search will
// return. Hitting it is an error rather than a truncation: a queue missing pull
// requests says nothing is waiting that is.
const openPRMaxPages = 40

// openPRAttempts is how many times a listing that came back short is read
// again before it is an error. GitHub's search sometimes ends a listing early,
// with no next page and no error, and a second read usually gets all of it.
const openPRAttempts = 3

// OpenPR is an open pull request with what it takes to say who it is waiting
// on.
type OpenPR struct {
	Key   string
	URL   string
	Title string
	// Body is the description, kept for the references it carries.
	Body           string
	Author         string
	Draft          bool
	BaseRef        string
	HeadRef        string
	ReviewDecision string
	CreatedAt      time.Time

	// RequestedUsers and RequestedTeams are the outstanding review requests;
	// teams are org/slug, lower case.
	RequestedUsers []string
	RequestedTeams []string
	Assignees      []string
	// Reviews is each reviewer's latest review, comments included.
	Reviews []Review
	// Approvers are the reviewers whose approval still stands.
	Approvers []string
	// ChangesRequestedBy are the reviewers whose change request still stands.
	// Read separately from Reviews: a reviewer who comments after requesting
	// changes has a comment as their latest review, but the request holds.
	ChangesRequestedBy []string
	// Commenters are the people who have commented on the conversation, most
	// recent 50 comments, bots left out.
	Commenters []string

	// Files is every path the pull request touches, across as many pages as
	// it took.
	Files []string

	// ClosingIssues are the issues GitHub will close when this merges, keyed
	// owner/repo#number.
	ClosingIssues []string

	// LastActor and LastActivity are the most recent commit, review or
	// comment, for when nothing else says who has the next move.
	LastActor    string
	LastActivity time.Time
	// UnansweredThreads counts the unresolved review threads whose latest
	// comment is a person's other than the author's: questions the author
	// still owes an answer. A thread a bot spoke last in is not counted.
	UnansweredThreads int
	// IdleSince is the last thing a person did that a reviewer would count:
	// a review or comment, the pull request leaving draft, or its creation.
	// Pushes and bots are left out, so a rebase or an automated review does
	// not make a long wait look new.
	IdleSince time.Time
}

// Review is one reviewer's latest review.
type Review struct {
	Author string
	State  string
	At     time.Time
}

// OpenPullRequests lists a repository's open pull requests that are ready for
// review, with their files. repo is owner/name.
//
// Drafts and approved pull requests are left out by the search itself, so
// their files are never read: neither is waiting on a reviewer. progress, if
// set, is called after each page with the running count.
//
// A listing that ends a page or more short of the count the search reported
// is read again from the start, and is an error if it is still short: a queue
// missing pull requests says nothing is waiting that is. A smaller gap is the
// search index catching up with a pull request opened or closed moments ago,
// and is let through.
func (c *Client) OpenPullRequests(ctx context.Context, repo string, progress func(read int)) ([]OpenPR, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" {
		return nil, fmt.Errorf("repository %q is not owner/name", repo)
	}

	var prs []OpenPR
	var reported int
	for attempt := 0; attempt < openPRAttempts; attempt++ {
		var err error
		prs, reported, err = c.listOpenPRs(ctx, owner, name, progress)
		if err != nil {
			return nil, err
		}
		if reported-len(prs) < openPRPage {
			return prs, nil
		}
	}
	return nil, fmt.Errorf("%s: the search reported %d open pull requests but returned %d, %d times running",
		repo, reported, len(prs), openPRAttempts)
}

// listOpenPRs reads every page once, returning the pull requests and the
// count the search reported.
func (c *Client) listOpenPRs(ctx context.Context, owner, name string, progress func(read int)) ([]OpenPR, int, error) {
	var prs []OpenPR
	reported := 0
	cursor := ""
	for page := 0; ; page++ {
		if page >= openPRMaxPages {
			return nil, 0, fmt.Errorf("%s/%s still had open pull requests after %d pages", owner, name, openPRMaxPages)
		}
		batch, next, count, err := c.openPRPage(ctx, owner, name, cursor)
		if err != nil {
			return nil, 0, err
		}
		reported = max(reported, count)
		prs = append(prs, batch...)
		if progress != nil {
			progress(len(prs))
		}
		if next == "" {
			return prs, reported, nil
		}
		cursor = next
	}
}

// Codeowners reads a repository's CODEOWNERS from ref, returning "" when it
// has none.
func (c *Client) Codeowners(ctx context.Context, repo, ref string) (text, path string, err error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return "", "", fmt.Errorf("repository %q is not owner/name", repo)
	}
	return c.codeowners(ctx, owner, name, ref)
}

// Gitattributes reads a repository's top-level .gitattributes from ref,
// returning "" when it has none.
func (c *Client) Gitattributes(ctx context.Context, repo, ref string) (string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return "", fmt.Errorf("repository %q is not owner/name", repo)
	}
	if ref == "" {
		return "", fmt.Errorf("no base ref to read .gitattributes from")
	}
	query := fmt.Sprintf("query {\n  repository(owner: %q, name: %q) {\n    at: object(expression: %q) { ... on Blob { text } }\n  }\n}\n",
		owner, name, ref+":.gitattributes")
	body, err := c.request(ctx, ReadAttributes, query)
	if err != nil {
		return "", err
	}
	var decoded struct {
		Data struct {
			Repository struct {
				At *struct {
					Text string `json:"text"`
				} `json:"at"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return "", fmt.Errorf("decoding .gitattributes: %w", err)
	}
	if decoded.Data.Repository.At == nil {
		return "", nil
	}
	return decoded.Data.Repository.At.Text, nil
}

type wireOpenPR struct {
	Number         int64      `json:"number"`
	URL            string     `json:"url"`
	Title          string     `json:"title"`
	Body           string     `json:"body"`
	IsDraft        bool       `json:"isDraft"`
	BaseRefName    string     `json:"baseRefName"`
	HeadRefName    string     `json:"headRefName"`
	ReviewDecision string     `json:"reviewDecision"`
	CreatedAt      time.Time  `json:"createdAt"`
	Author         *wireActor `json:"author"`
	ReviewRequests struct {
		Nodes []struct {
			RequestedReviewer *struct {
				Login        string `json:"login"`
				CombinedSlug string `json:"combinedSlug"`
			} `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"reviewRequests"`
	Assignees struct {
		Nodes []wireActor `json:"nodes"`
	} `json:"assignees"`
	LatestReviews struct {
		Nodes []struct {
			State       string     `json:"state"`
			SubmittedAt time.Time  `json:"submittedAt"`
			Author      *wireActor `json:"author"`
		} `json:"nodes"`
	} `json:"latestReviews"`
	// Reviews is read as well as latestReviews, which leaves out a reviewer
	// who has been asked to review again: that reviewer has still picked the
	// pull request up.
	Reviews struct {
		Nodes []struct {
			State       string     `json:"state"`
			SubmittedAt time.Time  `json:"submittedAt"`
			Author      *wireActor `json:"author"`
		} `json:"nodes"`
	} `json:"reviews"`
	LatestOpinionatedReviews struct {
		Nodes []struct {
			State  string     `json:"state"`
			Author *wireActor `json:"author"`
		} `json:"nodes"`
	} `json:"latestOpinionatedReviews"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				CommittedDate time.Time `json:"committedDate"`
				Author        struct {
					User *wireActor `json:"user"`
				} `json:"author"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
	Comments struct {
		Nodes []struct {
			CreatedAt time.Time  `json:"createdAt"`
			Author    *wireActor `json:"author"`
		} `json:"nodes"`
	} `json:"comments"`
	ClosingIssuesReferences struct {
		Nodes []struct {
			Number     int64 `json:"number"`
			Repository struct {
				NameWithOwner string `json:"nameWithOwner"`
			} `json:"repository"`
		} `json:"nodes"`
	} `json:"closingIssuesReferences"`
	ReviewThreads struct {
		Nodes []struct {
			IsResolved bool `json:"isResolved"`
			Comments   struct {
				Nodes []struct {
					Author *wireActor `json:"author"`
				} `json:"nodes"`
			} `json:"comments"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
	// ReadyForReview is the latest ReadyForReviewEvent.
	ReadyForReview struct {
		Nodes []struct {
			CreatedAt time.Time `json:"createdAt"`
		} `json:"nodes"`
	} `json:"timelineItems"`
	Files struct {
		PageInfo struct {
			HasNextPage bool   `json:"hasNextPage"`
			EndCursor   string `json:"endCursor"`
		} `json:"pageInfo"`
		Nodes []struct {
			Path string `json:"path"`
		} `json:"nodes"`
	} `json:"files"`
}

func (c *Client) openPRPage(ctx context.Context, owner, name, after string) ([]OpenPR, string, int, error) {
	cursor := "null"
	if after != "" {
		cursor = fmt.Sprintf("%q", after)
	}
	query := fmt.Sprintf(`query {
  rateLimit { cost remaining limit resetAt }
    search(query: %q, type: ISSUE, first: %d, after: %s) {
      issueCount
      pageInfo { hasNextPage endCursor }
      nodes { ... on PullRequest {
        number url title body isDraft baseRefName headRefName reviewDecision createdAt
        author { login }
        reviewRequests(first: 50) { nodes { requestedReviewer {
          ... on User { login }
          ... on Team { combinedSlug }
        } } }
        assignees(first: 20) { nodes { login } }
        latestReviews(first: 50) { nodes { state submittedAt author { login __typename } } }
        reviews(last: 50) { nodes { state submittedAt author { login __typename } } }
        latestOpinionatedReviews(first: 50) { nodes { state author { login __typename } } }
        commits(last: 1) { nodes { commit { committedDate author { user { login } } } } }
        comments(last: 50) { nodes { createdAt author { login __typename } } }
        timelineItems(itemTypes: [READY_FOR_REVIEW_EVENT], last: 1) { nodes { ... on ReadyForReviewEvent { createdAt } } }
        reviewThreads(last: 100) { nodes { isResolved comments(last: 1) { nodes { author { login __typename } } } } }
        closingIssuesReferences(first: 10) { nodes { number repository { nameWithOwner } } }
        files(first: %d) {
          pageInfo { hasNextPage endCursor }
          nodes { path }
        }
      } }
    }
}
`, fmt.Sprintf("repo:%s/%s is:pr is:open draft:false -review:approved sort:created-asc", owner, name),
		openPRPage, cursor, filePage)

	body, err := c.request(ctx, ReadOpenPullRequests, query)
	if err != nil {
		return nil, "", 0, err
	}
	var decoded struct {
		Data struct {
			RateLimit json.RawMessage `json:"rateLimit"`
			Search    *struct {
				IssueCount int `json:"issueCount"`
				PageInfo   struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []wireOpenPR `json:"nodes"`
			} `json:"search"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, "", 0, fmt.Errorf("decoding open pull requests: %w", err)
	}
	// Partial data comes with errors when part of this query times out or
	// runs out of resources, and its page info can't be trusted then either.
	if decoded.Data.Search == nil || len(decoded.Errors) > 0 {
		return nil, "", 0, fmt.Errorf("%s/%s could not be searched: %s", owner, name, firstMessage(decoded.Errors))
	}
	observeRateLimit(decodeRateLimit(decoded.Data.RateLimit))

	list := decoded.Data.Search
	prs := make([]OpenPR, 0, len(list.Nodes))
	for _, w := range list.Nodes {
		if w.Number == 0 {
			continue // a search hit that is not a pull request
		}
		pr := w.decode(owner, name)
		// The first page of files came with the listing; the rest are read
		// one pull request at a time, which only a very large change needs.
		for more, fileCursor := w.Files.PageInfo.HasNextPage, w.Files.PageInfo.EndCursor; more; {
			page, err := c.filePage(ctx, owner, name, w.Number, fileCursor)
			if err != nil {
				return nil, "", 0, fmt.Errorf("reading %s files: %w", pr.Key, err)
			}
			pr.Files = append(pr.Files, page.Files...)
			more, fileCursor = page.HasMore, page.Cursor
		}
		prs = append(prs, pr)
	}

	next := ""
	if list.PageInfo.HasNextPage {
		next = list.PageInfo.EndCursor
	}
	return prs, next, list.IssueCount, nil
}

func (w wireOpenPR) decode(owner, name string) OpenPR {
	pr := OpenPR{
		Key:            fmt.Sprintf("%s/%s#%d", owner, name, w.Number),
		URL:            w.URL,
		Title:          w.Title,
		Body:           w.Body,
		Draft:          w.IsDraft,
		BaseRef:        w.BaseRefName,
		HeadRef:        w.HeadRefName,
		ReviewDecision: w.ReviewDecision,
		CreatedAt:      w.CreatedAt,
		IdleSince:      w.CreatedAt,
	}
	if w.Author != nil {
		pr.Author = w.Author.Login
	}
	for _, n := range w.ClosingIssuesReferences.Nodes {
		if n.Repository.NameWithOwner != "" && n.Number > 0 {
			pr.ClosingIssues = append(pr.ClosingIssues, fmt.Sprintf("%s#%d", n.Repository.NameWithOwner, n.Number))
		}
	}
	for _, n := range w.ReviewRequests.Nodes {
		switch r := n.RequestedReviewer; {
		case r == nil:
		case r.CombinedSlug != "":
			pr.RequestedTeams = append(pr.RequestedTeams, strings.ToLower(r.CombinedSlug))
		case r.Login != "":
			pr.RequestedUsers = append(pr.RequestedUsers, r.Login)
		}
	}
	for _, a := range w.Assignees.Nodes {
		pr.Assignees = append(pr.Assignees, a.Login)
	}
	// Every reviewer's latest review, comments included: a reviewer who only
	// left comments has still picked the pull request up.
	latest := map[string]int{}
	addReview := func(state string, at time.Time, author *wireActor) {
		// A bot's review is a check result, not a reviewer's opinion: a
		// "changes requested" from CI does not put a pull request back with
		// its author the way a person's does. A pending review hasn't been
		// sent, and a dismissed one has been taken back.
		if (author != nil && author.TypeName == "Bot") || state == "PENDING" || state == "DISMISSED" {
			return
		}
		review := Review{State: state, At: at}
		if author != nil {
			review.Author = author.Login
		}
		key := strings.ToLower(review.Author)
		if i, ok := latest[key]; ok {
			if at.After(pr.Reviews[i].At) {
				pr.Reviews[i] = review
			}
		} else {
			latest[key] = len(pr.Reviews)
			pr.Reviews = append(pr.Reviews, review)
		}
		pr.noteActivity(review.Author, review.At)
		pr.noteIdle(review.At)
	}
	for _, r := range w.LatestReviews.Nodes {
		addReview(r.State, r.SubmittedAt, r.Author)
	}
	for _, r := range w.Reviews.Nodes {
		addReview(r.State, r.SubmittedAt, r.Author)
	}
	for _, n := range w.Commits.Nodes {
		login := ""
		if n.Commit.Author.User != nil {
			login = n.Commit.Author.User.Login
		}
		pr.noteActivity(login, n.Commit.CommittedDate)
	}
	for _, r := range w.LatestOpinionatedReviews.Nodes {
		if r.Author == nil || r.Author.TypeName == "Bot" {
			continue
		}
		switch r.State {
		case "CHANGES_REQUESTED":
			pr.ChangesRequestedBy = append(pr.ChangesRequestedBy, r.Author.Login)
		case "APPROVED":
			pr.Approvers = append(pr.Approvers, r.Author.Login)
		}
	}
	seen := map[string]bool{}
	for _, n := range w.Comments.Nodes {
		if n.Author == nil || n.Author.TypeName == "Bot" {
			continue
		}
		login := n.Author.Login
		if !seen[login] {
			seen[login] = true
			pr.Commenters = append(pr.Commenters, login)
		}
		pr.noteActivity(login, n.CreatedAt)
		pr.noteIdle(n.CreatedAt)
	}
	for _, n := range w.ReadyForReview.Nodes {
		pr.noteIdle(n.CreatedAt)
	}
	for _, t := range w.ReviewThreads.Nodes {
		if t.IsResolved || len(t.Comments.Nodes) == 0 {
			continue
		}
		last := t.Comments.Nodes[len(t.Comments.Nodes)-1].Author
		if last == nil || last.TypeName == "Bot" || strings.EqualFold(last.Login, pr.Author) {
			continue
		}
		pr.UnansweredThreads++
	}
	for _, n := range w.Files.Nodes {
		pr.Files = append(pr.Files, n.Path)
	}
	return pr
}

func (pr *OpenPR) noteActivity(login string, at time.Time) {
	if login == "" || !at.After(pr.LastActivity) {
		return
	}
	pr.LastActor, pr.LastActivity = login, at
}

func (pr *OpenPR) noteIdle(at time.Time) {
	if at.After(pr.IdleSince) {
		pr.IdleSince = at
	}
}

// PRBranch is where an open pull request sits: enough to find the stack it
// belongs to and whether the pull requests under it are ready.
type PRBranch struct {
	Key            string
	URL            string
	Number         int64
	HeadRef        string
	BaseRef        string
	Draft          bool
	ReviewDecision string
	// UpdatedAt moves with every review, comment, push, request and
	// assignment, so a poller can skip the pull requests it hasn't.
	UpdatedAt time.Time
}

// branchPage is larger than openPRPage because each pull request carries only
// a few scalars.
const branchPage = 100

// OpenPRBranches lists every open pull request in a repository, drafts and
// approved ones included, with its branches and review decision. It is the
// cheap companion to OpenPullRequests: that one skips the drafts and approved
// pull requests a stack can be built on.
func (c *Client) OpenPRBranches(ctx context.Context, repo string) ([]PRBranch, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" {
		return nil, fmt.Errorf("repository %q is not owner/name", repo)
	}
	var out []PRBranch
	cursor := "null"
	for page := 0; ; page++ {
		if page >= openPRMaxPages {
			return nil, fmt.Errorf("%s still had open pull requests after %d pages", repo, openPRMaxPages)
		}
		query := fmt.Sprintf(`query {
  rateLimit { cost remaining limit resetAt }
  repository(owner: %q, name: %q) {
    pullRequests(states: OPEN, first: %d, after: %s) {
      pageInfo { hasNextPage endCursor }
      nodes { number url headRefName baseRefName isDraft reviewDecision updatedAt headRepository { nameWithOwner } }
    }
  }
}
`, owner, name, branchPage, cursor)
		body, err := c.request(ctx, ReadOpenPullRequests, query)
		if err != nil {
			return nil, err
		}
		var decoded struct {
			Data struct {
				RateLimit  json.RawMessage `json:"rateLimit"`
				Repository *struct {
					PullRequests struct {
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []struct {
							Number         int64     `json:"number"`
							URL            string    `json:"url"`
							HeadRefName    string    `json:"headRefName"`
							BaseRefName    string    `json:"baseRefName"`
							IsDraft        bool      `json:"isDraft"`
							ReviewDecision string    `json:"reviewDecision"`
							UpdatedAt      time.Time `json:"updatedAt"`
							HeadRepository *struct {
								NameWithOwner string `json:"nameWithOwner"`
							} `json:"headRepository"`
						} `json:"nodes"`
					} `json:"pullRequests"`
				} `json:"repository"`
			} `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(body, &decoded); err != nil {
			return nil, fmt.Errorf("decoding open pull request branches: %w", err)
		}
		if decoded.Data.Repository == nil {
			return nil, fmt.Errorf("%s could not be read: %s", repo, firstMessage(decoded.Errors))
		}
		observeRateLimit(decodeRateLimit(decoded.Data.RateLimit))
		list := decoded.Data.Repository.PullRequests
		for _, n := range list.Nodes {
			// A pull request from a fork has a head branch in another
			// repository, so nothing here can be stacked on it.
			if n.HeadRepository == nil || !strings.EqualFold(n.HeadRepository.NameWithOwner, repo) {
				continue
			}
			out = append(out, PRBranch{
				Key: fmt.Sprintf("%s#%d", repo, n.Number), URL: n.URL, Number: n.Number,
				HeadRef: n.HeadRefName, BaseRef: n.BaseRefName,
				Draft: n.IsDraft, ReviewDecision: n.ReviewDecision, UpdatedAt: n.UpdatedAt,
			})
		}
		if !list.PageInfo.HasNextPage {
			return out, nil
		}
		cursor = fmt.Sprintf("%q", list.PageInfo.EndCursor)
	}
}
