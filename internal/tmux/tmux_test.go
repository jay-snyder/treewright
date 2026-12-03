package tmux

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jay-snyder/treewright/internal/testenv"
)

// pane renders one line of the listing parsePanes reads, so the tests below say
// what they mean rather than spelling out tab positions. The window carries no
// worktree stamp: it is one treewright did not open, or one open since before
// treewright stamped them.
func pane(id, session, name, dir string) string {
	return signaled(id, session, name, "", "", dir)
}

// stamped renders a pane whose window treewright opened on worktree — which is not
// necessarily where the pane is standing now, since a shell can walk anywhere.
func stamped(id, session, name, worktree, dir string) string {
	return signaled(id, session, name, worktree, "", dir)
}

// signaled renders a pane whose window also carries an agent state, the way one
// looks after `treewright signal` has run in its worktree.
//
// Its session holds two windows, which is the ordinary case and the one that
// matters least: nothing about resolving a directory to a window depends on the
// count, and the one thing that does — whether closing it ends the session —
// has a test of its own below.
func signaled(id, session, name, worktree, state, dir string) string {
	return inSession(2, id, session, name, worktree, state, dir)
}

// inSession renders a pane whose session holds a given number of windows.
func inSession(windows int, id, session, name, worktree, state, dir string) string {
	return listed(windows, id, session, name, "", worktree, "", state, "", dir)
}

// scratchPane renders a pane of a scratch window: stamped with the checkout it
// was opened on, as every window treewright opens is, and with the repository
// and the name it answers to.
func scratchPane(id, session, name, repo, scratch, worktree, dir string) string {
	return listed(2, id, session, name, repo, worktree, scratch, "", "", dir)
}

// listed renders one line in paneFormat's own order: the two free-text fields at
// the ends, the fixed ones between.
func listed(windows int, id, session, name, repo, worktree, scratch, state, agent, dir string) string {
	return strings.Join([]string{name, id, session, repo, worktree, scratch, state, agent, "", "", strconv.Itoa(windows), dir}, "\t")
}

