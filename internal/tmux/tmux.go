// Package tmux wraps the handful of tmux commands treewright drives.
//
// Every window treewright opens belongs to one repository, and each repository has
// a session of its own — named after its config — so that windows for different
// repositories never share a session. Two of tmux's own rules shape this API:
//
// Session names are matched as prefixes. With only "api-gateway" running, a
// target of "api" resolves to it, so a repo named "api" would silently drop its
// windows into the other repository's session. Every session target here is
// therefore written in tmux's exact form, "=api". The one command that does not
// understand that form is set-option, which is why nothing here sets session
// options.
//
// Window ids ("@3") are unique across the whole server, so a window can be
// selected or killed by id without naming the session holding it — which is what
// lets treewright act on a window that turns out to be in the wrong session.
//
// Which worktree a window belongs to is recorded on the window itself, as the
// user option @treewright_worktree, rather than read off the directory its shell
// happens to be standing in. A pane's directory moves with every cd, and two
// windows can stand in one directory at once — the base window does exactly that
// after `treewright cd` — so identity has to come from something the user cannot
// change by walking around.
//
// Identity has two forms. A worktree's window is identified by its worktree; a
// scratch window — a second agent session standing on the base checkout, with no
// worktree of its own — is identified by itself, the name recorded on it as
// @treewright_scratch. It still carries @treewright_worktree, because that option
// is the path a window is on as well as what it is, but it claims no directory:
// Windows never lists it, and Scratch is the only way to find one.
package tmux

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Spec describes a window to open: where it goes, what runs in it, and what
// treewright records on it.
//
// Slug and Branch are empty for the base window, which sits on a checkout rather
// than on a worktree, and so has neither — and for a scratch window, which sits
// on that same checkout and is named by Scratch instead.
type Spec struct {
	Session string // the session it belongs in
	Dir     string // the worktree it opens on
	Name    string // as shown in the status line, e.g. "eng-142"
	Command string // what to run in it; blank leaves a shell

	Repo    string // the config's name
	Slug    string // names the worktree, when this is one
	Branch  string // the branch that worktree is on
	Scratch string // names the scratch window, when this is one
	Agent   string // the name its agent was launched under, when it was given one
}

// MaxCommandLength is the longest command treewright will give a window, in
// bytes.
//
// tmux carries a command from the client to the server in a single imsg, and one
// imsg holds MAX_IMSGSIZE — 16384 bytes — of which 16 are the header and 4 the
// argument count, leaving 16364 for the arguments themselves, each packed with
// its terminating NUL. Past that the command is refused with "command too long"
// and the window is never created. Measured by bisection against tmux 3.7b, the
// boundary sits exactly there, and it is the whole argument list rather than the
// command alone: a longer session name buys a shorter command.
//
// The number here is that ceiling less a kilobyte for the rest of new-window's
// arguments — the session, the worktree's path, the window name, the format
// flags. Measuring those exactly would make the limit a property of the call
// site, and the check that matters happens before there is one: before the
// worktree exists, where a prompt too long to run is still nothing worse than a
// bad invocation. A kilobyte is far more room than those arguments take, and
// what fills this budget is a --prompt — where the difference between 15340
// bytes of prose and 16364 is not one anybody is writing to.
const MaxCommandLength = 16364 - 1024

// ErrNotFollowed reports that treewright could not move the calling client — to a
// window it opened, or to a session it was asked to attach to. Its usual cause is
// a $TMUX inherited from a client that has since detached: the variable outlives
// the client, so treewright believes there is someone to move and tmux disagrees.
//
// Where a window was opened, it is open either way, which is why that caller
// reports this rather than failing on it.
var ErrNotFollowed = errors.New("no tmux client followed")

// Window is one open tmux window: enough to name it in a prompt, to target it,
// and to tell whether it is in the session it ought to be in.
type Window struct {
	ID      string // "@3", unique across the server
	Session string // the session holding it
	Name    string // as shown in the status line, e.g. "eng-142", minus any waiting marker
	State   string // what the agent in it last signaled, "" when nothing has

	// Worktree is the checkout treewright opened this window on, empty for a
	// window treewright did not open. It is what identifies a window, per the
	// package comment — unless Scratch is set.
	//
	// Kept as the path rather than flattened to a bool because "treewright opened
	// this window" and "treewright opened this window *here*" are different
	// questions, and the window whose pane has wandered into another worktree's
	// directory is exactly the case that tells them apart.
	Worktree string

	// Scratch is the name a scratch window was opened under, empty for every
	// other window. A window carrying one is identified by it rather than by
	// Worktree, which then says only where the window stands.
	Scratch string

	// Agent is the name the agent in this window was launched under — its
	// address for messaging of its own — and empty when treewright gave it none:
	// a command template with no {name} in it, a window opened before names were
	// given, or one whose agent has died and left the window held open.
	//
	// Read off the window rather than worked out from the config, because what
	// is being asked is what *this* agent answers to, and the config only says
	// what the next one will. The two part company for as long as a window
	// opened under an older treewright, or an older command, stays open — and
	// an address that names nobody is worse than none, since the fallback for
	// none is typing at the window, which reaches the agent either way.
	Agent string

	// Repo is the config the window was opened for, empty for a window treewright
	// did not open. A scratch name means something only within one repository —
	// two of them each having an "ask" is the ordinary case — so this is what
	// Scratch filters on, and what tells `signal` the window it is running in
	// belongs to the repository it resolved.
	Repo string

	// SessionWindows is how many windows the session holding this one has, which
	// is what LastInSession reads.
	//
	// It rides in the pane listing rather than being asked per window, because
	// the callers ask it of a whole table at once: `ls --json` over a dozen
	// worktrees would otherwise pay a dozen extra round trips to the server for
	// a number every one of those panes was already able to report.
	//
	// Only Windows fills it. A window fresh from NewWindow reports 0, and
	// nothing asks — the question is about a session as it stands, and the
	// answer for a window created a moment ago is one nobody is waiting on.
	SessionWindows int

	// Yielded says the agent in this window has run `treewright yield`
	// since it last took on work: that it has nothing in flight that closing
	// the window would lose. It is the one answer the base window's closes wait
	// for, and like State it lives on the window, so an agent that dies takes
	// its answer with it.
	Yielded bool

	// Hold is the line a hold on this window gives a person — "a command queued
	// for you" — and empty while nothing holds it. A hold is the agent in it
	// having queued a command for its person; while one stands, a `done` from
	// that agent shows as `waiting`. See AgentHoldOption.
	Hold string
}

// Available reports whether tmux is installed. Every operation here needs it, and
// callers fall back to telling the user what to run by hand.
func Available() bool {
	_, err := exec.LookPath("tmux")
	return err == nil
}

