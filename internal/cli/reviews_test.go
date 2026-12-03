package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jay-snyder/treewright/internal/plugin/reviews"
	"github.com/jay-snyder/treewright/internal/tmux"
)

// The reviews plugin, driven end to end. gh is never the real one: the fixture
// puts a failing stub first on PATH, and a test that wants answers puts stubGH's
// ahead of it. Nothing here asks GitHub anything.

// elsewhereOnGitHub is a repository the cache holds rows for that is not the fixture's,
// which is what every scoping assertion is about.
const elsewhereOnGitHub = "acme/checkout-api"

// fixtureRepo is the owner/name the fixture's own repository answers to, worked
// out from its origin the way the plugin works it out — the origin being a bare
// repository on disk, which has a path's last two components and no GitHub.
func fixtureRepo(t *testing.T, f *fixture) string {
	t.Helper()
	repo := reviews.RepoOf(strings.TrimSpace(f.Git(f.MainDir, "remote", "get-url", "origin")))
	if repo == "" {
		t.Fatalf("the fixture's origin has no owner/name shape")
	}
	return repo
}

// pull is a cache row, opened ageDays ago.
func pull(number int, repo string, kind reviews.Kind, ageDays int) reviews.Pull {
	return reviews.Pull{
		Number:  number,
		Repo:    repo,
		Author:  "dana",
		Title:   fmt.Sprintf("Change number %d", number),
		URL:     fmt.Sprintf("https://github.com/%s/pull/%d", repo, number),
		Created: time.Now().Add(-time.Duration(ageDays) * 24 * time.Hour),
		Kind:    kind,
	}
}

// writeCache writes the plugin's cache as a refresh would have, fetched at the
// given time.
func writeCache(t *testing.T, fetched time.Time, pulls ...reviews.Pull) {
	t.Helper()
	if err := reviews.Save(reviews.Dir(), reviews.Cache{Fetched: fetched, Pulls: pulls}); err != nil {
		t.Fatalf("write the reviews cache: %v", err)
	}
}

// failAt records a run of failed refreshes, one for each reason given, as
// refreshes that failed would have left it — the last of them started at
// started — in place of whatever record there was.
func failAt(t *testing.T, started time.Time, whys ...string) {
	t.Helper()
	dir := reviews.Dir()
	if err := reviews.SaveRecord(dir, reviews.Record{}); err != nil {
		t.Fatal(err)
	}
	for _, why := range whys {
		if err := reviews.RecordStart(dir, started); err != nil {
			t.Fatal(err)
		}
		if err := reviews.RecordFailure(dir, why, started); err != nil {
			t.Fatal(err)
		}
	}
}

// secondaryLimit is the failure the 2026-12-03 incident recorded, as gh's
// first line of it reached the plugin.
const secondaryLimit = "HTTP 403: You have exceeded a secondary rate limit. Please wait a few minutes before you try again. " +
	"For more on scraping GitHub and how it may affect your rights, please review our Terms of Service"

// ghAnswers is what stubGH's gh answers the refresh's one question with: the
// rows each of its four searches finds.
type ghAnswers struct {
	requested, again, reviewed, mine []map[string]any
	// views is each reviewed pull request's latest reviews, by number, which
	// the answer carries on the reviewed search's rows.
	views map[int][]map[string]any
	// fail, when set, is what gh says on stderr to every question but the
	// local login, exiting 1 — GitHub refusing, as the plugin sees it.
	fail string
}

// hit is one row of a search's answer, in the shape GitHub gives it.
func hit(number int, repo string, ageDays int) map[string]any {
	return map[string]any{
		"number":     number,
		"title":      fmt.Sprintf("Change number %d", number),
		"url":        fmt.Sprintf("https://github.com/%s/pull/%d", repo, number),
		"author":     map[string]any{"login": "dana"},
		"repository": map[string]any{"nameWithOwner": repo},
		"createdAt":  time.Now().Add(-time.Duration(ageDays) * 24 * time.Hour).UTC().Format(time.RFC3339),
	}
}

// stubGH puts a gh first on PATH that answers the refresh's GraphQL question
// from a file, as the real one would answer it from GitHub, and logs every call
// it was asked. It is a POSIX sh script, since it runs on both CI platforms.
func stubGH(t *testing.T, a ghAnswers) (calls string) {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, v any) {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	nodes := func(rows []map[string]any) map[string]any {
		if rows == nil {
			rows = []map[string]any{}
		}
		return map[string]any{"nodes": rows}
	}
	reviewed := make([]map[string]any, 0, len(a.reviewed))
	for _, row := range a.reviewed {
		number, _ := row["number"].(int)
		latest := a.views[number]
		if latest == nil {
			latest = []map[string]any{}
		}
		withReviews := maps.Clone(row)
		withReviews["latestReviews"] = map[string]any{"nodes": latest}
		reviewed = append(reviewed, withReviews)
	}
	write("graphql.json", map[string]any{"data": map[string]any{
		"viewer":    map[string]any{"login": "me"},
		"requested": nodes(a.requested),
		"again":     nodes(a.again),
		"reviewed":  nodes(reviewed),
		"mine":      nodes(a.mine),
	}})
	if err := os.WriteFile(filepath.Join(dir, "fail"), []byte(a.fail), 0o644); err != nil {
		t.Fatal(err)
	}

	calls = filepath.Join(dir, "calls")
	script := `#!/bin/sh
d='` + dir + `'
echo "$1 $2" >> "$d/calls"
if [ "$*" != "auth token" ] && [ -s "$d/fail" ]; then cat "$d/fail" >&2; exit 1; fi
case "$1 $2" in
  "auth token") echo not-a-real-token ;;
  "api graphql") cat "$d/graphql.json" ;;
  *) echo "gh stub: nothing to say to: $*" >&2; exit 1 ;;
esac
`
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

// hideGH rebuilds PATH with what the plugin needs except gh — git, sh, and tmux
// where there is one — so the missing-dependency path can be driven on a machine
// that has gh installed, which is most of them.
func hideGH(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"git", "sh", "tmux", "claude"} {
		resolved, err := exec.LookPath(tool)
		if err != nil {
			continue
		}
		if err := os.Symlink(resolved, filepath.Join(dir, tool)); err != nil {
			t.Fatalf("link %s: %v", tool, err)
		}
	}
	t.Setenv("PATH", dir)
}