func TestParsePanes(t *testing.T) {
	tests := []struct {
		name   string
		out    string
		prefer string
		want   map[string]Window
	}{
		{
			name:   "one pane",
			out:    pane("@3", "myrepo", "eng-1", "/Users/x/code/repo"),
			prefer: "myrepo",
			want: map[string]Window{
				"/Users/x/code/repo": {ID: "@3", Session: "myrepo", Name: "eng-1", SessionWindows: 2},
			},
		},
		{
			// The fields are tab-separated because a window name, a session name
			// and a path may all contain spaces: an earlier space-separated
			// listing truncated "/Users/x/my code/repo-foo" at the space and no
			// worktree in such a path was ever recognized as already open.
			name:   "spaces in every field",
			out:    pane("@7", "my repo", "WIN NAME", "/Users/x/my code/repo-foo"),
			prefer: "my repo",
			want: map[string]Window{
				"/Users/x/my code/repo-foo": {ID: "@7", Session: "my repo", Name: "WIN NAME", SessionWindows: 2},
			},
		},
		{
			// A tab inside a path stays in the path: the path closes the listing,
			// and everything after the fixed fields is read as one path.
			name:   "tab inside a path",
			out:    pane("@1", "s", "W", "/a\tb"),
			prefer: "s",
			want: map[string]Window{
				"/a\tb": {ID: "@1", Session: "s", Name: "W", SessionWindows: 2},
			},
		},
		{
			// A tab inside a window name stays in the name. rename-window puts one
			// there with no help from treewright, and a fixed left-to-right split
			// used to read the name's second half as the worktree and everything
			// after it one field over — the worktree stopped mapping to its own
			// window, and `resume` opened a duplicate beside the live agent.
			name:   "tab inside a window name",
			out:    stamped("@2", "myrepo", "MY\tNAME", "/wt/eng-1", "/wt/eng-1"),
			prefer: "myrepo",
			want: map[string]Window{
				"/wt/eng-1": {ID: "@2", Session: "myrepo", Name: "MY\tNAME", Worktree: "/wt/eng-1", SessionWindows: 2},
			},
		},
		{
			// Both ends at once: the free-text fields bracket the fixed ones, so
			// neither's tabs can reach the other's field.
			name:   "tabs in the name and the path together",
			out:    stamped("@2", "myrepo", "A\tB", "/wt/eng-1", "/odd\tdir"),
			prefer: "myrepo",
			want: map[string]Window{
				"/odd\tdir": {ID: "@2", Session: "myrepo", Name: "A\tB", Worktree: "/wt/eng-1", SessionWindows: 2},
				"/wt/eng-1": {ID: "@2", Session: "myrepo", Name: "A\tB", Worktree: "/wt/eng-1", SessionWindows: 2},
			},
		},
		{
			// A name that looks like a window id must not be mistaken for the
			// anchor: the field six after it has to be the window count, and for
			// a name it is the state, which is never digits.
			name:   "a window named like a window id",
			out:    pane("@5", "s", "@9", "/a"),
			prefer: "s",
			want: map[string]Window{
				"/a": {ID: "@5", Session: "s", Name: "@9", SessionWindows: 2},
			},
		},
		{
			name:   "several panes",
			out:    pane("@1", "s", "A", "/a") + "\n" + pane("@2", "s", "B", "/b"),
			prefer: "s",
			want: map[string]Window{
				"/a": {ID: "@1", Session: "s", Name: "A", SessionWindows: 2},
				"/b": {ID: "@2", Session: "s", Name: "B", SessionWindows: 2},
			},
		},
		{
			// Two unstamped panes in one directory resolve to the older window,
			// listed second here on purpose: the listing's own order follows window
			// position, which the user rearranges, so it cannot be what decides.
			name:   "duplicate directories keep the older window",
			out:    pane("@2", "s", "SECOND", "/shared") + "\n" + pane("@1", "s", "FIRST", "/shared"),
			prefer: "s",
			want: map[string]Window{
				"/shared": {ID: "@1", Session: "s", Name: "FIRST", SessionWindows: 2},
			},
		},
		{
			// And ids are compared as numbers: a session that has opened ten windows
			// would otherwise call "@10" older than "@9".
			name:   "window ids order by creation, not as text",
			out:    pane("@9", "s", "NINTH", "/shared") + "\n" + pane("@10", "s", "TENTH", "/shared"),
			prefer: "s",
			want: map[string]Window{
				"/shared": {ID: "@9", Session: "s", Name: "NINTH", SessionWindows: 2},
			},
		},
		{
			// Unless one of them is in the repository's own session, which is the
			// window the repository's commands mean — wherever it appears in the
			// listing.
			name:   "the preferred session wins over an older window",
			out:    pane("@1", "elsewhere", "STRAY", "/shared") + "\n" + pane("@2", "myrepo", "MINE", "/shared"),
			prefer: "myrepo",
			want: map[string]Window{
				"/shared": {ID: "@2", Session: "myrepo", Name: "MINE", SessionWindows: 2},
			},
		},
		{
			// The everyday collision: `treewright cd eng-1` leaves the base window's
			// shell standing in the worktree, so main and eng-1 both report
			// the same directory. The window treewright opened there is the worktree's,
			// whichever of them the listing reaches first.
			name: "the window opened on the worktree wins over one standing in it",
			out: pane("@1", "myrepo", "main", "/wt/eng-1") + "\n" +
				stamped("@2", "myrepo", "eng-1", "/wt/eng-1", "/wt/eng-1"),
			prefer: "myrepo",
			want: map[string]Window{
				"/wt/eng-1": {ID: "@2", Session: "myrepo", Name: "eng-1", Worktree: "/wt/eng-1", SessionWindows: 2},
			},
		},
		{
			// Even from another session, which is the case `resume` already reports
			// and switches to rather than duplicating.
			name: "the window opened on the worktree wins from another session",
			out: pane("@1", "myrepo", "main", "/wt/eng-1") + "\n" +
				stamped("@2", "elsewhere", "eng-1", "/wt/eng-1", "/wt/eng-1"),
			prefer: "myrepo",
			want: map[string]Window{
				"/wt/eng-1": {ID: "@2", Session: "elsewhere", Name: "eng-1", Worktree: "/wt/eng-1", SessionWindows: 2},
			},
		},
		{
			// A worktree's window is still its own after its shell walks off, so
			// nothing opens a second window on a worktree that already has one.
			name:   "a window opened on a worktree answers for it after its pane moves",
			out:    stamped("@2", "myrepo", "eng-1", "/wt/eng-1", "/somewhere/else"),
			prefer: "myrepo",
			want: map[string]Window{
				"/wt/eng-1":       {ID: "@2", Session: "myrepo", Name: "eng-1", Worktree: "/wt/eng-1", SessionWindows: 2},
				"/somewhere/else": {ID: "@2", Session: "myrepo", Name: "eng-1", Worktree: "/wt/eng-1", SessionWindows: 2},
			},
		},
		{
			// The other half of that: a window known to belong to another worktree
			// loses to one that claims nothing, since closing or switching to the
			// other worktree's window in this one's name is the damaging mistake.
			name: "a window opened on another worktree loses to an unstamped one",
			out: stamped("@1", "myrepo", "eng-2", "/wt/eng-2", "/wt/eng-1") + "\n" +
				pane("@5", "myrepo", "VISITOR", "/wt/eng-1"),
			prefer: "myrepo",
			want: map[string]Window{
				"/wt/eng-1": {ID: "@5", Session: "myrepo", Name: "VISITOR", SessionWindows: 2},
				"/wt/eng-2": {ID: "@1", Session: "myrepo", Name: "eng-2", Worktree: "/wt/eng-2", SessionWindows: 2},
			},
		},
		{
			// A window in no session treewright knows about is still reported: it is
			// what stops a second window being opened on the same directory.
			name:   "a window outside the preferred session is kept",
			out:    pane("@9", "someone-else", "HAND-MADE", "/shared"),
			prefer: "myrepo",
			want: map[string]Window{
				"/shared": {ID: "@9", Session: "someone-else", Name: "HAND-MADE", SessionWindows: 2},
			},
		},
		{
			name:   "malformed lines are skipped",
			out:    pane("@1", "s", "A", "/a") + "\nnotabs\n" + pane("@2", "s", "B", "") + "\n" + pane("@3", "s", "C", "/b"),
			prefer: "s",
			want: map[string]Window{
				"/a": {ID: "@1", Session: "s", Name: "A", SessionWindows: 2},
				"/b": {ID: "@3", Session: "s", Name: "C", SessionWindows: 2},
			},
		},
		{
			// The agent state rides the same listing the worktree stamp does, so
			// one tmux invocation still answers for every window.
			name:   "an agent state is read back",
			out:    signaled("@2", "myrepo", "eng-1", "/wt/eng-1", "waiting", "/wt/eng-1"),
			prefer: "myrepo",
			want: map[string]Window{
				"/wt/eng-1": {ID: "@2", Session: "myrepo", Name: "eng-1", State: "waiting", Worktree: "/wt/eng-1", SessionWindows: 2},
			},
		},
		{
			// The agent's name rides it too, beside the state and with the same
			// width of fixed fields either side — so a window name with a tab in
			// it still cannot push the name into the count, or the count into
			// the path.
			name:   "an agent name is read back",
			out:    listed(2, "@2", "myrepo", "ENG\t1", "myrepo", "/wt/eng-1", "", "working", "myrepo-eng-1", "/wt/eng-1"),
			prefer: "myrepo",
			want: map[string]Window{
				"/wt/eng-1": {
					ID: "@2", Session: "myrepo", Name: "ENG\t1", Repo: "myrepo", Worktree: "/wt/eng-1",
					State: "working", Agent: "myrepo-eng-1", SessionWindows: 2,
				},
			},
		},
		{
			// The waiting marker is display, not identity: it comes off here, once,
			// so every message, table cell, and JSON field carries the name
			// underneath treewright's own punctuation.
			name:   "the waiting marker is stripped from the name",
			out:    signaled("@2", "myrepo", "!eng-1", "/wt/eng-1", "waiting", "/wt/eng-1"),
			prefer: "myrepo",
			want: map[string]Window{
				"/wt/eng-1": {ID: "@2", Session: "myrepo", Name: "eng-1", State: "waiting", Worktree: "/wt/eng-1", SessionWindows: 2},
			},
		},
		{
			// The window count rides the same listing, so a table of a dozen
			// worktrees can say which of their windows would take a session
			// down with it without a round trip per row.
			name:   "a lone window reports the session it would end",
			out:    inSession(1, "@2", "myrepo", "eng-1", "/wt/eng-1", "", "/wt/eng-1"),
			prefer: "myrepo",
			want: map[string]Window{
				"/wt/eng-1": {ID: "@2", Session: "myrepo", Name: "eng-1", Worktree: "/wt/eng-1", SessionWindows: 1},
			},
		},
		{
			// tmux always answers with a number; a listing that somehow does not
			// leaves the count at zero, which reads as "not the last window".
			// Saying nothing is the right way to be wrong about a caveat.
			name:   "an unreadable count is not a claim",
			out:    inSession(0, "@2", "myrepo", "eng-1", "/wt/eng-1", "", "/wt/eng-1"),
			prefer: "myrepo",
			want: map[string]Window{
				"/wt/eng-1": {ID: "@2", Session: "myrepo", Name: "eng-1", Worktree: "/wt/eng-1"},
			},
		},
		{
			name: "empty output",
			out:  "",
			want: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parsePanes(tc.out, tc.prefer)
			if len(got) != len(tc.want) {
				t.Fatalf("parsePanes(%q) = %v, want %v", tc.out, got, tc.want)
			}
			for dir, want := range tc.want {
				if got[dir] != want {
					t.Errorf("window for %q = %+v, want %+v", dir, got[dir], want)
				}
			}
		})
	}
}

