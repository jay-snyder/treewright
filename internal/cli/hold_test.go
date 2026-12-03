package cli

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jay-snyder/treewright/internal/plugin/cmdq"
	"github.com/jay-snyder/treewright/internal/shellinit"
	"github.com/jay-snyder/treewright/internal/tmux"
)

// The hold: an agent that queued a command for its person and ended its turn
// shows as waiting, with the marker, until the person has seen to everything
// it queued. Each test stands in the agent's window on the test's private
// server, the way that agent runs `cmdq add` and its hooks run `signal`. See
// "The asking agent's window shows it waiting" in docs/plugins.md.

const queuedOne = "a command queued for you"

// holdOn reads a window's hold the way a status line would.
func holdOn(t *testing.T, id string) string {
	t.Helper()
	out, err := tmuxctl(t, "display-message", "-p", "-t", id, "#{"+tmux.AgentHoldOption+"}")
	if err != nil {
		t.Fatalf("read the hold on %s: %v\n%s", id, err, out)
	}
	return out
}

// askingAgent is eng-1's window with a named agent running in it, and the test
// standing in it as that agent does: what it runs, `cmdq add` and its hooks'
// `signal` alike, is run from that window's pane. The agent is mid-turn, as it
// is whenever it queues anything.
func askingAgent(t *testing.T) (*fixture, string) {
	t.Helper()
	requireTmux(t)
	quickWaits(t)
	f := newFixture(t, "command = ': {name}; sleep 300'\nresume_command = ': {name}; sleep 300'\n")
	f.mustRun("new", "eng-1")
	standIn(t, "proj", "eng-1")
	f.mustRun("signal", "working")
	return f, windowIDNamed(t, "proj", "eng-1")
}

// shows asserts what a window shows: its state, its name as tmux spells it,
// marker included, and its hold.
func shows(t *testing.T, id, state, name, hold string) {
	t.Helper()
	if got := stateOn(t, id); got != state {
		t.Errorf("agent state = %q, want %q", got, state)
	}
	if got := rawNameOn(t, id); got != name {
		t.Errorf("window name = %q, want %q", got, name)
	}
	if got := holdOn(t, id); got != hold {
		t.Errorf("hold = %q, want %q", got, hold)
	}
}

// TestADoneWhileACommandIsQueuedShowsAsWaiting is the change itself: the
// agent queues a command for its person and ends its turn, its Stop hook says
// done, and the window says what is true — the agent is blocked on the person —
// the way it says it for a permission prompt. ls --json agrees with the marker,
// and says why.
func TestADoneWhileACommandIsQueuedShowsAsWaiting(t *testing.T) {
	f, id := askingAgent(t)
	entry := f.queued("--why", "install the toolchain", "--", "true")
	if e, _ := queueStore().Find(entry); e.Window != id || e.Agent != "proj-eng-1" {
		t.Errorf("the entry names window %q and agent %q, want %s and proj-eng-1", e.Window, e.Agent, id)
	}
	// Mid-turn the agent is busy, and the window says so: the hold changes what
	// done reads as, and nothing else.
	shows(t, id, "working", "eng-1", queuedOne)

	f.mustRun("signal", "done")
	shows(t, id, "waiting", "!eng-1", queuedOne)

	var rows []struct {
		Slug       string `json:"slug"`
		AgentState string `json:"agent_state"`
		AgentHold  string `json:"agent_hold"`
	}
	if err := json.Unmarshal([]byte(f.mustRun("ls", "--json")), &rows); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Slug == "eng-1" && (row.AgentState != "waiting" || row.AgentHold != queuedOne) {
			t.Errorf("ls --json: eng-1 reads %q with hold %q, want waiting with the hold's line", row.AgentState, row.AgentHold)
		}
		if row.Slug != "eng-1" && row.AgentHold != "" {
			t.Errorf("ls --json: %s has hold %q, want none", row.Slug, row.AgentHold)
		}
	}
}

// listOnScreen is the list as the person opens it: a process of its own under a
// terminal of its own, with the test binary standing in for treewright (see
// TestMain), reaching the test's server through the environment it inherits.
type listOnScreen struct {
	screen *screenBuffer
	typing *io.PipeWriter
	closed chan struct{}
}

func openCmdqList(t *testing.T, dir string) *listOnScreen {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	keys, typing := io.Pipe()
	l := &listOnScreen{screen: &screenBuffer{}, typing: typing, closed: make(chan struct{})}
	go func() {
		defer close(l.closed)
		_, _ = cmdq.Run{
			Command: "exec " + shellinit.Quote(self) + " cmdq",
			Dir:     dir,
			Keys:    cmdq.NewKeyboard(keys),
			Screen:  l.screen,
		}.Do()
	}()
	// Closing the keys is the list reading end-of-input, which closes it, so a
	// test that fails half way does not leave it running into the next.
	t.Cleanup(func() {
		_ = typing.Close()
		select {
		case <-l.closed:
		case <-time.After(10 * time.Second):
			t.Error("the list never closed")
		}
	})
	return l
}

