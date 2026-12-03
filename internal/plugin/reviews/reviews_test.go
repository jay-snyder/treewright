package reviews

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// isolate points the cache at a directory of this test's own, so nothing here
// can read or rewrite the review queue of whoever runs the suite.
func isolate(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	return Dir()
}

func TestRepoOfReadsOwnerAndNameHoweverTheRemoteIsSpelled(t *testing.T) {
	for remote, want := range map[string]string{
		"https://github.com/acme/storefront.git":         "acme/storefront",
		"https://github.com/acme/storefront":             "acme/storefront",
		"https://github.com/acme/storefront/":            "acme/storefront",
		"git@github.com:acme/storefront.git":             "acme/storefront",
		"ssh://git@github.example.com/acme/checkout-api": "acme/checkout-api",
		"  https://github.com/acme/storefront.git\n":     "acme/storefront",
		"/srv/git/acme/storefront.git":                   "acme/storefront",
		"storefront":                                     "",
		"https://github.com/":                            "",
		"":                                               "",
		"git@github.com:storefront.git":                  "",
	} {
		if got := RepoOf(remote); got != want {
			t.Errorf("RepoOf(%q) = %q, want %q", remote, got, want)
		}
	}
}

func TestAgeLabelRollsToWeeksWhereTheRequestGoesStale(t *testing.T) {
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	days := func(n int) time.Time { return now.Add(-time.Duration(n) * 24 * time.Hour) }
	for _, tc := range []struct {
		created time.Time
		want    string
	}{
		{now.Add(-time.Hour), "today"},
		{days(1), "1d ago"},
		{days(13), "13d ago"},
		{days(14), "2w ago"},
		{days(60), "8w ago"},
		{days(61), "2mo ago"},
		{time.Time{}, "?"},
	} {
		if got := AgeLabel(tc.created, now); got != tc.want {
			t.Errorf("AgeLabel(%v ago) = %q, want %q", now.Sub(tc.created), got, tc.want)
		}
	}
	// The pill's cut and the picker's weeks begin at the same moment.
	if p := (Pull{Created: days(14)}); !p.Stale(now) || (Pull{Created: days(13)}).Stale(now) {
		t.Errorf("staleness disagrees with the age label's roll to weeks")
	}
}

func TestThePillIsEmptyWithNothingToShow(t *testing.T) {
	now := time.Now()
	for name, pulls := range map[string][]Pull{
		"no rows":       nil,
		"another repo":  {{Number: 1, Repo: "acme/checkout-api", Kind: New, Created: now}},
		"only your own": {{Number: 1, Repo: "acme/storefront", Kind: Yours, Created: now}},
		"only stale":    {{Number: 1, Repo: "acme/storefront", Kind: New, Created: now.Add(-StaleAfter)}},
	} {
		if got := Pill(pulls, "acme/storefront", now, DefaultPillStyle, DefaultPillLabel); got != "" {
			t.Errorf("%s: pill = %q, want nothing", name, got)
		}
	}
	// And no repository at all is nothing, rather than every repository.
	pulls := []Pull{{Number: 1, Repo: "acme/storefront", Kind: New, Created: now}}
	if got := Pill(pulls, "", now, DefaultPillStyle, DefaultPillLabel); got != "" {
		t.Errorf("pill for no repository = %q, want nothing", got)
	}
}

// TestThePillMarksEachKindAndResetsAfterIt: a kind is an attribute, never a
// color, and the pill's own style comes back after every number that set one.
func TestThePillMarksEachKindAndResetsAfterIt(t *testing.T) {
	now := time.Now()
	pulls := []Pull{
		{Number: 1, Repo: "acme/storefront", Kind: New, Created: now},
		{Number: 2, Repo: "acme/storefront", Kind: Again, Created: now},
		{Number: 3, Repo: "acme/storefront", Kind: Changes, Created: now},
		{Number: 4, Repo: "acme/storefront", Kind: Commented, Created: now},
	}
	want := "#[reverse] PR" +
		" #[range=user|tw-pr-1]#1#[norange]" +
		" #[range=user|tw-pr-2]#[underscore]#2#[norange]#[default,reverse]" +
		" #[range=user|tw-pr-3]#[dim]#3#[norange]#[default,reverse]" +
		" #[range=user|tw-pr-4]#[italics]#4#[norange]#[default,reverse]" +
		" #[default]"
	if got := Pill(pulls, "acme/storefront", now, DefaultPillStyle, DefaultPillLabel); got != want {
		t.Errorf("pill =\n  %q\nwant\n  %q", got, want)
	}
}