// TestParsePanesIgnoresWindowOrder is the regression test for the bug this
// preference order was written for: list-panes -a walks windows in index order,
// so a directory two windows stood in used to resolve to whichever of them was
// further left in the status line. Rearranging windows — swap-window, or a drag —
// silently changed which window `ls` named, `resume` switched to, and `rm`
// offered to close.
func TestParsePanesIgnoresWindowOrder(t *testing.T) {
	lines := []string{
		pane("@1", "proj", "main", "/wt/eng-1"), // the base window, after `treewright cd eng-1`
		stamped("@2", "proj", "eng-1", "/wt/eng-1", "/wt/eng-1"),
		stamped("@3", "proj", "eng-2", "/wt/eng-2", "/wt/eng-2"),
		pane("@4", "elsewhere", "HAND-MADE", "/wt/eng-2"),
	}

	want := parsePanes(strings.Join(lines, "\n"), "proj")
	if got := want["/wt/eng-1"].Name; got != "eng-1" {
		t.Fatalf("window for /wt/eng-1 = %q, want the worktree's own window eng-1", got)
	}

	// Every arrangement of the same windows has to answer the same way, so this
	// walks the permutations rather than trusting one reversal.
	for _, order := range slices.Collect(permutations(lines)) {
		got := parsePanes(strings.Join(order, "\n"), "proj")
		if !maps.Equal(got, want) {
			t.Errorf("rearranged to %v\n got %v\nwant %v", order, got, want)
		}
	}
}