// ---- the pill --------------------------------------------------------------

// TestThePillShowsOnlyThePanesFreshRequests: one cache holds every repository,
// and the pill is one repository's fresh requests out of it — never another
// repository's, never a stale one, and never your own pull request, which the
// picker offers and the pill does not.
func TestThePillShowsOnlyThePanesFreshRequests(t *testing.T) {
	f := newFixture(t, "")
	repo := fixtureRepo(t, f)
	writeCache(t, time.Now(),
		pull(11, repo, reviews.New, 1),
		pull(12, repo, reviews.Again, 2),
		pull(13, repo, reviews.Changes, 30),
		pull(14, repo, reviews.Yours, 1),
		pull(21, elsewhereOnGitHub, reviews.New, 1),
	)

	// From a subdirectory, which is where a pane usually is.
	sub := filepath.Join(f.MainDir, "src")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	r := f.exec("reviews", "segment", "-d", sub)
	if r.err != nil {
		t.Fatalf("segment: %v\n%s", r.err, r.both())
	}
	for _, want := range []string{"#[reverse] PR", "#[range=user|tw-pr-11]#11#[norange]", "tw-pr-12]#[underscore]#12"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("pill = %q, want it to hold %q", r.stdout, want)
		}
	}
	for _, unwanted := range []string{"tw-pr-13", "tw-pr-14", "tw-pr-21"} {
		if strings.Contains(r.stdout, unwanted) {
			t.Errorf("pill = %q, want no %s", r.stdout, unwanted)
		}
	}
	if strings.HasSuffix(r.stdout, "\n") {
		t.Errorf("pill = %q, want no newline: tmux draws the job's output as it stands", r.stdout)
	}
}

// TestThePillOfAWorktreeIsItsRepositorys: a worktree answers with its main
// checkout's repository, so every window in a repository's session draws the
// same pill.
func TestThePillOfAWorktreeIsItsRepositorys(t *testing.T) {
	f := newFixture(t, "")
	writeCache(t, time.Now(), pull(11, fixtureRepo(t, f), reviews.New, 1))
	wt := f.DirFor("eng-1")
	f.Git(f.MainDir, "worktree", "add", "-b", "john/eng-1", wt)

	r := f.exec("reviews", "segment", "--dir", wt)
	if !strings.Contains(r.stdout, "tw-pr-11") {
		t.Errorf("pill from a worktree = %q, want its repository's #11\n%s", r.stdout, r.stderr)
	}
}

// TestThePillIsEmptyOutsideARegisteredRepository is the single-config trap. With
// one config registered, ordinary resolution answers with it from any directory,
// so a pane in a scratch directory would have drawn this repository's pill.
func TestThePillIsEmptyOutsideARegisteredRepository(t *testing.T) {
	f := newFixture(t, "")
	writeCache(t, time.Now(), pull(11, fixtureRepo(t, f), reviews.New, 1))

	elsewhere := t.TempDir()
	r := f.exec("reviews", "segment", "-d", elsewhere)
	if r.err != nil || r.stdout != "" {
		t.Errorf("segment outside every repository = %q, %v — want nothing at all, and no failure", r.stdout, r.err)
	}

	// And a git repository nobody registered is outside just the same.
	gitDir := t.TempDir()
	f.Git(gitDir, "init", "-q")
	if r := f.exec("reviews", "segment", "-d", gitDir); r.stdout != "" {
		t.Errorf("segment in an unregistered repository = %q, want nothing", r.stdout)
	}
}

// TestThePillIsEmptyWhileNothingIsWaiting: an empty queue leaves the status line
// exactly as it was, frame and all.
func TestThePillIsEmptyWhileNothingIsWaiting(t *testing.T) {
	f := newFixture(t, "")
	writeCache(t, time.Now(), pull(21, elsewhereOnGitHub, reviews.New, 1), pull(14, fixtureRepo(t, f), reviews.Yours, 1))

	if r := f.exec("reviews", "segment", "-d", f.MainDir); r.stdout != "" || r.err != nil {
		t.Errorf("segment = %q, %v — want nothing while nothing is waiting here", r.stdout, r.err)
	}
}

// TestThePillTakesAStyleAndALabel: the look is the person's. A style that would
// close the pill's #[...] early is refused rather than drawn as stray text.
func TestThePillTakesAStyleAndALabel(t *testing.T) {
	f := newFixture(t, "")
	writeCache(t, time.Now(), pull(11, fixtureRepo(t, f), reviews.Changes, 1))

	r := f.exec("reviews", "segment", "-d", f.MainDir, "--style", "fg=black,bg=red,bold", "--label=GH")
	if !strings.HasPrefix(r.stdout, "#[fg=black,bg=red,bold] GH ") {
		t.Errorf("pill = %q, want the style and the label in front", r.stdout)
	}
	if !strings.Contains(r.stdout, "#[dim]#11#[norange]#[default,fg=black,bg=red,bold]") {
		t.Errorf("pill = %q, want the kind's attribute reset to the pill's own style after it", r.stdout)
	}
	if r := f.exec("reviews", "segment", "-d", f.MainDir, "--label", ""); !strings.HasPrefix(r.stdout, "#[reverse]  #[range") {
		t.Errorf("pill with an empty label = %q, want the numbers alone rather than the default label", r.stdout)
	}

	r = f.exec("reviews", "segment", "--style", "fg=red]x")
	if r.err == nil || !strings.Contains(r.stderr, "bracket") {
		t.Errorf("a style with a bracket in it = %v\n%s, want it refused", r.err, r.stderr)
	}
}