// TestEveryRangeNameFitsTmuxsField: tmux keeps a user range's name in sixteen
// bytes, terminator included, and cuts a longer one without a word.
func TestEveryRangeNameFitsTmuxsField(t *testing.T) {
	if name := fmt.Sprintf("%s%d", RangePrefix, 999_999_999); len(name) > 15 {
		t.Errorf("%q is %d bytes, past the fifteen tmux keeps", name, len(name))
	}
}

func TestCheckStyleRefusesWhatWouldEndThePillsStyle(t *testing.T) {
	for _, style := range []string{"fg=red]", "bg=[x", "bold\nfg=red"} {
		if CheckStyle(style) == nil {
			t.Errorf("CheckStyle(%q) accepted it", style)
		}
	}
	for _, style := range []string{"", "reverse", "fg=#292828,bg=colour203,bold"} {
		if err := CheckStyle(style); err != nil {
			t.Errorf("CheckStyle(%q) = %v", style, err)
		}
	}
}

func TestClickedFindsWhatThePillDrew(t *testing.T) {
	pulls := []Pull{
		{Number: 7, Repo: "acme/checkout-api", Kind: New, URL: "https://x/checkout-api/7"},
		{Number: 7, Repo: "acme/storefront", Kind: Yours, URL: "https://x/storefront/7-own"},
		{Number: 7, Repo: "acme/storefront", Kind: Again, URL: "https://x/storefront/7"},
	}
	for _, tc := range []struct{ rangeName, repo, want string }{
		{"tw-pr-7", "acme/storefront", "https://x/storefront/7"},
		{"tw-pr-7", "acme/checkout-api", "https://x/checkout-api/7"},
		{"tw-pr-7", "", "https://x/checkout-api/7"},
		{"tw-pr-8", "acme/storefront", ""},
		{"tw-pr-07", "acme/storefront", ""},
		{"tw-pr-7x", "acme/storefront", ""},
		{"rev-7", "acme/storefront", ""},
	} {
		p, ok := Clicked(pulls, tc.rangeName, tc.repo)
		if got := p.URL; got != tc.want || ok != (tc.want != "") {
			t.Errorf("Clicked(%q, %q) = %q, %v — want %q", tc.rangeName, tc.repo, got, ok, tc.want)
		}
	}
}

// ---- the cache -------------------------------------------------------------

func TestTheCacheGoesUnderXDGCacheHome(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", base)
	if got, want := Dir(), filepath.Join(base, "treewright", "reviews"); got != want {
		t.Errorf("Dir() = %q, want %q", got, want)
	}
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", home)
	if got, want := Dir(), filepath.Join(home, ".cache", "treewright", "reviews"); got != want {
		t.Errorf("Dir() with no XDG_CACHE_HOME = %q, want %q", got, want)
	}
}