// TestAScratchWindowClaimsNoDirectory is the load-bearing half of scratch
// windows. One stands in the base checkout without answering for it, so the
// window on the main checkout is the base window whatever else is standing
// there — including when the scratch window is the older of the two, which is
// what the base window being closed and reopened leaves behind, and including
// when the base window is not open at all, where a scratch window that could
// claim an empty slot would be switched to by `base`.
func TestAScratchWindowClaimsNoDirectory(t *testing.T) {
	const main = "/code/proj"
	ask := scratchPane("@1", "proj", "ask", "proj", "ask", main, main)
	base := stamped("@2", "proj", "main", main, main)

	for _, order := range [][]string{{ask, base}, {base, ask}} {
		got := parsePanes(strings.Join(order, "\n"), "proj")
		if w := got[main]; w.ID != "@2" {
			t.Errorf("window on the main checkout = %+v, want the base window @2", w)
		}
	}

	if got := parsePanes(ask, "proj"); got != nil {
		t.Errorf("a scratch window alone = %v, want it to claim nothing", got)
	}

	// Nor the directory its pane has walked into: a scratch agent that cd'd into
	// a worktree is still not that worktree's window, and `rm` must not offer to
	// close it on the worktree's behalf.
	walked := scratchPane("@1", "proj", "ask", "proj", "ask", main, "/code/proj-eng-1")
	if got := parsePanes(walked, "proj"); got != nil {
		t.Errorf("a scratch window standing in a worktree = %v, want it to claim nothing", got)
	}
}

// TestScratchWindowsAreFoundByName is the index that replaces the directory for
// them: keyed by the name they were opened under, one repository's at a time,
// wherever the window has ended up.
func TestScratchWindowsAreFoundByName(t *testing.T) {
	const main = "/code/proj"
	out := strings.Join([]string{
		scratchPane("@4", "proj", "ask", "proj", "ask", main, main),
		// A second pane of the same window, after a split: the same window, once.
		scratchPane("@4", "proj", "ask", "proj", "ask", main, "/tmp"),
		scratchPane("@5", "elsewhere", "REVIEW", "proj", "review", main, main),
		// The same name in another repository is another repository's window.
		scratchPane("@6", "other", "ask", "other", "ask", "/code/other", "/code/other"),
		stamped("@2", "proj", "main", main, main),
		pane("@3", "proj", "shell", main),
	}, "\n")

	got := parseScratch(out, "proj")
	if len(got) != 2 {
		t.Fatalf("parseScratch = %v, want ask and review", got)
	}
	if w := got["ask"]; w.ID != "@4" || w.Scratch != "ask" || w.Repo != "proj" || w.Worktree != main {
		t.Errorf("ask = %+v, want window @4 with its stamps read back", w)
	}
	// Moved into another session and still this repository's: reported, so a
	// second window is not opened under the same name beside it.
	if w := got["review"]; w.ID != "@5" || w.Session != "elsewhere" || w.Name != "REVIEW" {
		t.Errorf("review = %+v, want window @5 in the session it was moved to", w)
	}

	if got := parseScratch(out, "nobody"); got != nil {
		t.Errorf("parseScratch for a repository with none = %v, want nil", got)
	}
}