// TestAnOldCacheIsRefreshedInTheBackground: the pill is drawn from the cache it
// has, at once, and a refresh started beside it lands for the next redraw. The
// refresh is this test binary re-run as treewright — see TestMain.
func TestAnOldCacheIsRefreshedInTheBackground(t *testing.T) {
	f := newFixture(t, "")
	repo := fixtureRepo(t, f)
	writeCache(t, time.Now().Add(-time.Hour), pull(11, repo, reviews.New, 1))
	stubGH(t, ghAnswers{requested: []map[string]any{hit(31, repo, 1)}})

	r := f.exec("reviews", "segment", "-d", f.MainDir)
	if !strings.Contains(r.stdout, "tw-pr-11") {
		t.Errorf("pill = %q, want the old cache drawn while the refresh runs", r.stdout)
	}

	started := time.Now()
	deadline := started.Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if c := reviews.Load(reviews.Dir()); c.Fetched.After(started) && !reviews.Locked(reviews.Dir()) {
			if len(c.Pulls) != 1 || c.Pulls[0].Number != 31 {
				t.Errorf("refreshed cache = %+v, want #31 alone", c.Pulls)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no background refresh landed in the cache (last failure: %q)", reviews.LoadRecord(reviews.Dir()).Why)
}

// TestAFreshCacheStartsNoRefresh: the status line asks GitHub nothing while the
// cache is younger than five minutes, however often it redraws.
func TestAFreshCacheStartsNoRefresh(t *testing.T) {
	f := newFixture(t, "")
	writeCache(t, time.Now(), pull(11, fixtureRepo(t, f), reviews.New, 1))
	calls := stubGH(t, ghAnswers{})

	for range 3 {
		f.exec("reviews", "segment", "-d", f.MainDir)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(calls); err == nil {
		body, _ := os.ReadFile(calls)
		t.Errorf("gh was asked %q with a fresh cache, want nothing", body)
	}
}

// ---- refreshing ------------------------------------------------------------

// TestARefreshSaysWhatEachPullRequestIsToYou: the queue, the re-requests in it,
// the ones you reviewed without approving, and your own — and an approval takes
// a pull request off the list.
func TestARefreshSaysWhatEachPullRequestIsToYou(t *testing.T) {
	f := newFixture(t, "")
	repo := fixtureRepo(t, f)
	stubGH(t, ghAnswers{
		requested: []map[string]any{hit(1, repo, 1), hit(2, repo, 2)},
		again:     []map[string]any{hit(2, repo, 2)},
		reviewed:  []map[string]any{hit(2, repo, 2), hit(3, repo, 3), hit(4, elsewhereOnGitHub, 4), hit(5, repo, 5)},
		mine:      []map[string]any{hit(6, repo, 6)},
		views: map[int][]map[string]any{
			3: {{"author": map[string]any{"login": "me"}, "state": "CHANGES_REQUESTED"}},
			4: {{"author": map[string]any{"login": "lee"}, "state": "APPROVED"}, {"author": map[string]any{"login": "me"}, "state": "COMMENTED"}},
			5: {{"author": map[string]any{"login": "me"}, "state": "APPROVED"}},
		},
	})

	r := f.exec("reviews", "refresh")
	if r.err != nil {
		t.Fatalf("refresh: %v\n%s", r.err, r.both())
	}
	if !strings.Contains(r.stderr, "cached 5 pull requests across 2 repositories") {
		t.Errorf("stderr = %q, want a count of what was cached", r.stderr)
	}
	if r.stdout != "" {
		t.Errorf("stdout = %q, want nothing", r.stdout)
	}

	kinds := map[int]reviews.Kind{}
	for _, p := range reviews.Load(reviews.Dir()).Pulls {
		kinds[p.Number] = p.Kind
	}
	want := map[int]reviews.Kind{1: reviews.New, 2: reviews.Again, 3: reviews.Changes, 4: reviews.Commented, 6: reviews.Yours}
	if fmt.Sprint(kinds) != fmt.Sprint(want) {
		t.Errorf("kinds = %v, want %v — and #5, approved, gone", kinds, want)
	}
}

// TestAFailedRefreshKeepsTheCacheItHad: a search that fails leaves the previous
// list in place rather than writing part of a new one, and says why — to the
// person who typed it, and on disk for the picker and doctor.
func TestAFailedRefreshKeepsTheCacheItHad(t *testing.T) {
	f := newFixture(t, "")
	writeCache(t, time.Now().Add(-time.Hour), pull(11, fixtureRepo(t, f), reviews.New, 1))

	r := f.exec("reviews", "refresh") // the fixture's gh, which fails
	if r.err == nil || !strings.Contains(r.err.Error(), "gh is stubbed out in this test") {
		t.Fatalf("refresh with a failing gh = %v, want gh's own sentence", r.err)
	}
	if c := reviews.Load(reviews.Dir()); len(c.Pulls) != 1 || c.Pulls[0].Number != 11 {
		t.Errorf("cache after a failed refresh = %+v, want the old one untouched", c.Pulls)
	}
	if rec := reviews.LoadRecord(reviews.Dir()); !rec.Failing() || !strings.Contains(rec.Why, "stubbed out") {
		t.Errorf("recorded failure = %+v — want gh's sentence kept", rec)
	}

	// And the next refresh that works forgets it.
	stubGH(t, ghAnswers{})
	f.mustRun("reviews", "refresh")
	if rec := reviews.LoadRecord(reviews.Dir()); rec.Failing() {
		t.Errorf("a failure %q survived a refresh that worked", rec.Why)
	}
}

// TestARefreshWithoutGHNamesThePathItSearched: the status line runs in the tmux
// server's environment, so where gh was looked for is the part of the failure
// worth reading.
func TestARefreshWithoutGHNamesThePathItSearched(t *testing.T) {
	f := newFixture(t, "")
	hideGH(t)

	r := f.exec("reviews", "refresh")
	if r.err == nil {
		t.Fatalf("refresh with no gh succeeded\n%s", r.both())
	}
	msg := r.err.Error()
	for _, want := range []string{"gh, the GitHub CLI, is not on PATH", "searched " + os.Getenv("PATH"), "https://cli.github.com"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error = %q, want it to say %q", msg, want)
		}
	}
	if rec := reviews.LoadRecord(reviews.Dir()); !rec.Failing() || !strings.Contains(rec.Why, "not on PATH") {
		t.Errorf("recorded failure = %q, want it kept for the picker and doctor", rec.Why)
	}
}

// TestASecondRefreshDefersToTheOneRunning: one refresh at a time, however many
// status lines noticed the cache was old at once.
func TestASecondRefreshDefersToTheOneRunning(t *testing.T) {
	f := newFixture(t, "")
	calls := stubGH(t, ghAnswers{})
	release, err := reviews.Lock(reviews.Dir())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	r := f.exec("reviews", "refresh")
	if r.err != nil || !strings.Contains(r.stderr, "a refresh is already running") {
		t.Errorf("refresh beside a running one = %v\n%s, want it to say so and succeed", r.err, r.stderr)
	}
	if _, err := os.Stat(calls); err == nil {
		t.Errorf("gh was asked something while another refresh held the lock")
	}
}

// ---- spacing the refreshes -------------------------------------------------

// asked reports whether the stub gh was asked anything, waiting a moment first
// for a background refresh that might have been started — which is the thing
// a test of "starts nothing" has to give a chance to happen.
func asked(t *testing.T, calls string) bool {
	t.Helper()
	time.Sleep(300 * time.Millisecond)
	_, err := os.Stat(calls)
	return err == nil
}

// TestAFailedRefreshStartsNoOtherWithinItsInterval is the incident. A failure
// left the cache as old as it was, so every status-line redraw — every ten
// seconds, on each of three clients — started another, until GitHub's
// secondary rate limit refused them. The interval runs from the last refresh
// started, whatever became of it.
func TestAFailedRefreshStartsNoOtherWithinItsInterval(t *testing.T) {
	f := newFixture(t, "")
	writeCache(t, time.Now().Add(-time.Hour), pull(11, fixtureRepo(t, f), reviews.New, 1))
	if r := f.exec("reviews", "refresh"); r.err == nil { // the fixture's gh, which fails
		t.Fatalf("refresh with a failing gh succeeded\n%s", r.both())
	}

	calls := stubGH(t, ghAnswers{})
	for range 3 {
		if r := f.exec("reviews", "segment", "-d", f.MainDir); !strings.Contains(r.stdout, "tw-pr-11") {
			t.Errorf("pill = %q, want the old cache drawn as it was", r.stdout)
		}
	}
	if asked(t, calls) {
		body, _ := os.ReadFile(calls)
		t.Errorf("gh was asked %q within five minutes of a failed refresh", body)
	}

	// And the refresh the segment would start asks for itself under the lock,
	// for the one started before the failure was recorded.
	r := f.exec("reviews", "refresh", "--if-due")
	if r.err != nil || !strings.Contains(flat(r.stderr), "no refresh is due yet next try in 5 minutes") {
		t.Errorf("refresh --if-due after a failure = %v\n%s, want it to say when the next is due and ask nothing", r.err, r.stderr)
	}
	if asked(t, calls) {
		t.Errorf("refresh --if-due asked gh within the interval")
	}
}

// TestFailuresInARowWidenTheGap: ten minutes after the second, which is not
// yet at nine and is at eleven.
func TestFailuresInARowWidenTheGap(t *testing.T) {
	f := newFixture(t, "")
	writeCache(t, time.Now().Add(-time.Hour))
	calls := stubGH(t, ghAnswers{})

	failAt(t, time.Now().Add(-9*time.Minute), "gh search: could not resolve host", "gh search: could not resolve host")
	r := f.exec("reviews", "refresh", "--if-due")
	if !strings.Contains(flat(r.stderr), "next try in 1 minute, after 2 failures in a row") || asked(t, calls) {
		t.Errorf("nine minutes after the second failure = %s, want a minute still to wait and gh not asked", r.stderr)
	}

	failAt(t, time.Now().Add(-11*time.Minute), "gh search: could not resolve host", "gh search: could not resolve host")
	f.mustRun("reviews", "refresh", "--if-due")
	if !asked(t, calls) {
		t.Errorf("eleven minutes after the second failure, refresh --if-due asked gh nothing")
	}
}

// TestARateLimitWaitsHalfAnHour: the failure is said plainly, with when the
// next automatic try is, and nothing automatic asks again before then.
func TestARateLimitWaitsHalfAnHour(t *testing.T) {
	f := newFixture(t, "")
	writeCache(t, time.Now().Add(-time.Hour))
	stubGH(t, ghAnswers{fail: secondaryLimit})

	r := f.exec("reviews", "refresh")
	if r.err == nil {
		t.Fatalf("refresh refused by a rate limit succeeded\n%s", r.both())
	}
	msg := flat(r.err.Error())
	for _, want := range []string{
		"the refresh was rate-limited by GitHub",
		"secondary rate limit",
		"next try in 30 minutes, waiting out the rate limit",
		"asking again before then can extend the limit",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error = %q, want %q", msg, want)
		}
	}

	calls := stubGH(t, ghAnswers{})
	rec := reviews.LoadRecord(reviews.Dir())
	rec.Started = time.Now().Add(-25 * time.Minute)
	if err := reviews.SaveRecord(reviews.Dir(), rec); err != nil {
		t.Fatal(err)
	}
	f.exec("reviews", "segment", "-d", f.MainDir)
	if r := f.exec("reviews", "refresh", "--if-due"); asked(t, calls) || !strings.Contains(flat(r.stderr), "in 5 minutes, waiting out") {
		t.Errorf("twenty-five minutes after a rate limit = %s, want five more to wait and gh not asked", r.stderr)
	}
}

// TestASuccessEndsTheBackoff: after an hour's wait, the next refresh that
// works puts the gap back to five minutes.
func TestASuccessEndsTheBackoff(t *testing.T) {
	f := newFixture(t, "")
	stubGH(t, ghAnswers{})
	failAt(t, time.Now().Add(-61*time.Minute), secondaryLimit, secondaryLimit, secondaryLimit)

	f.mustRun("reviews", "refresh", "--if-due")
	rec := reviews.LoadRecord(reviews.Dir())
	if rec.Failing() || rec.RateLimited || rec.Wait() != reviews.MaxAge {
		t.Errorf("record after a refresh that worked = %+v, want no failures and a five-minute gap", rec)
	}
	if r := f.exec("reviews", "refresh", "--if-due"); !strings.Contains(flat(r.stderr), "next try in 5 minutes") {
		t.Errorf("refresh --if-due straight after one that worked = %s, want five minutes to wait", r.stderr)
	}
}

// TestARefreshTypedByHandAsksWhateverTheBackoff: a person asking is a request,
// not a retry — and if GitHub is still limiting, they are told so.
func TestARefreshTypedByHandAsksWhateverTheBackoff(t *testing.T) {
	f := newFixture(t, "")
	failAt(t, time.Now(), secondaryLimit)
	calls := stubGH(t, ghAnswers{fail: secondaryLimit})

	r := f.exec("reviews", "refresh")
	if !asked(t, calls) {
		t.Errorf("a refresh typed inside a rate limit's wait asked gh nothing")
	}
	if r.err == nil || !strings.Contains(flat(r.err.Error()), "rate-limited by GitHub") {
		t.Errorf("refresh still limited = %v, want it to say so", r.err)
	}
	// Two in a row now: the next waits the hour.
	if rec := reviews.LoadRecord(reviews.Dir()); rec.Failures != 2 || rec.Wait() != time.Hour {
		t.Errorf("record after a second rate limit = %+v, want an hour's wait", rec)
	}
}

// TestThePickerWaitsOutARateLimitWithNothingCached: opening the picker is a
// request too, but opened and reopened on an empty list while GitHub is
// limiting it would be the retry loop by hand. An ordinary failure is asked
// again.
func TestThePickerWaitsOutARateLimitWithNothingCached(t *testing.T) {
	f := newFixture(t, "")
	calls := stubGH(t, ghAnswers{requested: []map[string]any{hit(21, elsewhereOnGitHub, 1)}})

	failAt(t, time.Now().Add(-10*time.Minute), secondaryLimit)
	r := f.exec("reviews")
	if r.err == nil {
		t.Fatalf("picker with nothing cached inside a rate limit's wait succeeded\n%s", r.both())
	}
	msg := flat(r.err.Error())
	for _, want := range []string{"nothing is cached yet, and the last refresh was rate-limited by GitHub", "next try in 20 minutes"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error = %q, want %q", msg, want)
		}
	}
	if asked(t, calls) {
		t.Errorf("the picker asked gh inside a rate limit's wait")
	}

	failAt(t, time.Now(), "gh search: could not resolve host")
	if r := f.exec("reviews"); r.err != nil || !asked(t, calls) {
		t.Errorf("picker with nothing cached after an ordinary failure = %v, want GitHub asked again\n%s", r.err, r.stderr)
	}
}

