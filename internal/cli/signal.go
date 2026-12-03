package cli

import (
	"os"
	"slices"
	"strings"

	"github.com/jay-snyder/treewright/internal/config"
	"github.com/jay-snyder/treewright/internal/git"
	"github.com/jay-snyder/treewright/internal/tmux"
)

// `signal` is the agent-state protocol's one verb: an agent's own hooks run
// `treewright signal waiting` and the window the agent is running in — failing
// that, the window belonging to the checkout it is standing in — is stamped
// with the state, shown in the AGENT column of `ls` and,
// for waiting, as a marker on the window's name. treewright never sets a state
// itself — agents write, treewright displays — and nothing clears one on focus:
// switching to a waiting window is arrival, not help, and the agent's own next
// transition is the truth.
//
// What the window shows is the verb, with one translation: while the agent's
// own `cmdq add` holds the window, a `done` shows as `waiting`, since an agent
// that ended its turn with a command queued for its person is blocked on them.
// The verb itself is kept beside the state, so lifting the hold shows exactly
// what the agent last said. See "Agent state" in docs/agents.md.
//
// The state is a tmux window option rather than a file for the reason given on
// the option's declaration in internal/tmux: the agent is the window's own
// command, so the agent dying is the option evaporating, and a crashed agent
// cannot leave a stale claim behind.

// The closed vocabulary, chosen from the human's chair — each state answers
// "what does this window want from me?". Closed like the branch-prefix list is:
// every consumer needs to know what a state means, and a vocabulary nobody
// shares is a column nobody can read.
const (
	stateWorking = "working" // busy; leave it alone
	stateWaiting = "waiting" // blocked on you — a permission prompt, a question
	stateDone    = "done"    // turn finished; there is a result to look at
	stateClear   = "clear"   // no agent state: the agent left while its window lives on
)

var signalStates = []string{stateWorking, stateWaiting, stateDone, stateClear}

// cmdSignal records an agent's state on the window it is running in.
//
// Being invoked wrong is the only loud failure. Everything else — no tmux, no
// registered repo, no window on this worktree — exits 0 in silence, because the
// hooks that run this fire in every session the agent has, in plain terminals
// and repositories treewright has never heard of, and each of those is out of
// scope rather than broken. A hook that warns about out-of-scope turns every
// such session into a nagging one, which is how integrations get ripped out.
// This is the one command deliberately outside the "a background failure needs
// somewhere to be reported" rule: a no-op signal is not a failure.
//
// `clear` is also the one state that reads its hook's payload. It is what the
// agent's SessionEnd hook runs, and a scratch session whose agent a person quit
// is over — so its record goes, and restore will not bring it back. Every other
// ending leaves the record, a killed agent above all; see forgetAQuitSession.
// Read here rather than by a hook of its own because every installed copy of
// the plugin already runs this at SessionEnd, and a new hook would be wiring no
// copy on disk has.
func cmdSignal(env *Env, args []string) error {
	positional, err := parseArgs("signal", args, nil, nil, 1)
	if err != nil {
		return err
	}
	state := at(positional, 0)
	if state == "" {
		return usageErrorf("signal", "a state is required (one of: %s)", strings.Join(signalStates, ", "))
	}
	if !slices.Contains(signalStates, state) {
		return usageErrorf("signal", "unknown state %q (one of: %s)", state, strings.Join(signalStates, ", "))
	}
	if state == stateClear {
		forgetAQuitSession(env)
	}

	w, ok := signalTarget()
	if !ok {
		return nil
	}

	verb := state
	if state == stateClear {
		// The agent leaving: the verb, the state and any hold all go, which
		// tmux.Signal is told by a verb of nothing. A cleared state is unset
		// rather than written as a fifth word.
		verb = ""
	}
	// Best-effort from here down, in keeping with the silence above: the window
	// was there a moment ago, and one that has closed since needs no state.
	//
	// The verb is recorded as sent, and the state the window shows is worked
	// out from it beside any hold on the window, which is the one thing signal
	// reads: a `done` while the agent's own `cmdq add` holds the window shows
	// as `waiting`, with the marker. That reading is the window's own option,
	// never the queue's — core consults no plugin — and the marker goes only on
	// a window treewright opened, the name of one the user opened on a
	// worktree's directory being theirs. See tmux.Signal.
	_ = tmux.Signal(w, verb)
	// A yield is current only until the agent takes on something new, and
	// `working` is the UserPromptSubmit saying it has: whatever it said about
	// the window answered for the work it had then. That includes the question
	// asking it to yield, which arrives as a prompt too — so a yield on the
	// window can only ever be the answer to the latest question. `clear` is the
	// agent leaving, and nobody is left to answer for the window at all.
	if state == stateWorking || state == stateClear {
		_ = tmux.SetYielded(w.ID, false)
	}
	return nil
}

// signalTarget finds the window the calling agent's state belongs on, reporting
// ok=false for every way the caller can be out of scope. A bool rather than an
// error, because no branch here is one: each is a session that is none of
// treewright's business, and cmdSignal answers all of them with the same
// silence.
//
// The pane is asked first. The window an agent is running in is the one it is
// reporting about, and while every checkout had one window the directory named
// it closely enough to be the whole answer. It never was quite: the base
// window's shell, walked into a worktree by `cd`, ran its agent there and
// stamped the worktree's window with that agent's state. A scratch window made
// the gap the common case — its agent stands in the base checkout, and the
// directory's answer is the base window, whose agent then wears the other one's
// "working" and "!".
//
// The pane's window is taken only when treewright opened it for this
// repository. Anywhere else — a window the user opened by hand, a window some
// other repository's config opened — the lookup falls back to the directory,
// which is exactly what it did before, so a hand-opened window on a worktree
// still gets the state it always got and still keeps its name to itself.
func signalTarget() (tmux.Window, bool) {
	if !tmux.Available() {
		return tmux.Window{}, false
	}
	cfg, err := resolveConfig("")
	if err != nil {
		return tmux.Window{}, false
	}
	if w, ok := tmux.CallersWindow(); ok && w.Stamped() && w.Repo == cfg.Name {
		return w, true
	}
	return checkoutWindow(cfg)
}

// checkoutWindow finds the window owned by the checkout the caller is standing
// in.
//
// The checkout is named by git's own spelling of its root — the same fully
// resolved path a window's worktree stamp holds — so the lookup lands however
// the hook's working directory was spelled, and from a subdirectory of the
// worktree just the same.
func checkoutWindow(cfg *config.Config) (tmux.Window, bool) {
	wd, err := os.Getwd()
	if err != nil {
		return tmux.Window{}, false
	}
	top, err := (git.Repo{Dir: wd}).TopLevel()
	if err != nil {
		return tmux.Window{}, false
	}
	w, ok := tmux.Windows(sessionFor(cfg))[top]
	return w, ok
}