func (l *listOnScreen) press(t *testing.T, keys string) {
	t.Helper()
	if _, err := l.typing.Write([]byte(keys)); err != nil {
		t.Fatal(err)
	}
}

// TestSeeingToTheQueuedCommandsLetsTheWindowGo, from the list, as the person
// acts: the run that empties nothing leaves the window held and recounts it,
// and the dismissal that leaves nothing from the window lifts the hold and
// shows the done the agent sent. Asserted while the list is still open, since
// the `!` going as the person acts is the point of releasing from the list
// rather than waiting for the agent's next Stop.
func TestSeeingToTheQueuedCommandsLetsTheWindowGo(t *testing.T) {
	f, id := askingAgent(t)
	f.queued("--why", "first", "--cwd", f.MainDir, "--", "true")
	f.queued("--why", "second", "--cwd", f.MainDir, "--", "true")
	f.mustRun("signal", "done")
	shows(t, id, "waiting", "!eng-1", "2 commands queued for you")

	list := openCmdqList(t, f.MainDir)
	waitForMatch(t, list.screen, `(waiting to run · 2)`)
	list.press(t, "\r")
	waitForMatch(t, list.screen, `(any key: back to the list)`)
	shows(t, id, "waiting", "!eng-1", queuedOne)

	list.press(t, "x")
	waitForMatch(t, list.screen, `(waiting to run · 1)`)
	list.press(t, "d")
	waitForMatch(t, list.screen, `(nothing waiting)`)
	shows(t, id, "done", "eng-1", "")
	list.press(t, "q")
}

// TestAnAgentsOwnWaitingOutlivesTheHold: the agent signaled waiting itself —
// a permission prompt in a later turn — while its command was still queued.
// Lifting the hold puts back the verb the agent last sent, which is that
// waiting, not the done the hold was translating.
func TestAnAgentsOwnWaitingOutlivesTheHold(t *testing.T) {
	f, id := askingAgent(t)
	entry := f.queued("--why", "x", "--", "true")
	f.mustRun("signal", "done")
	f.mustRun("signal", "working")
	f.mustRun("signal", "waiting")
	shows(t, id, "waiting", "!eng-1", queuedOne)

	f.mustRun("cmdq", "drop", entry)
	shows(t, id, "waiting", "!eng-1", "")
}

// TestTheHoldLastsUntilTheLastQueuedCommandLeaves, counting what is left.
func TestTheHoldLastsUntilTheLastQueuedCommandLeaves(t *testing.T) {
	f, id := askingAgent(t)
	first := f.queued("--why", "x", "--", "true")
	second := f.queued("--why", "y", "--", "true")
	f.mustRun("signal", "done")
	shows(t, id, "waiting", "!eng-1", "2 commands queued for you")

	f.mustRun("cmdq", "drop", first)
	shows(t, id, "waiting", "!eng-1", queuedOne)
	f.mustRun("cmdq", "drop", second)
	shows(t, id, "done", "eng-1", "")
}

// TestAFailedRunKeepsTheHold: a run that failed, like a wait that ran out of
// time, leaves the entry on the list, so the command is still owed. The agent
// wakes to its wait's answer and works; its next done reads waiting again.
func TestAFailedRunKeepsTheHold(t *testing.T) {
	f, id := askingAgent(t)
	entry := f.queued("--why", "x", "--", "false")
	f.mustRun("signal", "done")

	assertOutcome(t, f.exec("cmdq", "wait", entry, "--timeout", "1"), WaitTimedOut, "waiting")
	shows(t, id, "waiting", "!eng-1", queuedOne)

	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = queueStore().RecordFailure(entry, 1, time.Now())
	}()
	assertOutcome(t, f.exec("cmdq", "wait", entry, "--timeout", "10"), WaitRunFailed, "last run failed: exit 1")
	shows(t, id, "waiting", "!eng-1", queuedOne)

	f.mustRun("signal", "working")
	shows(t, id, "working", "eng-1", queuedOne)
	f.mustRun("signal", "done")
	shows(t, id, "waiting", "!eng-1", queuedOne)
}