// TestThePopupMakesRoomForAFailure: the warning above the table, and with no
// rows the warning or the refusal on its own, which is wider than the popup an
// empty queue gets.
func TestThePopupMakesRoomForAFailure(t *testing.T) {
	f := newFixture(t, "")
	repo := fixtureRepo(t, f)
	failAt(t, time.Now(), secondaryLimit)
	if w, h := reviewsPopupSize(); w < 80 || h < 9 {
		t.Errorf("popup for a failure and no rows = %dx%d, want room for the refusal", w, h)
	}
	writeCache(t, time.Now(), pull(1, repo, reviews.New, 1))
	_, failing := reviewsPopupSize()
	if err := reviews.RecordSuccess(reviews.Dir()); err != nil {
		t.Fatal(err)
	}
	if _, ok := reviewsPopupSize(); failing != ok+5 {
		t.Errorf("popup height with a failure = %d, without = %d, want five lines more for the warning", failing, ok)
	}
}

// ---- the click -------------------------------------------------------------

// stubOpener puts open and xdg-open first on PATH, each writing the URL it was
// handed to a file rather than launching a browser.
func stubOpener(t *testing.T) (opened string) {
	t.Helper()
	bin := t.TempDir()
	opened = filepath.Join(t.TempDir(), "opened")
	script := "#!/bin/sh\nprintf '%s\\n' \"$1\" >> '" + opened + "'\n"
	for _, name := range []string{"open", "xdg-open"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return opened
}

// TestAClickOpensThePullRequestThePillDrew: the range carries only the number,
// so the repository comes from the clicking pane — and of two rows for one pull
// request, the one the pill drew, never your own.
func TestAClickOpensThePullRequestThePillDrew(t *testing.T) {
	f := newFixture(t, "")
	repo := fixtureRepo(t, f)
	writeCache(t, time.Now(),
		pull(21, elsewhereOnGitHub, reviews.New, 1),
		pull(21, repo, reviews.Yours, 1),
		pull(21, repo, reviews.Again, 1),
	)
	opened := stubOpener(t)

	r := f.exec("reviews", "click", "-d", f.MainDir, "tw-pr-21")
	if r.err != nil {
		t.Fatalf("click: %v\n%s", r.err, r.both())
	}
	waitForContent(t, opened, "https://github.com/"+repo+"/pull/21\n", "the click")
}

// TestAClickFromOutsideFallsBackToTheNumber covers a pane that has left the
// repository its pill was drawn for.
func TestAClickFromOutsideFallsBackToTheNumber(t *testing.T) {
	f := newFixture(t, "")
	writeCache(t, time.Now(), pull(21, elsewhereOnGitHub, reviews.New, 1))
	opened := stubOpener(t)

	f.mustRun("reviews", "click", "-d", t.TempDir(), "tw-pr-21")
	waitForContent(t, opened, "https://github.com/"+elsewhereOnGitHub+"/pull/21", "the click")
}

// TestAClickThatMissesSucceeds: tmux puts a failing binding's exit status over
// the status line, which is what a click on a number that has left the cache
// would otherwise look like.
func TestAClickThatMissesSucceeds(t *testing.T) {
	f := newFixture(t, "")
	writeCache(t, time.Now(), pull(21, fixtureRepo(t, f), reviews.New, 1))
	opened := stubOpener(t)

	for _, rangeName := range []string{"tw-pr-99", "window|3", "tw-pr-", "tw-pr-021", ""} {
		if r := f.exec("reviews", "click", "-d", f.MainDir, rangeName); r.err != nil {
			t.Errorf("click on %q = %v, want exit 0", rangeName, r.err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if body, err := os.ReadFile(opened); err == nil {
		t.Errorf("a missed click opened %q", body)
	}
}

// ---- the picker and its handoff --------------------------------------------

// TestThePickerSaysWhenNothingIsWaiting, rather than showing an empty menu.
func TestThePickerSaysWhenNothingIsWaiting(t *testing.T) {
	f := newFixture(t, "")
	writeCache(t, time.Now(), pull(21, elsewhereOnGitHub, reviews.New, 1))

	r := f.exec("reviews")
	if r.err != nil {
		t.Fatalf("reviews: %v\n%s", r.err, r.both())
	}
	if !strings.Contains(r.stderr, "no pull requests waiting on you in proj") {
		t.Errorf("stderr = %q, want it to say nothing is waiting here", r.stderr)
	}
}

// TestThePickerOutsideARegisteredRepositorySaysSo, and how to name one.
func TestThePickerOutsideARegisteredRepositorySaysSo(t *testing.T) {
	f := newFixture(t, "")
	r := f.exec("reviews", "--dir", t.TempDir())
	if r.err == nil {
		t.Fatalf("picker outside every repository succeeded\n%s", r.both())
	}
	msg := flat(r.err.Error())
	for _, want := range []string{"not in a repository treewright manages", "--repo"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error = %q, want %q", msg, want)
		}
	}
}

// TestThePickerAsksGitHubWhenThereIsNoCacheYet: somebody who bound the key and
// never placed the pill would otherwise have nothing to pick from, ever.
func TestThePickerAsksGitHubWhenThereIsNoCacheYet(t *testing.T) {
	f := newFixture(t, "")
	stubGH(t, ghAnswers{requested: []map[string]any{hit(21, elsewhereOnGitHub, 1)}})

	r := f.exec("reviews", "--repo", "proj")
	if r.err != nil {
		t.Fatalf("reviews: %v\n%s", r.err, r.both())
	}
	if !strings.Contains(r.stderr, "asking GitHub") || !strings.Contains(r.stderr, "no pull requests waiting on you in proj") {
		t.Errorf("stderr = %q, want GitHub asked and the answer given", r.stderr)
	}
	if c := reviews.Load(reviews.Dir()); len(c.Pulls) != 1 {
		t.Errorf("cache = %+v, want what GitHub said written down", c.Pulls)
	}
}

// TestThePickerRefusesWithoutGH, in one sentence naming what is missing, when it
// has nothing cached to show instead.
func TestThePickerRefusesWithoutGH(t *testing.T) {
	f := newFixture(t, "")
	hideGH(t)
	r := f.exec("reviews")
	if r.err == nil || !strings.Contains(r.err.Error(), "gh, the GitHub CLI, is not on PATH") {
		t.Errorf("picker with no gh and no cache = %v, want the missing dependency named", r.err)
	}
}

// TestThePickerSaysWhenItsListIsOld: a refresh the status line started has
// nobody waiting on it, so its failure is said by the first thing somebody
// opens.
func TestThePickerSaysWhenItsListIsOld(t *testing.T) {
	f := newFixture(t, "")
	writeCache(t, time.Now().Add(-3*time.Hour), pull(21, elsewhereOnGitHub, reviews.New, 1))
	failAt(t, time.Now().Add(-2*time.Minute), "gh search: could not resolve host", "gh search: could not resolve host")
	// A lock, so the picker starts no refresh of its own to race the assertion.
	release, err := reviews.Lock(reviews.Dir())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	r := f.exec("reviews")
	got := flat(r.stderr)
	for _, want := range []string{
		"warning: the last refresh failed", "fetched 3 hours ago", "could not resolve host",
		// Ten minutes after the second failure in a row began, two minutes ago.
		"next try in 8 minutes, after 2 failures in a row",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("stderr = %q, want %q", got, want)
		}
	}
}

// TestReviewingAPullRequestOpensAWindowOfItsOwn: review-<number>, titled
// "review: <number>", its agent started on the repository's review_prompt — the
// handoff the picker makes once a row is chosen.
func TestReviewingAPullRequestOpensAWindowOfItsOwn(t *testing.T) {
	requireTmux(t)
	marker := filepath.Join(t.TempDir(), "prompt")
	f := newFixture(t, "command = \"printf %s {prompt} > "+marker+"; sleep 300\"\n")
	cfg, err := resolveConfig("")
	if err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	env := &Env{Argv0: "tw", Stdout: &out, Stderr: &errOut}
	if err := reviewInWindow(env, cfg, "", pull(42, fixtureRepo(t, f), reviews.New, 1)); err != nil {
		t.Fatalf("review: %v\n%s", err, errOut.String())
	}
	waitForContent(t, marker, "review pull request #42", "the review window's agent")
	if got := windowsIn(t, "proj"); !slices.Contains(got, "review: 42") {
		t.Errorf("windows = %v, want one titled \"review: 42\"", got)
	}
	if _, ok := tmux.Scratch("proj")["review-42"]; !ok {
		t.Errorf("no scratch session review-42 — the review should be one, reachable by name")
	}
}

// TestAReviewPromptOfTheRepositorysOwnIsWhatIsTyped: a repository whose agent
// has a command for reviewing says so in its config.
func TestAReviewPromptOfTheRepositorysOwnIsWhatIsTyped(t *testing.T) {
	requireTmux(t)
	marker := filepath.Join(t.TempDir(), "prompt")
	f := newFixture(t, "command = \"printf %s {prompt} > "+marker+"; sleep 300\"\nreview_prompt = '/review {number} carefully'\n")
	cfg, err := resolveConfig("")
	if err != nil {
		t.Fatal(err)
	}
	env := &Env{Argv0: "tw", Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	if err := reviewInWindow(env, cfg, "proj", pull(7, fixtureRepo(t, f), reviews.New, 1)); err != nil {
		t.Fatal(err)
	}
	waitForContent(t, marker, "/review 7 carefully", "the review window's agent")
}

// TestTheReviewTableCutsTitlesToFit: a title that wrapped would break the one
// row per pull request the picker numbers.
func TestTheReviewTableCutsTitlesToFit(t *testing.T) {
	now := time.Now()
	long := pull(1, elsewhereOnGitHub, reviews.Again, 20)
	long.Title = strings.Repeat("a long title ", 10)
	table := reviewTable([]reviews.Pull{long, pull(2, elsewhereOnGitHub, reviews.New, 0)}, now, 20)
	header, rows := table.Lines(false)
	if !strings.HasPrefix(header, "PR  AGE") || !strings.Contains(header, "KIND") {
		t.Errorf("header = %q", header)
	}
	if !strings.HasSuffix(rows[0], "…") || strings.Contains(rows[0], strings.Repeat("a long title ", 3)) {
		t.Errorf("row = %q, want the title cut to twenty columns", rows[0])
	}
	for _, want := range []string{"#1", "2w ago", "dana", "re-request"} {
		if !strings.Contains(rows[0], want) {
			t.Errorf("row = %q, want %q", rows[0], want)
		}
	}
	if !strings.Contains(rows[1], "today") {
		t.Errorf("row = %q, want a pull request opened today to say so", rows[1])
	}
}

// TestThePopupIsSizedToTheQueue: tmux fixes a popup's size when it opens, so the
// size is worked out from the cache first, as the worktree picker's is from the
// worktrees — and capped, titles being cut rather than the popup grown.
func TestThePopupIsSizedToTheQueue(t *testing.T) {
	f := newFixture(t, "")
	repo := fixtureRepo(t, f)

	if w, h := reviewsPopupSize(); w != 64 || h != 4 {
		t.Errorf("empty queue popup = %dx%d, want 64x4 for its one sentence", w, h)
	}

	writeCache(t, time.Now(), pull(1, repo, reviews.New, 1), pull(2, repo, reviews.Yours, 3))
	w, h := reviewsPopupSize()
	table := reviewTable([]reviews.Pull{pull(1, repo, reviews.New, 1), pull(2, repo, reviews.Yours, 3)}, time.Now(), 0)
	_, rows := table.Lines(false)
	widest := 0
	for _, row := range rows {
		widest = max(widest, len(row))
	}
	if w < widest+pickerIndexWidth(2)+2 || w > 110 {
		t.Errorf("popup width = %d, want room for a %d-column row and its index, and no more than 110", w, widest)
	}
	if h != 1+2+1+1+2 {
		t.Errorf("popup height = %d, want a header, two rows, a gap, the prompt and the border", h)
	}

	// Through sizeFor, which is what `popup reviews` asks.
	if sw, sh := sizeFor(&Env{Argv0: "tw"}, "", "reviews"); sw != w || sh != h {
		t.Errorf("sizeFor(reviews) = %dx%d, want the plugin's own %dx%d", sw, sh, w, h)
	}
}

// ---- invocations -----------------------------------------------------------

// TestReviewsRefusesWhatItsSubcommandDoesNotTake: one flag list for the whole
// command, so help can document it in one place — and each sub-command says
// when it was handed one of the others'.
func TestReviewsRefusesWhatItsSubcommandDoesNotTake(t *testing.T) {
	f := newFixture(t, "")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"reviews", "--style", "bold"}, `--style is for "reviews segment"`},
		{[]string{"reviews", "--repo", "proj", "--dir", "."}, "not both"},
		{[]string{"reviews", "segment", "--repo", "proj"}, "segment takes --dir"},
		{[]string{"reviews", "click", "--label", "x", "tw-pr-1"}, "click takes only --dir"},
		{[]string{"reviews", "refresh", "-d", "."}, "refresh takes only --if-due"},
		{[]string{"reviews", "--if-due"}, `--if-due is for "reviews refresh"`},
		{[]string{"reviews", "segment", "--if-due"}, "segment takes --dir"},
		{[]string{"reviews", "click", "--if-due", "tw-pr-1"}, "click takes only --dir"},
		{[]string{"reviews", "refresh", "now"}, `unexpected argument "now"`},
		{[]string{"reviews", "segment", "extra"}, `unexpected argument "extra"`},
		{[]string{"reviews", "pill"}, `no sub-command "pill"`},
	} {
		r := f.exec(tc.args...)
		if r.err == nil || !strings.Contains(r.stderr, tc.want) {
			t.Errorf("%v = %v\n%s\nwant a usage error saying %q", tc.args, r.err, r.stderr, tc.want)
		}
	}
}