// TestTwoScratchWindowsUnderOneNameResolveToTheOlder: `scratch` refuses a name
// that is already open, but a hand-set option can arrange it anyway, and an
// answer that changed with the order of the listing would be the window-order
// bug over again.
func TestTwoScratchWindowsUnderOneNameResolveToTheOlder(t *testing.T) {
	const main = "/code/proj"
	older := scratchPane("@9", "proj", "ask", "proj", "ask", main, main)
	newer := scratchPane("@10", "proj", "ask", "proj", "ask", main, main)
	for _, order := range [][]string{{older, newer}, {newer, older}} {
		if w := parseScratch(strings.Join(order, "\n"), "proj")["ask"]; w.ID != "@9" {
			t.Errorf("ask = %+v, want the older window @9", w)
		}
	}
}

// permutations yields every ordering of a listing, standing in for every way the
// windows could be arranged.
func permutations(lines []string) func(func([]string) bool) {
	return func(yield func([]string) bool) {
		var walk func(prefix, rest []string) bool
		walk = func(prefix, rest []string) bool {
			if len(rest) == 0 {
				return yield(slices.Clone(prefix))
			}
			for i := range rest {
				remaining := slices.Concat(rest[:i:i], rest[i+1:])
				if !walk(append(prefix, rest[i]), remaining) {
					return false
				}
			}
			return true
		}
		walk(nil, lines)
	}
}