// Inside reports whether treewright is running inside a tmux client. It decides
// whether there is a client to move: outside one, windows can still be created
// and selected, but nothing can be brought to the foreground.
func Inside() bool { return os.Getenv("TMUX") != "" }

// serverArgs points tmux at a particular server when TREEWRIGHT_TMUX_LABEL names
// one, for a user who runs `tmux -L work` rather than the default server.
//
// Inside a client no flag is needed: tmux reads the socket path out of $TMUX
// itself, so calls already reach the server treewright is running under.
func serverArgs() []string {
	if label := os.Getenv("TREEWRIGHT_TMUX_LABEL"); label != "" {
		return []string{"-L", label}
	}
	return nil
}

func run(args ...string) (string, error) {
	full := append(serverArgs(), args...)
	cmd := exec.Command("tmux", full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", wrapExecErr(full, &stderr, err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// wrapExecErr shapes a failed tmux invocation into one error: the command, what
// tmux said on stderr when it said anything, and the exec error underneath —
// without the stderr a failure reads only as "exit status 1".
func wrapExecErr(full []string, stderr *bytes.Buffer, err error) error {
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return fmt.Errorf("tmux %s: %s (%w)", strings.Join(full, " "), msg, err)
	}
	return fmt.Errorf("tmux %s: %w", strings.Join(full, " "), err)
}

// exact renders a session name as a target tmux will match whole rather than as
// a prefix. See the package comment: without it, "api" finds "api-gateway".
//
// It only means "this session" where a session is what the target is for. Given a
// window or pane target it is read as a name to match, and matches nothing —
// silently, with no error — which is why window targets here are either a window
// id or a session followed by a colon.
func exact(session string) string { return "=" + session }

// SessionName makes a name usable as a tmux session name.
//
// Periods and colons are the separators in a target spec — "session:window.pane"
// — so a session whose name contains one cannot be addressed unambiguously even
// though tmux allows it to be created. They become dashes.
func SessionName(name string) string {
	return strings.Map(func(r rune) rune {
		if r == '.' || r == ':' {
			return '-'
		}
		return r
	}, name)
}

// HasSession reports whether a session of exactly this name exists.
func HasSession(session string) bool {
	_, err := run("has-session", "-t", exact(session))
	return err == nil
}

// ServerRunning reports whether a tmux server is up, without starting one.
//
// Most tmux commands start a server when none is running — list-keys does — so a
// command that only reports has to be careful which one it asks: doctor would
// otherwise answer "is anything loaded?" by first creating the empty server that
// makes the answer no. has-session is one of the few that does not start one. With
// no server it fails to connect, and with one it answers about the current
// session, so a bare call is a clean yes or no about the server itself.
func ServerRunning() bool {
	_, err := run("has-session")
	return err == nil
}

// The user options treewright records on every window it opens. Windows treewright did
// not open have none, and read as empty.
//
// Seven are read back, and they ride in paneFormat below: the worktree and the
// scratch name, which between them are what identifies a window; the repository,
// which scopes a scratch name; the agent state, which is what the window shows
// its agent doing; the agent's name, which is how another agent reaches it
// without typing at its pane; the yield, which is that agent saying the window
// may be closed from elsewhere; and the hold, which is that agent having queued
// a command for its person. The rest are written for the user's own tmux.conf,
// where "#{@treewright_slug}" in a status line costs nothing to render and the
// alternative is a shell-out to git on every status interval.
//
// The agent state lives on the window rather than in a file because a treewright
// window runs the agent as the window's own command: the agent dying is the
// window closing is the option evaporating, so a crashed agent can never leave a
// stale "working" behind and there is nothing to garbage-collect. It is written
// by `treewright signal`, which the agent's own hooks run. The yield and the hold
// live there for the same reason, and are written by commands only the agent
// runs: `treewright yield`, and `treewright cmdq add`.
//
// AgentStateOption, AgentNameOption, YieldedOption, AgentHoldOption,
// AgentSignaledOption and WaitingMarker are exported for the one consumer
// outside this package: the held-open wrapper in internal/cli, which clears all
// of them from shell when a window outlives the agent that was signaling in it.
const (
	worktreeOption = "@treewright_worktree"
	repoOption     = "@treewright_repo"
	slugOption     = "@treewright_slug"
	branchOption   = "@treewright_branch"
	scratchOption  = "@treewright_scratch"

	// AgentStateOption holds the state a window shows: what the agent in it
	// last signaled, except that a `done` reads `waiting` while the window is
	// held. Every reader reads this one, so a status line, the AGENT column,
	// `ls --json` and the waiting marker agree. See shownState.
	AgentStateOption = "@treewright_agent_state"

	// AgentSignaledOption holds the verb the agent in a window last sent,
	// unchanged, beside the state the window shows. It is bookkeeping, promised
	// to nobody: what it is for is putting that verb back when a hold is lifted,
	// so that an agent's own `waiting` outlives the hold and only the `done` the
	// hold translated goes back to being `done`.
	AgentSignaledOption = "@treewright_agent_signaled"

	// AgentHoldOption is set while the agent in a window has a command queued
	// for its person, to a line saying so. Made by the agent's own `cmdq add`
	// and lifted when nothing it queued is left on the list. Public, for a
	// status line: that it is set is the promise, and the line is prose.
	AgentHoldOption = "@treewright_agent_hold"

	// AgentNameOption holds the name the agent in a window was launched under.
	// Written once, when the window is opened, and never by the agent — the
	// name is treewright's to give, where the state is the agent's to report.
	AgentNameOption = "@treewright_agent_name"

	// YieldedOption is set while the agent in a window has yielded it: said,
	// from inside it, that closing it would lose nothing. See Window.Yielded.
	YieldedOption = "@treewright_yielded"

	// WaitingMarker is prefixed to a window's name while its agent is waiting on
	// the user, so the one state that needs to reach you across the room shows in
	// any status line with nothing added to tmux.conf. Windows returns names with
	// the marker already stripped: the marker is display, not identity, and every
	// message, table cell, and JSON field wants the name underneath it.
	WaitingMarker = "!"
)

// paneFormat lists a pane as window name, window id, session, the repository
// and worktree its window was opened for, its scratch name, the agent state,
// the agent name, the yield and the hold recorded on it, how many windows its
// session holds, then path.
//
// The fields are tab-separated, and exactly two of them are free text tmux
// cannot be told to escape: the window name, which rename-window lets a user
// put anything into — a tab included — and the pane's path. So the two bracket
// the listing, one at each end, and between them sit only fields that cannot
// hold a tab: the id and the count are tmux's own spellings of a number, the
// state is a word from signal's closed vocabulary, the yield is a fixed value
// or nothing, the hold is a line Hold declines to write with a tab in it, and
// the four stamps are values stamp declines to write when they hold a tab. A
// fixed left-to-right
// split used to put the name in the middle, where one tab shifted the worktree,
// the state and the path each a field over; splitPaneLine now anchors on the
// shape of the fixed fields instead, so a tab at either end stays in the field
// it belongs to.
//
// The window count is here rather than asked per window because this listing is
// gathered once for a whole table. See Window.SessionWindows.
const paneFormat = "#{window_name}\t#{window_id}\t#{session_name}\t#{" + repoOption + "}\t#{" + worktreeOption + "}\t#{" +
	scratchOption + "}\t#{" + AgentStateOption + "}\t#{" + AgentNameOption + "}\t#{" + YieldedOption +
	"}\t#{" + AgentHoldOption + "}\t#{session_windows}\t#{pane_current_path}"

// fixedFields is how many fields paneFormat puts between the window name and
// the path, the window id first and the window count last. splitPaneLine
// anchors on those two, so the count is this many fields less one after the id.
const fixedFields = 10

// Windows maps each pane's working directory to the window holding it, across
// every session on the server. It is what stops `resume` from opening a second
// window on a worktree that already has one, what fills the WINDOW column of the
// ls table, and what `rm` uses to find the window left pointing at a directory it
// deleted.
//
// The whole mapping is fetched at once so that rendering a table of N worktrees
// costs one tmux invocation rather than N.
//
// Panes outside prefer are included rather than hidden: a window on this repo's
// worktree that ended up in another session is a thing to report and to switch
// to, and pretending it does not exist would open a duplicate beside it. Where
// several panes share a directory — the base window standing in a worktree's
// worktree after `treewright cd` is the everyday case — Window.beats decides
// between them.
//
// Scratch windows are never in it. See parsePanes for why, and Scratch for where
// they are found instead.
func Windows(prefer string) map[string]Window {
	out, err := listPanes()
	if err != nil {
		// No server running, or no tmux at all: nothing is open.
		return nil
	}
	return parsePanes(out, prefer)
}

// Scratch maps the name of each of a repository's scratch windows to the window,
// across every session on the server, as Windows does for worktrees.
//
// A function of its own rather than a second set of keys in Windows' map, and
// that is the point of it rather than a matter of taste. One map keyed by a
// directory and a name at once is a type that lies about what its keys are —
// and, worse, a consumer that must never be handed a scratch window could be
// handed one by nothing more than a name that happens to look like a path. The
// base window, `restore`, `signal`'s directory fallback and the guard's view of
// the worktrees all read Windows, and none of them can grow a dependency on
// scratch windows by accident while this is the only way to get one.
//
// It takes the repository rather than a session because a scratch name means
// something only within one: two repositories each with an "ask" is ordinary,
// and a session is not a repository's alone once tmux_session has pointed two
// configs at the same one. A window that has been moved into some other session
// is still found, for the reason Windows keeps one — it is still this
// repository's window, and pretending otherwise would let a second one be
// opened under the same name.
func Scratch(repo string) map[string]Window {
	out, err := listPanes()
	if err != nil {
		return nil
	}
	return parseScratch(out, repo)
}

// listPanes is the listing both indexes are built from.
func listPanes() (string, error) { return run("list-panes", "-a", "-F", paneFormat) }

// olderWindow compares window ids by creation rather than as text, so "@9" comes
// before "@10". tmux never spells one otherwise, but an id that does not parse
// falls back to a string comparison: arbitrary, and stable, which is the property
// being bought here.
func olderWindow(a, b string) bool {
	na, errA := strconv.Atoi(strings.TrimPrefix(a, "@"))
	nb, errB := strconv.Atoi(strings.TrimPrefix(b, "@"))
	if errA == nil && errB == nil {
		return na < nb
	}
	return a < b
}

// parsePanes turns the pane listing into a directory-to-window map. Split out so
// the field handling and the preference order can be tested without a running
// tmux server.
func parsePanes(out, prefer string) map[string]Window {
	if out == "" {
		return nil
	}
	best := make(map[string]Window)
	stake := func(dir string, w Window) {
		if dir == "" {
			return
		}
		if held, taken := best[dir]; taken && !w.beats(held, dir, prefer) {
			return
		}
		best[dir] = w
	}

	for line := range strings.SplitSeq(out, "\n") {
		w, path, ok := splitPaneLine(line)
		if !ok {
			continue
		}
		// A scratch window claims no directory at all — neither the one its pane
		// stands in nor the one it was opened on. It stands in the base checkout
		// without answering for it, and that is what keeps `base`, `close base`,
		// `send base`, `ls` and `restore` correct without any of them learning
		// that scratch windows exist: every one of them asks this map for the
		// window on the main checkout, and the only window that can answer is the
		// base window.
		//
		// Skipping is the only version of this that is true. A low rank would not
		// do it: stake takes a window whenever the directory is unclaimed and
		// consults beats only on a collision, so a scratch window would still win
		// the main checkout whenever the base window was closed — and `base` would
		// switch to it rather than opening the window it was asked for. Leaving
		// the worktree stamp staked at its usual rank is worse again, a tie with
		// the base window broken by session and then by age, which the base window
		// wins until the day it is closed and reopened.
		if w.Scratch != "" {
			continue
		}
		stake(path, w)
		// A window treewright opened answers for its own worktree wherever its pane
		// is standing, so cd-ing a pane out of the directory no longer orphans the
		// worktree's window and has a second one opened beside it.
		stake(w.Worktree, w)
	}

	if len(best) == 0 {
		return nil
	}
	return best
}

// parseScratch turns the pane listing into a name-to-window map of one
// repository's scratch windows. Split out, as parsePanes is, so it can be tested
// without a server.
//
// Every pane of a window reports the same name, which is the one collision that
// is ordinary. Two windows under one name should not happen — `scratch` refuses a
// name already open — but a hand-set option or a race can arrange it, and the
// older window answers then, which is arbitrary and stable in the way olderWindow
// already is for directories.
func parseScratch(out, repo string) map[string]Window {
	found := make(map[string]Window)
	for line := range strings.SplitSeq(out, "\n") {
		w, _, ok := splitPaneLine(line)
		if !ok || w.Scratch == "" || w.Repo != repo {
			continue
		}
		if held, taken := found[w.Scratch]; taken && !olderWindow(w.ID, held.ID) {
			continue
		}
		found[w.Scratch] = w
	}
	if len(found) == 0 {
		return nil
	}
	return found
}

// splitPaneLine reads one line of the pane listing back into a window and its
// pane's path.
//
// The name and the path are the two fields a tab cannot be kept out of, and
// paneFormat puts them at the two ends with the tabless fields between. Neither
// end can be split off by counting, since either may have added tabs of its own
// — so the fixed run is found by its shape instead: a window id is "@" then
// digits and the window count at the far end of the run is digits, a pair
// nothing in a name matches by accident without also faking every field between.
// Everything before that run is the name, everything after it the path. A line
// no anchor fits is skipped whole, which reads as "no such window" — the honest
// answer for a line that cannot be trusted field by field, where the old fixed
// split answered with the worktree, state and path each one field over.
func splitPaneLine(line string) (w Window, path string, ok bool) {
	fields := strings.Split(line, "\t")
	last := fixedFields - 1 // the window count, counted from the id
	for idx := 1; idx+last < len(fields)-1; idx++ {
		if !isWindowID(fields[idx]) || !allDigits(fields[idx+last]) {
			continue
		}
		// The count is digits by the check above, so Atoi cannot fail short of
		// overflow — and zero reads as "not the last window", which is the right
		// way to be wrong about the one caveat it feeds.
		windows, _ := strconv.Atoi(fields[idx+last])
		return Window{
			ID:      fields[idx],
			Session: fields[idx+1],
			// The waiting marker comes off here, once, so the name every consumer
			// sees is the one underneath treewright's own punctuation.
			Name:           strings.TrimPrefix(strings.Join(fields[:idx], "\t"), WaitingMarker),
			Repo:           fields[idx+2],
			Worktree:       fields[idx+3],
			Scratch:        fields[idx+4],
			State:          fields[idx+5],
			Agent:          fields[idx+6],
			Yielded:        fields[idx+7] != "",
			Hold:           fields[idx+8],
			SessionWindows: windows,
		}, strings.Join(fields[idx+fixedFields:], "\t"), true
	}
	return Window{}, "", false
}

// isWindowID reports that a field is a tmux window id — "@" then digits, the
// only spelling tmux uses.
func isWindowID(s string) bool {
	return len(s) > 1 && s[0] == '@' && allDigits(s[1:])
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// NewSession creates a repository's session, detached, holding one window. The
// session is created detached even when treewright is running inside tmux, because
// moving the client to it is Focus's job and a caller may not want to be moved.
func NewSession(s Spec) (Window, error) {
	args := []string{"new-session", "-d", "-s", s.Session, "-c", s.Dir, "-n", s.Name, "-P", "-F", "#{window_id}"}
	return newWindow(s, args)
}

// NewWindow opens a window in an existing session.
func NewWindow(s Spec) (Window, error) {
	args := []string{"new-window", "-t", exact(s.Session) + ":", "-c", s.Dir, "-n", s.Name, "-P", "-F", "#{window_id}"}
	return newWindow(s, args)
}

// newWindow runs a window-creating command and settles the new window's options.
//
// The command is handed to tmux as a single argument, so a multi-word value like
// "claude --continue" is run through the shell as written. A blank one is omitted
// entirely rather than passed as an empty string, which would have tmux run
// nothing and close the window immediately.
//
// automatic-rename is then switched off, or tmux renames the window after
// whatever process is running and the chosen name disappears. It is set on the
// new window by id: the window is not necessarily current — it is in a session
// this client may not be attached to — so an untargeted option would land on some
// other window entirely. Every option below is set the same way, and for the same
// reason.
//
// All of it is best-effort but the scratch name. The window exists once tmux has
// answered with its id, and a window that is merely missing a stamp still works:
// it is matched by the directory its pane is standing in, which is what every
// window was matched by before stamps existed. A scratch window is the exception,
// because being matched by its directory is exactly what it must not be.
func newWindow(s Spec, args []string) (Window, error) {
	if strings.TrimSpace(s.Command) != "" {
		args = append(args, s.Command)
	}
	id, err := run(args...)
	if err != nil {
		return Window{}, err
	}
	// First, so the moment a scratch window stands unstamped on the main checkout
	// is as short as it can be made, and the one stamp whose absence is not
	// harmless: a scratch window that missed it would be read as a window on the
	// main checkout, and so as the base window — `base` would switch to it and
	// `close base` would close it. So a failure takes the window down rather than
	// leaving it to be mistaken, unless it has gone already: a command that exits
	// at once closes its window before there is anything to stamp, and that is
	// the "closed as soon as it opened" the caller reports for any window. The
	// kill succeeding is how "still there" is known.
	if s.Scratch != "" {
		if err := stampOrFail(id, scratchOption, s.Scratch); err != nil && KillWindow(id) == nil {
			return Window{}, err
		}
	}
	// tmux switches automatic-rename off by itself when -n names a window, so this
	// only matters on versions that do not.
	_, _ = run("set-window-option", "-t", id, "automatic-rename", "off")

	// The worktree stamp is what makes a window's identity survive the user:
	// rearranging windows no longer changes which one a worktree resolves to, a
	// pane that cd's elsewhere keeps the window it belongs to, and a second pane
	// that cd's in does not take the worktree's window over.
	stamp(id, worktreeOption, s.Dir)
	stamp(id, repoOption, s.Repo)
	stamp(id, slugOption, s.Slug)
	stamp(id, branchOption, s.Branch)
	// Best-effort like the rest. A window missing it reads as an agent with no
	// name, which is answered by typing at its pane — the way every agent was
	// reached before names were given, and still a way that reaches it.
	stamp(id, AgentNameOption, s.Agent)

	return Window{ID: id, Session: s.Session, Name: s.Name, Worktree: s.Dir, Scratch: s.Scratch, Repo: s.Repo, Agent: s.Agent}, nil
}

// Stamped reports that treewright opened this window. It gates the things
// treewright may do to its own windows but not to one the user happened to open
// on a worktree's directory, such as decorating the name.
func (w Window) Stamped() bool { return w.Worktree != "" }

// LastInSession reports that this is the only window in its session, so that
// closing it ends the session too — which moves an attached client to another
// session or detaches it altogether. Worth saying before it happens.
func (w Window) LastInSession() bool { return w.SessionWindows == 1 }

// rank scores how strong w's claim on dir is. A window treewright opened on this
// very worktree says so; a window treewright did not open says nothing; and a
// window opened on a different worktree is positive evidence against — its shell
// has wandered in here, but it is still the other worktree's window, and closing
// it or switching to it in this one's name would be wrong.
func (w Window) rank(dir string) int {
	switch w.Worktree {
	case dir:
		return 2
	case "":
		return 1
	default:
		return 0
	}
}

// beats reports whether w is a better answer for dir than held.
//
// Rank first, then the repository's own session, then the older window. Nothing
// consults the order of the listing, which is the bug this replaced:
// list-panes -a walks windows in index order, so two windows standing in one
// directory resolved to whichever the user had arranged first — a wrong name in
// `ls`, the wrong window focused by `resume`, and the wrong window offered up for
// closing by `rm`, all changing under a swap-window.
func (w Window) beats(held Window, dir, prefer string) bool {
	if a, b := w.rank(dir), held.rank(dir); a != b {
		return a > b
	}
	if a, b := w.Session == prefer, held.Session == prefer; a != b {
		return a
	}
	return olderWindow(w.ID, held.ID)
}

// Signal records the verb the agent in a window sent, and shows the state that
// follows from it. An empty verb is the agent leaving, which takes the verb, the
// state and the hold off together: nobody is left in the window to be doing
// anything, or to be waiting on a queued command.
//
// It is one tmux invocation, the recording and the showing both, for the reason
// show gives.
func Signal(w Window, verb string) error {
	if verb == "" {
		return runAll(append([][]string{
			unset(w.ID, AgentSignaledOption),
			unset(w.ID, AgentHoldOption),
			unset(w.ID, AgentStateOption),
		}, show(w)...)...)
	}
	return runAll(append([][]string{setOption(w.ID, AgentSignaledOption, verb)}, show(w)...)...)
}

// Hold puts a hold on a window, with the line it gives a person, and shows
// what follows: a `done` already recorded there reads `waiting` from now on.
// Called again on a held window, it changes the line — the count in it — and
// nothing else.
//
// The line rides in the pane listing, so a tab is refused for the reason stamp
// refuses one.
func Hold(w Window, line string) error {
	if line == "" || strings.ContainsRune(line, '\t') {
		return fmt.Errorf("a hold needs a line without a tab in it, not %q", line)
	}
	return runAll(append([][]string{setOption(w.ID, AgentHoldOption, line)}, show(w)...)...)
}

// Release lifts a window's hold, and shows what follows: the verb its agent
// last sent, as it sent it.
func Release(w Window) error {
	return runAll(append([][]string{unset(w.ID, AgentHoldOption)}, show(w)...)...)
}

// Held lists every window on the server that carries a hold, once each
// whatever number of panes it has. It is what a release starts from: the
// windows that have a hold to lift, rather than the windows an entry names,
// which may since have closed or been reused.
func Held() []Window {
	out, err := listPanes()
	if err != nil {
		return nil
	}
	return parseHeld(out)
}

// parseHeld is Held without the server, so it can be tested without one.
func parseHeld(out string) []Window {
	var held []Window
	seen := make(map[string]bool)
	for line := range strings.SplitSeq(out, "\n") {
		w, _, ok := splitPaneLine(line)
		if !ok || w.Hold == "" || seen[w.ID] {
			continue
		}
		seen[w.ID] = true
		held = append(held, w)
	}
	return held
}

// The two words of signal's vocabulary that the shown state is worked out
// with. internal/cli holds the vocabulary; these are the one translation a hold
// makes, and the one state that marks a window's name.
const (
	doneState    = "done"
	waitingState = "waiting"
)

// shownState is the state a window shows, as a format tmux works out from what
// is on the window: the verb its agent last sent, except that `done` reads
// `waiting` while the window is held.
const shownState = "#{?#{==:#{" + AgentSignaledOption + "}," + doneState + "},#{?" + AgentHoldOption + "," +
	waitingState + "," + doneState + "},#{" + AgentSignaledOption + "}}"

// show is the end of every write to a window's agent state, signal's and a
// hold's: the state the window shows, worked out again from what is on it, and
// the marker put on or taken off its name to match.
//
// Both are worked out by tmux, inside the invocation that made the change,
// rather than by the caller from what it read a moment before. Two writers reach
// one window: the agent's hooks, through signal, and the person seeing to a
// queued command, through a release from a popup at any moment. A release that
// worked the state out from a read could see `done`, lose the race to a
// `working` landing, and then write `done` over it. Worked out by tmux, each
// invocation's answer comes from the options as they stand when it runs, so the
// last one to run is right whatever order they arrived in. tmux runs one
// client's commands through to the end before another's, and if-shell -F puts
// the command it chooses straight after itself, so nothing lands between a
// condition and its write.
//
// The state is worked out only where a verb has been recorded. A window whose
// agent last signaled under a treewright from before verbs were kept keeps the
// state that treewright left, which is truer than none. Its agent's next signal
// records a verb.
//
// The marker goes only on a window treewright opened. The name of one the user
// opened on a worktree's directory is theirs, however good the cause. The
// marker is put on or taken off by renaming to the name with or without it:
// Windows strips the marker as it parses, so the caller knows the name
// underneath, and renaming a window to the name it already has is a no-op tmux
// does not mind.
func show(w Window) [][]string {
	steps := [][]string{{
		"if-shell", "-F", "-t", w.ID, "#{" + AgentSignaledOption + "}",
		"set-window-option -F -t " + w.ID + " " + AgentStateOption + " " + commandQuote(shownState),
	}}
	if w.Stamped() {
		steps = append(steps, []string{
			"if-shell", "-F", "-t", w.ID, "#{==:#{" + AgentStateOption + "}," + waitingState + "}",
			"rename-window -t " + w.ID + " " + commandQuote(WaitingMarker+w.Name),
			"rename-window -t " + w.ID + " " + commandQuote(w.Name),
		})
	}
	return steps
}

// commandQuote quotes a word for tmux's own command language, which is how
// if-shell reads the commands it is handed. Inside single quotes tmux reads
// every character as itself, as a POSIX shell does, and a quote of the word's
// own is closed over, escaped and reopened the same way.
func commandQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// setOption sets a user option on a window.
func setOption(id, option, value string) []string {
	return []string{"set-window-option", "-t", id, option, value}
}

// unset takes a user option off a window.
//
// Taken off means unset rather than written as "": an option that was never set
// is the honest record for a window nothing is signaling about, and it is also
// what keeps the base case — no agent anywhere — indistinguishable from a fresh
// window, which is what it is. -q, because unsetting an option that is not there
// is the caller saying "make it so", not a mistake to report.
func unset(id, option string) []string {
	return []string{"set-window-option", "-q", "-u", "-t", id, option}
}

// runAll runs commands as one tmux invocation, each separated from the next as
// tmux separates them on its command line. tmux stops at the first that fails,
// which here is a window that has closed since it was found: nothing after that
// has anything to act on either.
func runAll(commands ...[]string) error {
	var args []string
	for i, c := range commands {
		if i > 0 {
			args = append(args, ";")
		}
		args = append(args, c...)
	}
	_, err := run(args...)
	return err
}

// SetYielded records that the agent in a window has yielded it, or takes the
// yield back. Taken back means unset, for the reason unset gives.
func SetYielded(id string, yielded bool) error {
	if !yielded {
		_, err := run(unset(id, YieldedOption)...)
		return err
	}
	_, err := run("set-window-option", "-t", id, YieldedOption, "1")
	return err
}

// stamp records one value on a window as a user option.
//
// An empty value is left unset rather than written as "": tmux answers with the
// empty string either way, and an option that was never set is the honest record
// of something treewright does not know — the base window's slug and branch.
//
// A value holding a tab goes unstamped, because the stamps read back each come
// back as one tab-separated field of the pane listing, where only the last
// field, the path, can carry one. The options not read back could carry a tab
// safely, but one rule for all of them is easier to keep true than two.
func stamp(id, option, value string) { _ = stampOrFail(id, option, value) }

// stampOrFail is stamp for the one caller that cannot shrug off a failure.
func stampOrFail(id, option, value string) error {
	if value == "" {
		return nil
	}
	if strings.ContainsRune(value, '\t') {
		return fmt.Errorf("%s cannot hold a tab: %q", option, value)
	}
	_, err := run("set-window-option", "-t", id, option, value)
	return err
}

// CurrentSession names the session the calling client is attached to, or ""
// when treewright cannot tell — outside tmux, or without a $TMUX_PANE to ask
// through.
//
// The caller's own pane is what gets asked, through the $TMUX_PANE every pane
// carries, rather than tmux being left to work out who is calling. Untargeted,
// display-message answers about the most recently active session — which is the
// caller's own only by coincidence, and the coincidence breaks in exactly the
// case that matters here: another session created or touched a moment ago is the
// one tmux names, so "am I already in this session?" comes back yes about a
// session the client is not in, and the move that should have happened does not.
// A missing $TMUX_PANE is therefore answered with "" rather than with that
// guess, as CurrentWindow answers it: the callers use this to skip a
// switch-client, and "" makes them attempt the move and find out for certain
// instead of skipping it on a name tmux guessed.
func CurrentSession() string {
	if !Inside() {
		return ""
	}
	pane := os.Getenv("TMUX_PANE")
	if pane == "" {
		return ""
	}
	name, err := run("display-message", "-p", "-t", pane, "#{session_name}")
	if err != nil {
		// A $TMUX_PANE left over from a pane that has closed. Reporting no session
		// is right for the same reason: the caller then tries to move a client and
		// finds out for certain, rather than acting on a name tmux guessed.
		return ""
	}
	return name
}

// CurrentWindow names the window the calling pane is in, or "" when treewright
// cannot tell — outside tmux, or in a pane tmux no longer knows about.
//
// The caller's own pane is asked through $TMUX_PANE, for the reason CurrentSession
// gives: untargeted, display-message answers about the most recently active
// window, which is the caller's own only by coincidence. A missing $TMUX_PANE is
// answered with "" rather than with that guess, because the caller is deciding
// whether a window it found is merely the one it is being typed into, and a
// guessed id would have it disown a window that is nothing to do with the caller.
func CurrentWindow() string {
	if !Inside() {
		return ""
	}
	pane := os.Getenv("TMUX_PANE")
	if pane == "" {
		return ""
	}
	id, err := run("display-message", "-p", "-t", pane, "#{window_id}")
	if err != nil {
		return ""
	}
	return id
}

// CallersWindow is the window the calling pane is in, the whole of it rather
// than CurrentWindow's id — and ok=false wherever CurrentWindow would answer "".
//
// It is what `signal` asks first. The window an agent is running in is the one
// its state belongs on, and before there were scratch windows the directory the
// agent stood in named that window closely enough: one window per checkout. A
// scratch agent stands in the base checkout beside the base window's agent, so
// the directory names the wrong one, and only the pane knows which it is.
//
// One call rather than CurrentWindow's id and a lookup: the pane is asked for
// the same listing Windows reads, so what comes back is parsed by the same code
// and carries the same fields. Asked of a pane, display-message answers about
// that pane's own window, which is the exactness CurrentWindow's comment is
// about.
func CallersWindow() (Window, bool) {
	if !Inside() {
		return Window{}, false
	}
	pane := os.Getenv("TMUX_PANE")
	if pane == "" {
		return Window{}, false
	}
	out, err := run("display-message", "-p", "-t", pane, paneFormat)
	if err != nil {
		return Window{}, false
	}
	w, _, ok := splitPaneLine(out)
	return w, ok
}

// ReachesCallersServer reports whether a tmux command given these server flags
// would reach the server the calling pane is on: label is -L's value and
// socket is -S's, either empty when the command did not pass it. It is false
// outside tmux, where the caller is on no server.
//
// The socket is resolved the way tmux itself resolves one. -S names it
// outright; -L names a socket in tmux's socket directory, which is
// $TMUX_TMPDIR — /tmp when that is unset — with tmux-<uid> under it, the
// directory resolved through its symlinks as tmux resolves it; and with
// neither, the command reaches the server in $TMUX, which is the caller's own.
// So `tmux -L default kill-server` is the caller's server when the caller is on
// the default one, and `tmux -L twscratch kill-server` is somebody else's.
//
// A relative -S is taken as written, relative to this process: the caller
// knows the directory the command runs in, and resolves it first.
func ReachesCallersServer(label, socket string) bool {
	own := callersSocket()
	if own == "" {
		return false
	}
	switch {
	case socket != "":
	case label != "":
		socket = filepath.Join(socketDir(), label)
	default:
		return true
	}
	return sameSocket(socket, own)
}

// callersSocket is the socket of the server the calling pane is on: $TMUX up to
// its first comma, the rest being the server's pid and the session's index.
func callersSocket() string {
	socket, _, _ := strings.Cut(os.Getenv("TMUX"), ",")
	return socket
}

// socketDir is the directory a labelled server's socket is made in. See
// ReachesCallersServer.
func socketDir() string {
	base := os.Getenv("TMUX_TMPDIR")
	if base == "" {
		base = "/tmp"
	}
	return filepath.Join(base, "tmux-"+strconv.Itoa(os.Getuid()))
}

// sameSocket compares two socket paths by the directory each is in, resolved,
// and the name. The directory rather than the whole path because a socket that
// has not been made yet — a scratch server nobody has started — has no path to
// resolve, and on macOS /tmp is itself a symlink to /private/tmp.
func sameSocket(a, b string) bool {
	resolved := func(p string) string {
		p = filepath.Clean(p)
		if dir, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
			return filepath.Join(dir, filepath.Base(p))
		}
		return p
	}
	return resolved(a) == resolved(b)
}

// Focus brings a window to the foreground, following it across sessions.
//
// select-window works with no client attached, so this is still worth doing
// outside tmux: it leaves the window current in its session, and whoever attaches
// later arrives on it. switch-client is the part that needs a client, and is
// skipped when the window is already in the session this one is in.
func Focus(w Window) error {
	if err := Select(w); err != nil {
		return err
	}
	if !Inside() || w.Session == "" || w.Session == CurrentSession() {
		return nil
	}
	return SwitchTo(w.Session)
}

// Select makes a window current in its own session and moves no client to it.
// It is Focus without the switch-client half.
//
// What wants it is a caller opening many windows at once. `restore` opens one
// per worktree, and focusing each in turn would drag an attached client through
// every one of them — a switch-client per window, arriving as the session
// flickering past under somebody's hands. The window it should end on is the
// base window, and this is how that is said: the others are created, this one is
// selected, and whoever attaches lands there.
//
// tmux makes a new window current in its session by itself, so selecting the
// last one opened would be a no-op — which is exactly why this is needed. Left
// alone, the window a restored session opens on is whichever worktree sorted
// last.
func Select(w Window) error {
	_, err := run("select-window", "-t", w.ID)
	return err
}

// SwitchTo moves the calling client to a session, leaving whichever window is
// current there current. That is what separates attaching to a repository from
// selecting one of its windows: you arrive where you left off, not somewhere
// treewright chose.
func SwitchTo(session string) error {
	if _, err := run("switch-client", "-t", exact(session)); err != nil {
		// Both wrapped: callers match on ErrNotFollowed, and tmux's own refusal is
		// the half that says why, so neither should be flattened into text.
		return fmt.Errorf("%w: %w", ErrNotFollowed, err)
	}
	return nil
}

// AttachArgs is the argument list that attaches a terminal to a session, server
// flags included.
//
// Returned rather than run, because attaching is the one tmux command treewright
// does not want the output of: tmux takes the terminal over for as long as the
// client stays attached, so the caller has to hand it the streams it inherited
// instead of the pipes run uses.
func AttachArgs(session string) []string {
	return append(serverArgs(), "attach-session", "-t", exact(session))
}

// HasBindings reports whether any key binding runs treewright, which is how the
// tmux-side integration announces itself. Unlike the shell integration, which
// can only be inferred, a binding is a thing the server holds and can be asked
// about.
//
// The error is a server that did not answer, which is not the same as an
// integration that is not loaded — there is nothing for it to be loaded into yet.
func HasBindings() (bool, error) {
	out, err := run("list-keys")
	if err != nil {
		return false, err
	}
	return strings.Contains(out, "treewright"), nil
}

// ServerOption reads a global user option — a name beginning with "@" — off the
// running server, or "" when nothing has set it.
//
// It takes the name rather than declaring one, because the options treewright
// asks about here are set by text treewright prints for a server to source:
// internal/tmuxinit owns the line, so it owns the spelling, and this is only the
// reader. tmux answers an unset user option with an error rather than an empty
// value, which is the same "nobody set it" this returns "" for.
//
// Only ask once a server is known to be running: like list-keys, show-options
// starts one otherwise, and a question about what a server holds would bring the
// emptiness it then reports into existence.
func ServerOption(name string) string {
	value, err := run("show-options", "-gv", name)
	if err != nil {
		return ""
	}
	return value
}

// Bindings are the prefix keys treewright's popups are on, with "" for any
// that nothing is bound to.
type Bindings struct {
	Resume  string // the worktree picker
	New     string // the new-worktree prompt
	Reviews string // the reviews plugin's picker
	Cmdq    string // the cmdq plugin's list
}

// BoundKeys reports which prefix keys currently run treewright's popups — the
// worktree picker, the new-worktree prompt and the plugins' — as the server
// holds them.
//
// It exists so that reloading the integration can put the bindings back on the
// keys they are on rather than on the defaults. A user who moved them with
// --resume-key did so in their tmux.conf, and a reload that silently bound G and
// N as well would hand back the keys they deliberately gave up — including,
// where those keys are now something else of theirs, by taking them.
//
// The same caveat as ServerOption: ask only once a server is up, since list-keys
// starts one.
func BoundKeys() Bindings {
	out, err := run("list-keys", "-T", "prefix")
	if err != nil {
		return Bindings{}
	}
	// The same match popup.go uses to name a key in a hint. " new " and " resume"
	// each appear in one binding's command and in neither's surroundings: the
	// prompt in the new binding spells "new worktree:" against a quote rather
	// than a space. " reviews" and " cmdq" end the plugins' bindings the way
	// " resume" ends the picker's, and appear in none of the others.
	return Bindings{
		Resume:  parseBoundKey(out, "treewright", " resume"),
		New:     parseBoundKey(out, "treewright", " new "),
		Reviews: parseBoundKey(out, "treewright", " reviews"),
		Cmdq:    parseBoundKey(out, "treewright", " cmdq"),
	}
}

// Prefix is the key that introduces a tmux binding, as tmux spells it — "C-b"
// by default, whatever the user chose otherwise. Empty outside tmux.
func Prefix() string {
	if !Inside() {
		return ""
	}
	key, err := run("show-options", "-g", "-v", "prefix")
	if err != nil {
		return ""
	}
	return key
}

// KeyBoundTo names the prefix key whose command mentions all of match, or ""
// when none does.
//
// It exists so that treewright can tell a reader which key does the thing being
// described, without knowing which key that is: the bindings are the user's to
// move, and the ones printed by tmux-init can be renamed on the way in. Asking
// the server is the only answer that stays true.
//
// Nothing is asked outside tmux, both because a hotkey is no use to someone who
// is not in it and because list-keys starts a server when none is running —
// which would be a mention of a keyboard shortcut bringing a tmux server into
// existence.
func KeyBoundTo(match ...string) string {
	if !Inside() {
		return ""
	}
	out, err := run("list-keys", "-T", "prefix")
	if err != nil {
		return ""
	}
	return parseBoundKey(out, match...)
}

// parseBoundKey picks the key out of a list-keys listing. Split out because the
// shape of that listing is the only thing here worth testing, and it can be
// tested without a server.
//
// Every line reads "bind-key [-r] -T <table> <key> <command...>", so the key is
// whatever follows the table name, and the command is the rest.
func parseBoundKey(listing string, match ...string) string {
	for line := range strings.SplitSeq(listing, "\n") {
		fields := strings.Fields(line)
		// -T is followed by the table's name, then the key, then the command.
		table := slices.Index(fields, "-T")
		if table < 0 || table+3 >= len(fields) {
			continue
		}
		command := strings.Join(fields[table+3:], " ")
		if !containsAll(command, match...) {
			continue
		}
		return unquoteKey(fields[table+2])
	}
	return ""
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

// unquoteKey undoes the quoting list-keys applies to a key that would otherwise
// be ambiguous in its own output: ";" comes back as "\;", and "C-;" as the
// double-quoted "C-;". What a reader has to press is neither of those.
func unquoteKey(key string) string {
	if len(key) > 1 && strings.HasPrefix(key, `"`) && strings.HasSuffix(key, `"`) {
		key = key[1 : len(key)-1]
	}
	return strings.TrimPrefix(key, `\`)
}

// Source loads a block of tmux configuration into the running server.
//
// tmux reads configuration from a file rather than from a pipe, so this writes a
// temporary one and points source-file at it. The file is the same text
// `treewright tmux-init` prints, so what a user reads is what a server gets.
func Source(conf string) error {
	f, err := os.CreateTemp("", "treewright-*.tmux")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.WriteString(conf); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_, err = run("source-file", f.Name())
	return err
}

// PopupEnv is set on whatever a popup runs, so it can tell where it is. tmux
// offers nothing that distinguishes a popup from an ordinary pane, and the
// difference matters to anything about to print a message the popup will hold on
// screen afterwards.
const PopupEnv = "TREEWRIGHT_POPUP"

// Popup runs a command in a tmux popup of an exact size, in dir, drawn on client.
//
// The size is given in cells because that is all tmux accepts — -w and -h take a
// number or a percentage of the terminal, and a percentage is the wrong unit for
// anything whose contents do not grow with the terminal.
//
// client matters whenever this is reached from outside tmux, which is how a key
// binding gets here: run-shell spawns a process with no association to the client
// that triggered it, so tmux falls back to the most recently active one, and with
// two terminals attached the popup opens over whichever has been busier. Naming
// the client puts it where the key was pressed. An empty client leaves the choice
// to tmux, which is right when there is only one.
//
// -EE rather than -E: a single -E closes the popup however the command exited, so
// anything it reported on the way out is gone before it can be read. Doubled,
// tmux closes it only on success.
func Popup(client, dir, command string, width, height int) error {
	full := append(serverArgs(), popupArgs(client, dir, command, width, height)...)
	cmd := exec.Command("tmux", full...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return nil
	}
	// display-popup exits with the status of whatever ran inside it. Under -EE
	// that is doubly true: the popup stays up on a failure, so by the time this
	// returns the user has read the message and dismissed it themselves. Passing
	// that status on made the caller fail too, and a key binding running through
	// run-shell then put tmux's own "returned 1" notice on screen — a second
	// overlay reporting, in the abstract, what the first had just said plainly.
	//
	// tmux's own refusals are different and worth keeping: no client to draw on,
	// a size it will not take. Those arrive with a message on stderr, where the
	// inner command's exit status arrives with nothing.
	if strings.TrimSpace(stderr.String()) == "" {
		return nil
	}
	return wrapExecErr(full, &stderr, err)
}

// ClientSize is the size of a client's terminal in cells, for a popup that
// takes most of it: client as Popup takes one, "" for the current client.
// ok is false wherever tmux cannot say — outside tmux with no client named.
func ClientSize(client string) (width, height int, ok bool) {
	args := []string{"display-message", "-p"}
	if client != "" {
		args = append(args, "-c", client)
	}
	out, err := run(append(args, "#{client_width} #{client_height}")...)
	if err != nil {
		return 0, 0, false
	}
	w, h, found := strings.Cut(strings.TrimSpace(out), " ")
	width, werr := strconv.Atoi(w)
	height, herr := strconv.Atoi(h)
	if !found || werr != nil || herr != nil || width <= 0 || height <= 0 {
		return 0, 0, false
	}
	return width, height, true
}

// popupArgs builds that command line. Split out because opening a popup needs a
// client to draw on, which a headless test has none of — so the flags are checked
// here instead, where they can be.
func popupArgs(client, dir, command string, width, height int) []string {
	args := []string{
		"display-popup", "-EE",
		"-w", strconv.Itoa(width), "-h", strconv.Itoa(height),
		// So the command can tell it is running in a popup. It changes what is
		// worth saying: a popup that stays open because the command failed has
		// nothing on screen to say how to dismiss it, where a terminal needs no
		// such advice and would be baffled by it.
		"-e", PopupEnv + "=1",
	}
	if client != "" {
		args = append(args, "-c", client)
	}
	if dir != "" {
		args = append(args, "-d", dir)
	}
	return append(args, command)
}

// KillWindow closes a window by id.
//
// Nothing spells this command for a person to run any more. It used to be
// printed — by `rm` with nobody to prompt, and by `send` for a window whose
// agent had died — and a printed `tmux kill-window -t @3` is run from a shell
// holding none of treewright's environment, so under TREEWRIGHT_TMUX_LABEL it
// reached the default server and closed whatever @3 was there, silently and
// with exit 0. `treewright close` is the verb that replaced it, and it comes
// through here like every other tmux call.
func KillWindow(id string) error {
	_, err := run("kill-window", "-t", id)
	return err
}

// Send types one line into a window and submits it, as someone at that window's
// keyboard would. It is how a message reaches an agent whose window is already
// open, that agent being an ordinary TUI on an ordinary tty.
//
// Two calls, and both details are load-bearing in the same direction — tmux
// reads its arguments as key names unless told otherwise. Without -l a message
// beginning "Enter the amount" arrives as a keypress and three words; with -l on
// the submit, Enter arrives as five characters. Each failure is silent, and each
// puts something in somebody's session that they did not send.
//
// "--" ends the flags, so a message that starts with a dash is a message rather
// than an option tmux does not have.
//
// One line is the caller's to enforce: Enter is what submits, so a newline in
// the text posts the rest of it as further turns. Nothing here can tell whether
// that was meant, which is why cmdSend refuses it rather than this splitting it.
func Send(id, text string) error {
	if _, err := run("send-keys", "-t", id, "-l", "--", text); err != nil {
		return err
	}
	_, err := run("send-keys", "-t", id, "Enter")
	return err
}

// Capture returns the last lines of what a window's pane is showing.
//
// It is what makes "look before you type" possible: an agent sitting on a
// question with options takes the next keystrokes as the answer to it, so a
// message sent blind can pick an option nobody read. Reading the pane changes
// nothing and costs one tmux call.
//
// Only the visible pane is captured, not its scrollback, since the question is
// what the window is showing now.
func Capture(id string, lines int) (string, error) {
	out, err := run("capture-pane", "-p", "-t", id)
	if err != nil {
		return "", err
	}
	return lastLines(out, lines), nil
}

// lastLines keeps the final n lines of a capture, dropping the blank ones a
// pane's unused bottom half contributes. Split out because it is the only part
// of Capture worth testing, and it needs no server to test.
func lastLines(out string, n int) string {
	all := strings.Split(out, "\n")
	for len(all) > 0 && strings.TrimSpace(all[len(all)-1]) == "" {
		all = all[:len(all)-1]
	}
	if len(all) > n {
		all = all[len(all)-n:]
	}
	return strings.Join(all, "\n")
}