// TestPluginsAreListedUnderTheirOwnHeading: the first screen of help is still
// the worktree tool.
func TestPluginsAreListedUnderTheirOwnHeading(t *testing.T) {
	f := newFixture(t, "")
	out := f.mustRun("help")
	heading := strings.Index(out, "\nplugins")
	reviewsAt := strings.Index(out, "\n  reviews ")
	versionAt := strings.Index(out, "\n  version ")
	if heading < 0 || reviewsAt < heading || versionAt > heading {
		t.Errorf("help = %q\nwant reviews under a plugins heading, after every core command", out)
	}
}

// TestReviewsCompletesItsSubcommands from the list cli owns, rather than three
// copies in three shims.
func TestReviewsCompletesItsSubcommands(t *testing.T) {
	f := newFixture(t, "")
	if got := f.mustRun("__complete", "reviews"); got != "segment\nclick\nrefresh\n" {
		t.Errorf("completion = %q", got)
	}
}

// ---- doctor ----------------------------------------------------------------

// TestDoctorSaysNothingAboutAPluginNobodyUsed: no section, and no finding about
// a gh nobody needed.
func TestDoctorSaysNothingAboutAPluginNobodyUsed(t *testing.T) {
	f := newFixture(t, "command = 'true'\nresume_command = 'true'\n")
	for _, fi := range findings(t, f) {
		if strings.HasPrefix(fi.detail, "reviews:") {
			t.Errorf("doctor reported %q for a plugin nobody opted into", fi.detail)
		}
	}
}