// TestWaitLetsGoOfAWindowAReleaseMissed: the entry left the list somewhere
// that did not lift the hold — a list from an older treewright, or one that
// ended between the two — and the agent's own wait, returning, does it. It
// runs in the asking agent's pane, so it is on the server the window is on.
func TestWaitLetsGoOfAWindowAReleaseMissed(t *testing.T) {
	f, id := askingAgent(t)
	entry := f.queued("--why", "x", "--", "true")
	f.mustRun("signal", "done")
	if err := queueStore().Retire(entry, cmdq.Ran, time.Now()); err != nil {
		t.Fatal(err)
	}
	shows(t, id, "waiting", "!eng-1", queuedOne)

	if r := f.exec("cmdq", "wait", entry); r.err != nil {
		t.Fatalf("wait: %v\n%s", r.err, r.both())
	}
	shows(t, id, "done", "eng-1", "")
}

// TestClearLiftsTheHold: the agent quit, or a cleared conversation knows
// nothing of the entry, so nobody in the window is waiting on it. The entry
// stays on the list for the person, and keeps up no hold for the window's next
// session.
func TestClearLiftsTheHold(t *testing.T) {
	f, id := askingAgent(t)
	f.queued("--why", "x", "--", "true")
	f.mustRun("signal", "done")
	f.mustRun("signal", "clear")
	shows(t, id, "", "eng-1", "")
	if got, _ := tmuxctl(t, "display-message", "-p", "-t", id, "#{"+tmux.AgentSignaledOption+"}"); got != "" {
		t.Errorf("the recorded verb outlived clear: %q", got)
	}
	if got := pendingCommands(t); len(got) != 1 {
		t.Errorf("waiting after clear: %q, want the entry still there for the person", got)
	}

	f.mustRun("signal", "working")
	f.mustRun("signal", "done")
	shows(t, id, "done", "eng-1", "")
}

// TestAWindowThatIsNotTheOneThatAskedGetsNoWrite covers the two ways an entry
// can name a window that is not the one that asked. A window id comes round
// again after a server restart, so an old entry can name a window running some
// other agent: the window is never held for it, and a hold its own agent made
// is not kept up by it. And a window that has closed is not there to write to:
// dropping its entry touches nothing else.
func TestAWindowThatIsNotTheOneThatAskedGetsNoWrite(t *testing.T) {
	f, id := askingAgent(t)
	f.mustRun("signal", "done")
	store := queueStore()
	if _, err := store.Add(cmdq.Request{
		Command: "true", From: "proj-gone", Why: "x", Dir: f.MainDir,
		Window: id, Agent: "proj-gone",
	}, time.Now); err != nil {
		t.Fatal(err)
	}
	unrelated, err := store.Add(cmdq.Request{Command: "true", From: "proj", Why: "x", Dir: f.MainDir}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	f.mustRun("cmdq", "drop", unrelated)
	shows(t, id, "done", "eng-1", "")

	own := f.queued("--why", "x", "--", "true")
	f.mustRun("signal", "done")
	shows(t, id, "waiting", "!eng-1", queuedOne)
	f.mustRun("cmdq", "drop", own)
	shows(t, id, "done", "eng-1", "")

	f.mustRun("new", "eng-2")
	standIn(t, "proj", "eng-2")
	gone := f.queued("--why", "x", "--", "true")
	if out, err := tmuxctl(t, "kill-window", "-t", windowIDNamed(t, "proj", "eng-2")); err != nil {
		t.Fatalf("close eng-2's window: %v\n%s", err, out)
	}
	r := f.exec("cmdq", "drop", gone)
	if r.err != nil || strings.TrimSpace(r.stderr) != "withdrew "+gone {
		t.Errorf("drop of a closed window's entry: %v\n%s", r.err, r.both())
	}
	shows(t, id, "done", "eng-1", "")
}

// TestAddHoldsNothingOutsideTreewrightsWindows, and says nothing of it: a
// plain terminal, or a window treewright did not open, is out of scope rather
// than broken — signal's discipline. The command is queued exactly as before.
func TestAddHoldsNothingOutsideTreewrightsWindows(t *testing.T) {
	requireTmux(t)
	f := newFixture(t, lingering)
	f.mustRun("new", "eng-1")
	startSession(t, "mine", "hand-made", f.MainDir)

	for _, where := range []string{"outside tmux", "a window treewright did not open"} {
		if where == "a window treewright did not open" {
			standIn(t, "mine", "hand-made")
		}
		r := f.exec("cmdq", "add", "--why", "x", "--", "true")
		if r.err != nil {
			t.Fatalf("%s: add: %v\n%s", where, r.err, r.both())
		}
		if strings.Contains(r.stderr, "warning") || strings.Contains(r.stderr, "hold") {
			t.Errorf("%s: add spoke of the window:\n%s", where, r.stderr)
		}
		if e, _ := queueStore().Find(strings.TrimSpace(r.stdout)); e.Window != "" {
			t.Errorf("%s: the entry names window %q, want none", where, e.Window)
		}
		if held := tmux.Held(); len(held) != 0 {
			t.Errorf("%s: windows held: %+v, want none", where, held)
		}
	}
}