func TestTheCacheRoundTrips(t *testing.T) {
	dir := isolate(t)
	if Exists(dir) || !Load(dir).Fetched.IsZero() {
		t.Fatalf("a cache nobody wrote exists, or loads as fetched")
	}
	now := time.Now().Truncate(time.Second)
	want := Cache{Fetched: now, Pulls: []Pull{{Number: 1, Repo: "acme/storefront", Title: "Retry the payment webhook", Kind: Again, Created: now}}}
	if err := Save(dir, want); err != nil {
		t.Fatal(err)
	}
	got := Load(dir)
	if !got.Fetched.Equal(want.Fetched) || len(got.Pulls) != 1 || got.Pulls[0].Title != want.Pulls[0].Title || got.Pulls[0].Kind != Again {
		t.Errorf("Load = %+v, want %+v", got, want)
	}
	if !Exists(dir) {
		t.Errorf("a cache just written does not exist")
	}

	// Unreadable is the empty cache, due for a refresh, rather than an error the
	// status line has nowhere to show.
	if err := os.WriteFile(filepath.Join(dir, cacheFile), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !Load(dir).Fetched.IsZero() {
		t.Errorf("an unreadable cache loaded as fetched")
	}
}

func TestAFailureIsKeptUntilARefreshWorks(t *testing.T) {
	dir := isolate(t)
	if LoadRecord(dir).Failing() {
		t.Fatalf("a failure recorded before anything ran")
	}
	now := time.Now().Truncate(time.Second)
	if err := RecordStart(dir, now); err != nil {
		t.Fatal(err)
	}
	if err := RecordFailure(dir, "gh search: HTTP 502\n", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	rec := LoadRecord(dir)
	if !rec.Failing() || rec.Why != "gh search: HTTP 502" || !rec.Failed.Equal(now.Add(time.Second)) || !rec.Started.Equal(now) || rec.RateLimited {
		t.Errorf("record after a failure = %+v", rec)
	}
	if err := RecordFailure(dir, "gh search: HTTP 502", now); err != nil {
		t.Fatal(err)
	}
	if rec := LoadRecord(dir); rec.Failures != 2 {
		t.Errorf("failures after two in a row = %d, want 2", rec.Failures)
	}
	if err := RecordSuccess(dir); err != nil {
		t.Fatal(err)
	}
	if rec := LoadRecord(dir); rec.Failing() || rec.Why != "" || !rec.Started.Equal(now) {
		t.Errorf("record after a success = %+v, want the failures gone and the start kept", rec)
	}

	// Unreadable is the empty record, as an unreadable cache is the empty cache.
	if err := os.WriteFile(filepath.Join(dir, recordFile), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rec := LoadRecord(dir); rec != (Record{}) {
		t.Errorf("an unreadable record loaded as %+v", rec)
	}
}

// TestTheFormerFailureFileGoesWithTheFirstRecord: the 0.7 releases kept the last
// failure as bare text, and nothing reads it now.
func TestTheFormerFailureFileGoesWithTheFirstRecord(t *testing.T) {
	dir := isolate(t)
	former := filepath.Join(dir, formerFailureFile)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(former, []byte("gh search: HTTP 403\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RecordStart(dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(former); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s outlived the first record written: %v", formerFailureFile, err)
	}
}

// TestTheGapDoublesWithEachFailureInARow: five minutes after a refresh that
// worked, and after a failure the same, then ten, twenty, forty, and an hour at
// most however long the run.
func TestTheGapDoublesWithEachFailureInARow(t *testing.T) {
	want := []time.Duration{
		5 * time.Minute, 5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute,
		time.Hour, time.Hour,
	}
	for failures, w := range want {
		if got := (Record{Failures: failures}).Wait(); got != w {
			t.Errorf("wait after %d failures in a row = %v, want %v", failures, got, w)
		}
	}
	if got := (Record{Failures: 1 << 20}).Wait(); got != MaxWait {
		t.Errorf("wait after a very long run = %v, want %v and no overflow", got, MaxWait)
	}
}

// TestARateLimitWaitsLongerFromTheStart: half an hour, then the hour — never
// the five minutes an ordinary failure gets, which is what would extend it.
func TestARateLimitWaitsLongerFromTheStart(t *testing.T) {
	for failures, w := range map[int]time.Duration{1: 30 * time.Minute, 2: time.Hour, 5: time.Hour} {
		if got := (Record{Failures: failures, RateLimited: true}).Wait(); got != w {
			t.Errorf("wait after %d failures, the last rate-limited = %v, want %v", failures, got, w)
		}
	}
	dir := isolate(t)
	secondary := "gh search: HTTP 403: You have exceeded a secondary rate limit. Please wait a few minutes before you try again."
	if err := RecordFailure(dir, secondary, time.Now()); err != nil {
		t.Fatal(err)
	}
	if rec := LoadRecord(dir); !rec.RateLimited || rec.Wait() != RateLimitedWait {
		t.Errorf("record of a secondary rate limit = %+v, want it kept as one, waiting %v", rec, RateLimitedWait)
	}
	// And a failure that is not one clears the mark, so it doubles from five
	// minutes again — the count goes on.
	if err := RecordFailure(dir, "gh search: could not resolve host", time.Now()); err != nil {
		t.Fatal(err)
	}
	if rec := LoadRecord(dir); rec.RateLimited || rec.Failures != 2 || rec.Wait() != 10*time.Minute {
		t.Errorf("record after an ordinary failure following a limit = %+v", rec)
	}
}

// TestRateLimitedReadsGHsSentence: gh says what the status was only in words.
func TestRateLimitedReadsGHsSentence(t *testing.T) {
	for why, want := range map[string]bool{
		"gh search: HTTP 403: You have exceeded a secondary rate limit. Please wait a few minutes before you try again.": true,
		"gh search: HTTP 403: API rate limit exceeded for user ID 1.":                                                    true,
		"gh api: GraphQL: API rate limit already exceeded for user ID 1.":                                                true,
		"gh api: RATE_LIMITED":                                        true,
		"gh api: HTTP 429: Too Many Requests":                         true,
		"gh search: You have triggered an abuse detection mechanism":  true,
		"gh search: HTTP 403: Resource not accessible by integration": false,
		"gh search: could not resolve host api.github.com":            false,
		"gh, the GitHub CLI, is not on PATH":                          false,
	} {
		if got := RateLimited(why); got != want {
			t.Errorf("RateLimited(%q) = %v, want %v", why, got, want)
		}
	}
}

// TestTheNextRefreshIsSpacedFromTheLastStart, whatever became of it — and from
// the cache's own time for a cache written before there was a record, so an
// upgrade does not start a refresh the old version had just made.
func TestTheNextRefreshIsSpacedFromTheLastStart(t *testing.T) {
	now := time.Date(2026, 12, 3, 8, 8, 0, 0, time.UTC)
	if !(Record{}).Due(time.Time{}, now) {
		t.Errorf("nothing ever fetched or started is not due")
	}
	if (Record{}).Due(now.Add(-time.Minute), now) || !(Record{}).Due(now.Add(-MaxAge), now) {
		t.Errorf("a cache with no record is not spaced by its own time")
	}
	failing := Record{Started: now.Add(-9 * time.Minute), Failures: 2}
	if failing.Due(now.Add(-time.Hour), now) {
		t.Errorf("due nine minutes after the second failure in a row, want ten")
	}
	if !failing.Due(now.Add(-time.Hour), now.Add(time.Minute)) {
		t.Errorf("not due ten minutes after the second failure in a row")
	}
	if got := failing.Next(now.Add(-time.Hour)); !got.Equal(now.Add(time.Minute)) {
		t.Errorf("Next = %v, want ten minutes after the start", got)
	}
}

func TestOneRefreshHoldsTheLockAndAStaleLockIsBroken(t *testing.T) {
	dir := isolate(t)
	release, err := Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !Locked(dir) {
		t.Errorf("Locked = false while the lock is held")
	}
	if _, err := Lock(dir); !errors.Is(err, ErrLocked) {
		t.Errorf("a second Lock = %v, want ErrLocked", err)
	}
	release()
	if Locked(dir) {
		t.Errorf("Locked = true after release")
	}

	// A lock left by a refresh killed halfway.
	path := filepath.Join(dir, lockDir)
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * lockStaleAfter)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if Locked(dir) {
		t.Errorf("a stale lock reads as held")
	}
	release, err = Lock(dir)
	if err != nil {
		t.Fatalf("a stale lock was not broken: %v", err)
	}
	release()
}

// ---- asking GitHub ---------------------------------------------------------

// fakeGH answers a refresh's one question with a canned GraphQL answer, and
// records what was asked.
type fakeGH struct {
	answer any
	fail   string // what every question fails with, when set
	asked  [][]string
}

func (f *fakeGH) run(args ...string) ([]byte, error) {
	f.asked = append(f.asked, args)
	if f.fail != "" {
		return nil, errors.New(f.fail)
	}
	switch strings.Join(args[:min(2, len(args))], " ") {
	case "auth token":
		return []byte("t\n"), nil
	case "api graphql":
		return json.Marshal(f.answer)
	}
	return nil, fmt.Errorf("unexpected question %q", args)
}

// answer is GitHub's answer to queueQuery: the four searches, by alias, and
// who is asking.
func answer(login string, requested, again, reviewed, mine []any) map[string]any {
	nodes := func(rows []any) map[string]any {
		if rows == nil {
			rows = []any{}
		}
		return map[string]any{"nodes": rows}
	}
	return map[string]any{"data": map[string]any{
		"viewer":    map[string]any{"login": login},
		"requested": nodes(requested),
		"again":     nodes(again),
		"reviewed":  nodes(reviewed),
		"mine":      nodes(mine),
	}}
}

func searchRow(number int, repo, title string) map[string]any {
	return map[string]any{
		"number": number, "title": title, "url": fmt.Sprintf("https://github.com/%s/pull/%d", repo, number),
		"author": map[string]any{"login": "dana"}, "repository": map[string]any{"nameWithOwner": repo},
		"createdAt": "2026-11-01T09:00:00Z",
	}
}

// reviewedRow is a row of acme/storefront's from the reviewed search, which
// carries each reviewer's latest review.
func reviewedRow(number int, title string, latest ...any) map[string]any {
	row := searchRow(number, "acme/storefront", title)
	if latest == nil {
		latest = []any{}
	}
	row["latestReviews"] = map[string]any{"nodes": latest}
	return row
}

func review(login, state string) map[string]any {
	return map[string]any{"author": map[string]any{"login": login}, "state": state}
}

// TestFetchSaysWhatEachPullRequestIsToYou, from one request: the queue, the
// re-requests in it, the ones you reviewed without approving, and your own —
// and an approval takes a pull request off the list.
func TestFetchSaysWhatEachPullRequestIsToYou(t *testing.T) {
	gh := &fakeGH{answer: answer("me",
		[]any{
			searchRow(1, "acme/storefront", "a"), searchRow(2, "acme/storefront", "b"),
			// The same number in another repository is another pull request.
			searchRow(2, "acme/checkout-api", "b elsewhere"),
		},
		[]any{searchRow(2, "acme/storefront", "b")},
		[]any{
			reviewedRow(2, "b", review("me", "COMMENTED")),
			reviewedRow(3, "c", review("me", "CHANGES_REQUESTED")),
			reviewedRow(4, "d", review("lee", "APPROVED"), review("me", "COMMENTED")),
			reviewedRow(5, "e", review("me", "APPROVED")),
			reviewedRow(6, "none of mine", review("lee", "CHANGES_REQUESTED")),
		},
		[]any{searchRow(9, "acme/storefront", "mine")},
	)}
	pulls, err := Fetch(gh.run)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range pulls {
		got = append(got, fmt.Sprintf("%s#%d %s", p.Repo, p.Number, p.Kind))
	}
	want := []string{
		"acme/storefront#1 new", "acme/storefront#2 re-request", "acme/checkout-api#2 new",
		"acme/storefront#3 changes", "acme/storefront#4 commented", "acme/storefront#9 yours",
	}
	if strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Errorf("Fetch =\n  %v\nwant\n  %v", got, want)
	}
	if len(gh.asked) != 1 || strings.Join(gh.asked[0][:3], " ") != "api graphql -f" {
		t.Errorf("asked %q, want one GraphQL request for the whole refresh", gh.asked)
	}
}

// TestTheQueryAsksWhatTheAnswerIsReadFrom: the stubs answer by alias whatever
// the query says, so a search renamed on one side and not the other would pass
// every other test and come back empty from GitHub.
func TestTheQueryAsksWhatTheAnswerIsReadFrom(t *testing.T) {
	for alias, qualifiers := range map[string]string{
		"requested": "review-requested:@me state:open type:pr",
		"again":     "review-requested:@me reviewed-by:@me state:open type:pr",
		"reviewed":  "reviewed-by:@me state:open type:pr",
		"mine":      "author:@me state:open type:pr",
	} {
		if want := fmt.Sprintf(`%s: search(type: ISSUE, first: 50, query: "%s")`, alias, qualifiers); !strings.Contains(queueQuery, want) {
			t.Errorf("query has no %s", want)
		}
	}
	for _, want := range []string{"viewer { login }", "...reviews } }", "latestReviews(first: 100)"} {
		if !strings.Contains(queueQuery, want) {
			t.Errorf("query has no %q:\n%s", want, queueQuery)
		}
	}
}

// TestAnythingWrongFailsTheWholeRefresh, since a partial answer would flip
// every re-request back to new.
func TestAnythingWrongFailsTheWholeRefresh(t *testing.T) {
	for name, gh := range map[string]*fakeGH{
		"gh fails":        {fail: "gh api: HTTP 502"},
		"an error":        {answer: map[string]any{"data": answer("me", nil, nil, nil, nil)["data"], "errors": []any{map[string]any{"message": "Something went wrong"}}}},
		"no login":        {answer: answer("", []any{searchRow(1, "acme/storefront", "a")}, nil, nil, nil)},
		"not JSON at all": {answer: "<html>"},
	} {
		if pulls, err := Fetch(gh.run); err == nil {
			t.Errorf("%s: Fetch succeeded with %v", name, pulls)
		}
	}
}

// TestFetchKeepsOnlyPullRequests: a search answers with a union, and anything
// in it that is not a pull request arrives as an empty object.
func TestFetchKeepsOnlyPullRequests(t *testing.T) {
	gh := &fakeGH{answer: answer("me", []any{map[string]any{}, searchRow(1, "acme/storefront", "a")}, nil, nil, nil)}
	pulls, err := Fetch(gh.run)
	if err != nil || len(pulls) != 1 || pulls[0].Number != 1 {
		t.Errorf("Fetch = %+v, %v — want the one pull request alone", pulls, err)
	}
}

// TestFetchStripsWhatATerminalWouldActOn: a title is whatever the pull request's
// author typed, and the picker prints it into a terminal.
func TestFetchStripsWhatATerminalWouldActOn(t *testing.T) {
	gh := &fakeGH{answer: answer("me", []any{searchRow(1, "acme/storefront", "Fix\x1b]8;;https://evil\x1b\\ the\u202e cart\n")}, nil, nil, nil)}
	pulls, err := Fetch(gh.run)
	if err != nil {
		t.Fatal(err)
	}
	if got := pulls[0].Title; got != "Fix]8;;https://evil\\ the cart" {
		t.Errorf("title = %q, want every control and format character gone", got)
	}
}

func TestLoggedInReadsTheLocalLogin(t *testing.T) {
	ok := &fakeGH{}
	if !LoggedIn(ok.run) || strings.Join(ok.asked[0], " ") != "auth token" {
		t.Errorf("LoggedIn asked %v, want true from auth token", ok.asked)
	}
	if LoggedIn((&fakeGH{fail: "gh auth: not logged in"}).run) {
		t.Errorf("LoggedIn = true with no login")
	}
}

func TestGHNamesThePathItSearched(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := GH()
	var missing *MissingGHError
	if !errors.As(err, &missing) || missing.Path != os.Getenv("PATH") || !strings.Contains(err.Error(), "searched "+missing.Path) {
		t.Errorf("GH with no gh = %v, want the PATH it searched", err)
	}
}

// TestGHCarriesGHsOwnSentence: the reason a call failed is gh's to give —
// network, login or rate limit — and the only part worth recording.
func TestGHCarriesGHsOwnSentence(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = ok ]; then echo '[]'; exit 0; fi\necho 'HTTP 401: Bad credentials' >&2\necho 'second line' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	gh, err := GH()
	if err != nil {
		t.Fatal(err)
	}
	if out, err := gh("ok"); err != nil || string(out) != "[]\n" {
		t.Errorf("gh ok = %q, %v", out, err)
	}
	if _, err := gh("search", "prs"); err == nil || err.Error() != "gh search: HTTP 401: Bad credentials" {
		t.Errorf("gh search = %v, want gh's first line", err)
	}
}

func TestOpenRefusesWhatIsNotAWebPage(t *testing.T) {
	for _, url := range []string{"file:///etc/passwd", "/Applications/Calculator.app", "javascript:alert(1)", ""} {
		if Open(url) == nil {
			t.Errorf("Open(%q) went ahead", url)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if err := Open("https://github.com/acme/storefront/pull/1"); err == nil || !strings.Contains(err.Error(), "not on PATH") {
		t.Errorf("Open with no opener = %v, want it named", err)
	}
}