// TestDoctorReportsThePluginOnceUsed: gh, its login, and how the last refresh
// went — read from disk, so an offline laptop gets no network call made for it.
func TestDoctorReportsThePluginOnceUsed(t *testing.T) {
	f := newFixture(t, "command = 'true'\nresume_command = 'true'\n")
	stubGH(t, ghAnswers{})
	writeCache(t, time.Now().Add(-2*time.Minute), pull(1, elsewhereOnGitHub, reviews.New, 1), pull(2, elsewhereOnGitHub, reviews.New, 1))

	found := findings(t, f)
	for _, tc := range []struct{ substr, want string }{
		{"reviews: gh login logged in", "ok"},
		{"reviews: refresh 2 pull requests cached, 2 minutes ago", "ok"},
	} {
		if got := has(t, found, tc.substr); got != tc.want {
			t.Errorf("%q = %q, want %q\n%v", tc.substr, got, tc.want, found)
		}
	}

	failAt(t, time.Now().Add(-time.Minute), "gh search: HTTP 401")
	if got := has(t, findings(t, f), "reviews: refresh the last one failed, 1 minute ago gh search: HTTP 401 next try in 4 minutes"); got != "warn" {
		t.Errorf("a failed refresh = %q, want a warning naming the next try", got)
	}
	failAt(t, time.Now().Add(-time.Minute), "gh search: HTTP 403: You have exceeded a secondary rate limit")
	if got := has(t, findings(t, f), "reviews: refresh the last one was rate-limited by GitHub, 1 minute ago"); got != "warn" {
		t.Errorf("a rate-limited refresh = %q, want a warning saying so", got)
	}
	if got := has(t, findings(t, f), "next try in 29 minutes, waiting out the rate limit"); got != "warn" {
		t.Errorf("a rate-limited refresh = %q, want the half-hour wait named", got)
	}
}

