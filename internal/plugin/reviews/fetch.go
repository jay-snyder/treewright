package reviews

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Runner runs gh with the given arguments and returns what it printed. Fetch
// takes one rather than calling gh itself, so the queries and the joining of
// their answers can be tested against canned output with no gh installed.
type Runner func(args ...string) ([]byte, error)

// callTimeout bounds each gh call. A refresh started from the status line has
// nobody waiting on it, but a hung one holds the lock, and nothing else
// refreshes until it is broken.
const callTimeout = 30 * time.Second

// MissingGHError reports that gh is not on PATH, with the PATH it was looked for on.
//
// The PATH is the point. A refresh the status line starts runs in the tmux
// server's environment, which is whatever the server was started with and need
// not be the shell's, so "gh is not installed" from there can be true of the
// server and false of every terminal the person has open. Carrying the PATH
// searched puts the difference in front of whoever reads the failure.
type MissingGHError struct{ Path string }

func (e *MissingGHError) Error() string {
	return "gh, the GitHub CLI, is not on PATH\nsearched " + e.Path + "\ninstall it from https://cli.github.com"
}

// GH finds gh on PATH and returns a Runner for it.
//
// PATH and nothing else: it is the PATH that found treewright, since a status
// line runs `treewright reviews segment` by name. A list of well-known
// directories tried after it would be a guess with a stale entry waiting in it,
// and would find a gh the person's own shell does not run. See "Dependencies"
// in docs/plugins.md.
func GH() (Runner, error) {
	path, err := exec.LookPath("gh")
	if err != nil {
		return nil, &MissingGHError{Path: os.Getenv("PATH")}
	}
	return func(args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, path, args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			// gh's own sentence about it, when it gave one, since that is what
			// says whether this was the network, a login or a rate limit.
			if said := strings.TrimSpace(stderr.String()); said != "" {
				return nil, fmt.Errorf("gh %s: %s", args[0], firstLine(said))
			}
			return nil, fmt.Errorf("gh %s: %w", args[0], err)
		}
		return stdout.Bytes(), nil
	}, nil
}