// TestSessionName covers the characters that make a session unaddressable rather
// than merely ugly: tmux creates a session called "my.repo" happily and then
// reads the period as the pane separator in every target that names it.
func TestSessionName(t *testing.T) {
	tests := []struct{ in, want string }{
		{"myrepo", "myrepo"},
		{"my.repo", "my-repo"},
		{"my:repo", "my-repo"},
		{"api.v2:old", "api-v2-old"},
		{"already-fine_123", "already-fine_123"},
		{"", ""},
	}
	for _, tc := range tests {
		if got := SessionName(tc.in); got != tc.want {
			t.Errorf("SessionName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestExactTargets guards the form every session target is written in. tmux
// matches a bare session name as a prefix, so "api" finds "api-gateway" — and a
// window meant for one repository lands in another's session.
func TestExactTargets(t *testing.T) {
	if got := exact("api"); got != "=api" {
		t.Errorf("exact(%q) = %q, want %q", "api", got, "=api")
	}
}

// TestParseBoundKey covers reading a key back out of list-keys.
//
// It is parsed from text because list-keys has no format variable for the key
// itself — #{key} renders empty and #{command} says "list-keys" — so the shape of
// that output is load-bearing, and this is where it is pinned. The lines below
// are verbatim from tmux 3.7, quirks included.
func TestParseBoundKey(t *testing.T) {
	const listing = `bind-key    -T prefix Space   next-layout
bind-key -r -T prefix \;      select-pane -D
bind-key -r -T prefix \'      select-pane -R
bind-key    -T prefix n       new-window -c "#{pane_current_path}"
bind-key    -T prefix b       command-prompt -p "new worktree:" "run-shell -b \"treewright popup -c #{client_tty} new %1\""
bind-key    -T prefix g       run-shell -b "treewright popup -c \"#{client_tty}\" resume"
bind-key -r -T prefix "C-;"   resize-pane -D 5`

	tests := []struct {
		name  string
		match []string
		want  string
	}{
		{
			// Both terms, because either alone catches the wrong line: "treewright"
			// also matches the resume binding, and " new " would match any
			// treewright-ish command that mentioned it.
			name: "the binding that starts a worktree", match: []string{"treewright", " new "}, want: "b",
		},
		{name: "the binding that switches", match: []string{"treewright", "resume"}, want: "g"},
		{
			// The trap this spacing avoids: new-window is not starting a worktree.
			name: "new-window is not a match", match: []string{"treewright", " new "}, want: "b",
		},
		{name: "nothing bound to it", match: []string{"treewright", "prune"}, want: ""},
		{
			// list-keys escapes a key that would be ambiguous in its own output,
			// and a reader has to press the key, not the escaping.
			name: "an escaped key is unescaped", match: []string{"select-pane -D"}, want: ";",
		},
		{name: "a quoted key is unquoted", match: []string{"resize-pane -D 5"}, want: "C-;"},
		{name: "a repeatable binding, whose -r shifts the fields", match: []string{"select-pane -R"}, want: "'"},
		{name: "empty listing", match: []string{"treewright"}, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := listing
			if tc.name == "empty listing" {
				in = ""
			}
			if got := parseBoundKey(in, tc.match...); got != tc.want {
				t.Errorf("parseBoundKey(%v) = %q, want %q", tc.match, got, tc.want)
			}
		})
	}
}

// TestPopupArgs pins the flags a popup is opened with. Opening one needs a client
// to draw on, which a headless test has none of, so this is where they get
// checked.
func TestPopupArgs(t *testing.T) {
	got := strings.Join(popupArgs("/dev/ttys005", "/code/repo", "treewright resume", 78, 9), " ")
	want := "display-popup -EE -w 78 -h 9 -e TREEWRIGHT_POPUP=1 -c /dev/ttys005 -d /code/repo treewright resume"
	if got != want {
		t.Errorf("popupArgs = %q, want %q", got, want)
	}

	// The command inside has no other way to know where it is running, and tmux
	// marks a popup with nothing of its own. Without this a failure holds the
	// popup on screen with nothing saying how to dismiss it.
	if !strings.Contains(got, "-e "+PopupEnv+"=1") {
		t.Errorf("popupArgs = %q, want the popup marked for what runs in it", got)
	}

	// -EE, doubled, is what leaves a failed command on screen: with a single -E
	// tmux closes the popup however it exited, and "no worktrees to resume"
	// vanished before it could be read.
	if !strings.Contains(got, " -EE ") {
		t.Errorf("popupArgs = %q, want -EE so a failure stays readable", got)
	}

	// Both are optional, and an empty one must not become a flag with no value —
	// tmux would read the command that follows as the flag's argument.
	bare := strings.Join(popupArgs("", "", "treewright ls", 80, 12), " ")
	if strings.Contains(bare, "-c") || strings.Contains(bare, "-d") {
		t.Errorf("popupArgs with no client or directory = %q, want neither flag", bare)
	}
}

// TestPopupIgnoresTheInnerCommandsExitStatus is the regression test for a second
// overlay appearing on Escape.
//
// display-popup exits with the status of whatever ran inside it, and under -EE
// the popup has already stayed up, shown the message and been dismissed by the
// time that status comes back. Returning it made the caller fail too, and a key
// binding running through run-shell then had tmux announce "returned 1" over the
// top — reporting in the abstract what the popup had just said plainly.
//
// Driven against a real server with no client attached, which is the closest a
// headless test gets: tmux refuses for its own reason and says so on stderr, so
// this also pins the other half — that tmux's own refusals are still reported.
func TestPopupIgnoresTheInnerCommandsExitStatus(t *testing.T) {
	testenv.RequireTool(t, "tmux")
	label := testenv.PrivateTmuxServer(t)
	t.Setenv("TMUX", "")
	if out, err := exec.Command("tmux", "-L", label, "-f", "/dev/null",
		"new-session", "-d", "-s", "probe", "-c", "/tmp", "sleep 300").CombinedOutput(); err != nil {
		testenv.Unavailablef(t, "cannot start a tmux server here: %v\n%s", err, out)
	}

	// No client is attached, so tmux declines to draw — and says why, which is
	// exactly the case that must still surface.
	err := Popup("", "/tmp", "true", 40, 10)
	if err == nil {
		t.Fatal("Popup returned nil when tmux itself refused; its message would be lost")
	}
	if !strings.Contains(err.Error(), "no current client") {
		t.Errorf("err = %v, want tmux's own complaint passed through", err)
	}
}

// TestCurrentSessionRefusesToGuessWithoutAPane is the regression test for the
// fallback CurrentSession's own comment condemns. With $TMUX set and
// $TMUX_PANE missing, it ran display-message untargeted — which answers about
// the most recently active session, the caller's own only by coincidence — and
// a false match there makes Focus skip a switch-client it should have
// attempted. A live server with a session to name wrongly is what makes the
// old behavior observable.
func TestCurrentSessionRefusesToGuessWithoutAPane(t *testing.T) {
	testenv.RequireTool(t, "tmux")
	label := testenv.PrivateTmuxServer(t)
	if out, err := exec.Command("tmux", "-L", label, "-f", "/dev/null",
		"new-session", "-d", "-s", "busy", "-c", "/tmp", "sleep 300").CombinedOutput(); err != nil {
		testenv.Unavailablef(t, "cannot start a tmux server here: %v\n%s", err, out)
	}

	// $TMUX claims a client; $TMUX_PANE, the one way to ask about the caller
	// rather than about whoever was active last, is gone.
	t.Setenv("TMUX", "/tmp/gone,1,0")
	t.Setenv("TMUX_PANE", "")

	if got := CurrentSession(); got != "" {
		t.Errorf("CurrentSession() = %q, want \"\" — an untargeted guess would name whichever session was active last", got)
	}
}

// TestAttachArgs pins the two things `treewright attach` exists to get right, and
// that a person copying "tmux attach -t myrepo" out of a progress line cannot:
// the session is named exactly, and the server flag survives.
func TestAttachArgs(t *testing.T) {
	t.Setenv("TREEWRIGHT_TMUX_LABEL", "")
	if got, want := strings.Join(AttachArgs("api"), " "), "attach-session -t =api"; got != want {
		t.Errorf("AttachArgs(%q) = %q, want %q", "api", got, want)
	}

	// Without this, attaching would reach the default server while every window
	// treewright opened went to another one — and report no session at all.
	t.Setenv("TREEWRIGHT_TMUX_LABEL", "work")
	if got, want := strings.Join(AttachArgs("api"), " "), "-L work attach-session -t =api"; got != want {
		t.Errorf("AttachArgs under a label = %q, want %q", got, want)
	}
}

// TestLastLines covers what Capture does to a pane's contents before anyone
// reads them: a pane is mostly empty below whatever is running in it, and a
// tail that counted those blank rows would report twenty lines of nothing about
// a window that is asking a question.
func TestLastLines(t *testing.T) {
	tests := []struct {
		name string
		out  string
		n    int
		want string
	}{
		{"shorter than the tail", "one\ntwo", 20, "one\ntwo"},
		{"cut to the last lines", "one\ntwo\nthree\nfour", 2, "three\nfour"},
		{
			// The case it exists for: a question at the top of an otherwise
			// empty pane still reaches the reader.
			name: "the empty bottom of a pane does not count",
			out:  "overwrite the file? y/n\n\n   \n\n",
			n:    2,
			want: "overwrite the file? y/n",
		},
		{"blank lines between content are kept", "one\n\ntwo", 3, "one\n\ntwo"},
		{"nothing at all", "", 20, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := lastLines(tc.out, tc.n); got != tc.want {
				t.Errorf("lastLines(%q, %d) = %q, want %q", tc.out, tc.n, got, tc.want)
			}
		})
	}
}

// TestReachesCallersServerResolvesSocketsAsTmuxDoes: -S outright, -L under the
// socket directory with its symlinks resolved, and neither meaning $TMUX's own.
// Outside tmux there is no server of the caller's to reach.
func TestReachesCallersServerResolvesSocketsAsTmuxDoes(t *testing.T) {
	base := t.TempDir()
	// The directory named through a symlink, as /tmp is on macOS, so the
	// comparison has to resolve it to agree with the path $TMUX holds.
	actual := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(actual, "tmux-"+strconv.Itoa(os.Getuid())), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(actual, link); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(actual)
	if err != nil {
		t.Fatal(err)
	}
	own := filepath.Join(resolved, "tmux-"+strconv.Itoa(os.Getuid()), "work")

	t.Setenv("TMUX_TMPDIR", link)
	t.Setenv("TMUX", "")
	if ReachesCallersServer("", "") {
		t.Error("outside tmux, a bare command reached the caller's server")
	}

	t.Setenv("TMUX", own+",123,0")
	for _, tc := range []struct {
		label, socket string
		want          bool
	}{
		{"", "", true},
		{"work", "", true},
		{"default", "", false},
		{"twscratch", "", false},
		{"", own, true},
		{"", filepath.Join(link, "tmux-"+strconv.Itoa(os.Getuid()), "work"), true},
		{"", filepath.Join(base, "elsewhere", "work"), false},
	} {
		if got := ReachesCallersServer(tc.label, tc.socket); got != tc.want {
			t.Errorf("ReachesCallersServer(%q, %q) = %v, want %v", tc.label, tc.socket, got, tc.want)
		}
	}
}

// TestTheShownStateIsWorkedOutFromTheVerbAndTheHold drives the agent-state
// writers against a real server, which is where the state is worked out: what
// each verb shows with and without a hold, the marker following the shown state
// rather than the verb, and a release putting back exactly the verb the agent
// last sent. The window's name holds the characters tmux's own command language
// treats specially, since the marker is put on through a command if-shell reads.
func TestTheShownStateIsWorkedOutFromTheVerbAndTheHold(t *testing.T) {
	testenv.RequireTool(t, "tmux")
	label := testenv.PrivateTmuxServer(t)
	t.Setenv("TMUX", "")
	const name = `it's a "name"; $HOME ~`
	out, err := exec.Command("tmux", "-L", label, "-f", "/dev/null",
		"new-session", "-d", "-s", "probe", "-n", name, "-c", "/tmp", "-P", "-F", "#{window_id}", "sleep 300").CombinedOutput()
	if err != nil {
		testenv.Unavailablef(t, "cannot start a tmux server here: %v\n%s", err, out)
	}
	w := Window{ID: strings.TrimSpace(string(out)), Name: name, Worktree: "/tmp"}
	read := func(format string) string {
		t.Helper()
		got, err := run("display-message", "-p", "-t", w.ID, format)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	shows := func(step, state string, marked bool, hold string) {
		t.Helper()
		wantName := name
		if marked {
			wantName = WaitingMarker + name
		}
		if got := read("#{" + AgentStateOption + "}"); got != state {
			t.Errorf("%s: state = %q, want %q", step, got, state)
		}
		if got := read("#{window_name}"); got != wantName {
			t.Errorf("%s: name = %q, want %q", step, got, wantName)
		}
		if got := read("#{" + AgentHoldOption + "}"); got != hold {
			t.Errorf("%s: hold = %q, want %q", step, got, hold)
		}
	}

	const line = "a command queued for you"
	steps := []struct {
		step   string
		do     func() error
		state  string
		marked bool
		hold   string
	}{
		{"working", func() error { return Signal(w, "working") }, "working", false, ""},
		{"held while working", func() error { return Hold(w, line) }, "working", false, line},
		{"done while held", func() error { return Signal(w, "done") }, "waiting", true, line},
		{"a new prompt while held", func() error { return Signal(w, "working") }, "working", false, line},
		{"done again", func() error { return Signal(w, "done") }, "waiting", true, line},
		{"recounted", func() error { return Hold(w, "2 commands queued for you") }, "waiting", true, "2 commands queued for you"},
		{"released", func() error { return Release(w) }, "done", false, ""},
		{"held after done", func() error { return Hold(w, line) }, "waiting", true, line},
		{"its own waiting while held", func() error { return Signal(w, "waiting") }, "waiting", true, line},
		{"released from its own waiting", func() error { return Release(w) }, "waiting", true, ""},
		{"held again", func() error { return Hold(w, line) }, "waiting", true, line},
		{"cleared", func() error { return Signal(w, "") }, "", false, ""},
	}
	for _, s := range steps {
		if err := s.do(); err != nil {
			t.Fatalf("%s: %v", s.step, err)
		}
		shows(s.step, s.state, s.marked, s.hold)
	}
	if got := read("#{" + AgentSignaledOption + "}"); got != "" {
		t.Errorf("after clear the recorded verb is %q, want it gone with the state", got)
	}

	// A hold with a tab in it would shift every field after it in the pane
	// listing, so it is refused rather than written.
	if err := Hold(w, "a\tb"); err == nil {
		t.Error("a hold with a tab in it was written")
	}
}

// TestAWindowThatNeverSignaledIsHeldWithoutAState: a hold on a window whose
// agent has recorded no verb — one that last signaled under a treewright from
// before verbs were kept, or one with no hooks at all — leaves the state as it
// was rather than working out an empty one from nothing.
func TestAWindowThatNeverSignaledIsHeldWithoutAState(t *testing.T) {
	testenv.RequireTool(t, "tmux")
	label := testenv.PrivateTmuxServer(t)
	t.Setenv("TMUX", "")
	out, err := exec.Command("tmux", "-L", label, "-f", "/dev/null",
		"new-session", "-d", "-s", "probe", "-n", "old", "-c", "/tmp", "-P", "-F", "#{window_id}", "sleep 300").CombinedOutput()
	if err != nil {
		testenv.Unavailablef(t, "cannot start a tmux server here: %v\n%s", err, out)
	}
	w := Window{ID: strings.TrimSpace(string(out)), Name: "old", Worktree: "/tmp"}
	if _, err := run("set-window-option", "-t", w.ID, AgentStateOption, "working"); err != nil {
		t.Fatal(err)
	}
	if err := Hold(w, "a command queued for you"); err != nil {
		t.Fatal(err)
	}
	if got, _ := run("display-message", "-p", "-t", w.ID, "#{"+AgentStateOption+"}"); got != "working" {
		t.Errorf("state = %q, want the one an older treewright left", got)
	}
	held := Held()
	if len(held) != 1 || held[0].ID != w.ID || held[0].Hold != "a command queued for you" {
		t.Errorf("Held() = %+v, want the one window with its line", held)
	}
	if err := Release(w); err != nil {
		t.Fatal(err)
	}
	if held := Held(); len(held) != 0 {
		t.Errorf("Held() after the release = %+v, want nothing", held)
	}
}

// TestHeldListsAWindowOnceHoweverManyPanesItHas, and only the windows a hold
// is on.
func TestHeldListsAWindowOnceHoweverManyPanesItHas(t *testing.T) {
	held := func(windows int, id, name, hold string) string {
		return strings.Join([]string{
			name, id, "s", "proj", "/wt/" + name, "", "done", "proj-" + name, "", hold,
			strconv.Itoa(windows), "/wt/" + name,
		}, "\t")
	}
	out := strings.Join([]string{
		held(3, "@1", "eng-1", "a command queued for you"),
		held(3, "@1", "eng-1", "a command queued for you"),
		held(3, "@2", "eng-2", ""),
		held(3, "@3", "eng-3", "2 commands queued for you"),
	}, "\n")
	got := parseHeld(out)
	if len(got) != 2 || got[0].ID != "@1" || got[1].ID != "@3" || got[1].Hold != "2 commands queued for you" || got[0].Agent != "proj-eng-1" {
		t.Errorf("parseHeld = %+v, want @1 and @3 once each, with their lines and agents", got)
	}
}