// TestDoctorWarnsWhenThePluginHasNoGH: the plugin is in use, and nothing it does
// can work.
func TestDoctorWarnsWhenThePluginHasNoGH(t *testing.T) {
	f := newFixture(t, "command = 'true'\nresume_command = 'true'\n")
	writeCache(t, time.Now(), pull(1, elsewhereOnGitHub, reviews.New, 1))
	hideGH(t)
	if got := has(t, findings(t, f), "reviews: gh not on PATH"); got != "warn" {
		t.Errorf("no gh = %q, want a warning", got)
	}
}

// TestTitlesAreCutToTheTerminalTheyAreDrawnIn: the room left for a title is the
// terminal's width less everything in front of it, so the longest row ends at
// the edge rather than wrapping onto a second, unnumbered line.
func TestTitlesAreCutToTheTerminalTheyAreDrawnIn(t *testing.T) {
	now := time.Now()
	long := pull(1, elsewhereOnGitHub, reviews.New, 1)
	long.Title = strings.Repeat("word ", 40)
	rows := []reviews.Pull{long, pull(2, elsewhereOnGitHub, reviews.Again, 1)}

	if got := titleRoom(0, rows, now); got != 0 {
		t.Errorf("titleRoom with no terminal = %d, want no limit", got)
	}
	room := titleRoom(80, rows, now)
	table := reviewTable(rows, now, room)
	_, lines := table.Lines(false)
	if got := pickerIndexWidth(len(rows)) + len([]rune(lines[0])); got != 80 {
		t.Errorf("the longest row is %d columns with its index, want exactly the 80 the terminal has", got)
	}
	if got := titleRoom(20, rows, now); got != 12 {
		t.Errorf("titleRoom in a terminal too narrow for the table = %d, want the floor of 12", got)
	}
}

// TestThePickerWaitsForARefreshAlreadyRunning: with nothing cached yet and a
// refresh the status line started still out asking, the picker waits for that
// one rather than starting a second.
func TestThePickerWaitsForARefreshAlreadyRunning(t *testing.T) {
	f := newFixture(t, "")
	calls := stubGH(t, ghAnswers{})
	release, err := reviews.Lock(reviews.Dir())
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = reviews.Save(reviews.Dir(), reviews.Cache{Fetched: time.Now(), Pulls: []reviews.Pull{pull(21, elsewhereOnGitHub, reviews.New, 1)}})
		release()
	}()

	r := f.exec("reviews")
	if r.err != nil {
		t.Fatalf("reviews: %v\n%s", r.err, r.both())
	}
	if !strings.Contains(r.stderr, "a refresh is already running") || !strings.Contains(r.stderr, "no pull requests waiting on you in proj") {
		t.Errorf("stderr = %q, want it to wait for the running refresh and then answer", r.stderr)
	}
	if _, err := os.Stat(calls); err == nil {
		t.Errorf("the picker asked gh itself while another refresh held the lock")
	}
}