// LoggedIn reports whether gh holds a login, from the local credential store.
//
// `gh auth token` rather than `gh auth status`, because status checks the token
// against the API, and doctor must not make a network call on an offline
// laptop's behalf only to report that it is offline. The token itself is
// discarded unread.
func LoggedIn(gh Runner) bool {
	_, err := gh("auth", "token")
	return err == nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// searchLimit is how many of each kind a refresh takes: the most recent fifty
// open pull requests is far past where a review queue stops being one.
const searchLimit = 50

// queueQuery is the whole refresh, asked as one GraphQL request.
//
// One rather than the five-and-more REST calls it replaces — four `gh search
// prs`, `gh api user`, and a `gh pr view` for every pull request reviewed and
// not requested — because the number of requests is much of what GitHub's
// secondary rate limit watches, and a status line on three clients is a lot
// of requesters. The four searches are the REST ones with the same qualifiers,
// aliased; `viewer` is the user lookup; and the latest reviews are read on the
// reviewed pull requests where they stand instead of one request each. See
// "Spacing the refreshes" in docs/plugins.md.
//
// state:open and type:pr are spelled as gh spelled them for the REST search,
// so the two cannot disagree about what was asked. latestReviews takes the
// hundred gh pr view takes.
var queueQuery = strings.Join([]string{
	`query {`,
	`  viewer { login }`,
	searchAlias("requested", "review-requested:@me", "...pull"),
	searchAlias("again", "review-requested:@me reviewed-by:@me", "...pull"),
	searchAlias("reviewed", "reviewed-by:@me", "...pull ...reviews"),
	searchAlias("mine", "author:@me", "...pull"),
	`}`,
	`fragment pull on PullRequest { number title url createdAt author { login } repository { nameWithOwner } }`,
	`fragment reviews on PullRequest { latestReviews(first: 100) { nodes { author { login } state } } }`,
}, "\n")

func searchAlias(alias, qualifiers, fields string) string {
	return fmt.Sprintf(`  %s: search(type: ISSUE, first: %d, query: "%s state:open type:pr") { nodes { %s } }`,
		alias, searchLimit, qualifiers, fields)
}

// queueAnswer is what queueQuery comes back as, in the parts Fetch reads.
//
// No struct tags: GitHub spells its fields in camelCase, and encoding/json
// matches a field name to a key case-insensitively when no tag says otherwise.
// A tag would have to spell GitHub's names, which the linter refuses for JSON
// this repository defines — and this JSON is GitHub's, so the field names are
// the honest place to match it.
type queueAnswer struct {
	Data struct {
		Viewer struct {
			Login string
		}
		Requested, Again, Reviewed, Mine struct {
			Nodes []hit
		}
	}
	Errors []struct {
		Message string
	}
}

// hit is one pull request a search found.
type hit struct {
	Number int
	Title  string
	URL    string
	Author struct {
		Login string
	}
	Repository struct {
		NameWithOwner string
	}
	CreatedAt time.Time
	// LatestReviews is each reviewer's latest review, asked for on the
	// reviewed search alone.
	LatestReviews struct {
		Nodes []struct {
			Author struct {
				Login string
			}
			State string
		}
	}
}

func (h hit) key() string { return h.Repository.NameWithOwner + "#" + strconv.Itoa(h.Number) }

func (h hit) pull(kind Kind) Pull {
	return Pull{
		Number:  h.Number,
		Repo:    h.Repository.NameWithOwner,
		Author:  printable(h.Author.Login),
		Title:   printable(h.Title),
		URL:     printable(h.URL),
		Created: h.CreatedAt,
		Kind:    kind,
	}
}

// latestBy is the state of login's latest review on the pull request, or ""
// when they have none. An approval comes back as APPROVED, which Fetch does not
// keep: approving is what takes a pull request off your list.
func (h hit) latestBy(login string) string {
	for _, r := range h.LatestReviews.Nodes {
		if r.Author.Login == login {
			return r.State
		}
	}
	return ""
}

// Fetch asks GitHub for every pull request waiting on you, in every repository,
// and says what each one is to you.
//
// Four searches and who you are, in the one request queueQuery is:
//
//   - requested of you, which is the queue itself;
//   - requested of you and reviewed by you, which is what tells a re-request
//     from a first one — keyed by repository and number, since numbers repeat
//     across repositories;
//   - reviewed by you, for the ones you reviewed without approving: GitHub
//     drops a request the moment any review is submitted, so they would
//     otherwise vanish while still waiting on the author. Search filters only on
//     a pull request's overall decision, which a colleague's approval satisfies,
//     so your own latest review is read on each;
//   - opened by you, for the picker.
//
// Any failure fails the whole refresh, and the caller keeps the previous cache
// rather than writing part of a new one — a search missing from the answer
// would otherwise flip every re-request back to new.
func Fetch(gh Runner) ([]Pull, error) {
	out, err := gh("api", "graphql", "-f", "query="+queueQuery)
	if err != nil {
		return nil, err
	}
	var answer queueAnswer
	if err := json.Unmarshal(out, &answer); err != nil {
		return nil, fmt.Errorf("gh api graphql: unreadable answer: %w", err)
	}
	// gh exits non-zero on an answer carrying errors, so this is the belt to
	// that: an error beside partial data is still a failed refresh.
	if len(answer.Errors) > 0 {
		return nil, fmt.Errorf("gh api graphql: %s", answer.Errors[0].Message)
	}
	found := answer.Data
	login := found.Viewer.Login
	if login == "" {
		return nil, errors.New("gh api graphql: no login in the answer")
	}

	reRequested := make(map[string]bool, len(found.Again.Nodes))
	for _, h := range found.Again.Nodes {
		reRequested[h.key()] = true
	}
	queued := make(map[string]bool, len(found.Requested.Nodes))
	pulls := make([]Pull, 0, len(found.Requested.Nodes)+len(found.Reviewed.Nodes)+len(found.Mine.Nodes))
	for _, h := range pullsIn(found.Requested.Nodes) {
		queued[h.key()] = true
		kind := New
		if reRequested[h.key()] {
			kind = Again
		}
		pulls = append(pulls, h.pull(kind))
	}
	for _, h := range pullsIn(found.Reviewed.Nodes) {
		if queued[h.key()] {
			continue
		}
		switch h.latestBy(login) {
		case "CHANGES_REQUESTED":
			pulls = append(pulls, h.pull(Changes))
		case "COMMENTED":
			pulls = append(pulls, h.pull(Commented))
		}
	}
	for _, h := range pullsIn(found.Mine.Nodes) {
		pulls = append(pulls, h.pull(Yours))
	}
	return pulls, nil
}

// pullsIn is a search's hits less any that are not pull requests. type:pr
// should leave none, but a search result is a union, and one that is not a
// pull request comes back as an empty object — a row numbered zero that
// belongs to no repository.
func pullsIn(hits []hit) []hit {
	kept := hits[:0:0]
	for _, h := range hits {
		if h.Number != 0 {
			kept = append(kept, h)
		}
	}
	return kept
}
