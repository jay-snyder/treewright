package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/jay-snyder/treewright/internal/config"
	"github.com/jay-snyder/treewright/internal/shellinit"
	"github.com/jay-snyder/treewright/internal/tmux"
)

// Each repository gets a tmux session of its own, named after its config, and
// every window treewright opens goes into that session.
//
// The alternative — opening windows in whatever session the caller happens to be
// attached to — mixes repositories together in one status line, where two windows
// both called main belong to different repositories and a ticket key says nothing
// about which checkout it is in. Worse, it made `resume` a silent no-op across
// sessions: selecting a window in a session your client is not attached to
// succeeds and changes nothing you can see.
//
// So one function does the work for `new`, `resume` and `base` alike: find the
// window already sitting in a directory, or make one in the right session, and
// then bring it to the foreground. `restore` is the one caller that asks for
// every part of that except the last — see arrival — and `scratch` the one that
// asks for every part except the first, a scratch window never being one that
// was already sitting there.

// sessionFor names the tmux session holding a repository's windows: the config's
// own name, unless the config chose one with tmux_session.
func sessionFor(cfg *config.Config) string {
	if name := strings.TrimSpace(cfg.TmuxSession); name != "" {
		return tmux.SessionName(name)
	}
	return tmux.SessionName(cfg.Name)
}

// arrival is what a caller wants done about the client once the window exists.
//
// Every command that opens one window wants the same thing — the window was what
// was asked for, so arriving in it is the answer — and for a long time that was
// the only answer openWindow knew how to give. `restore` opens a window per
// worktree in one run, and there the same behavior is a client dragged through a
// dozen windows as they are created, which is the surprise switch-client is
// capable of and the scratch-server rule in CLAUDE.md is a warning about.
type arrival int

const (
	// bringToFront moves the client to the window, following it into another
	// session if that is where it turned out to be.
	bringToFront arrival = iota

	// leaveTheClient creates or finds the window and moves nobody. `restore`
	// selects the window it means the session to open on — the base window —
	// itself, once every window is there.
	leaveTheClient

	// stayHere leaves the window current in its own session, so whoever attaches
	// lands on it, and leaves this client where it was. It is what a command
	// acting on a repository other than the caller's own does: the window was
	// asked for, the session was not, and a switch-client there is an operator
	// watching one repository having it replaced by another. See arrivalFor.
	stayHere
)

// reach brings the window to the foreground, or leaves the client where it is.
func (a arrival) reach(env *Env, cfg *config.Config, w tmux.Window, command string) {
	switch a {
	case leaveTheClient:
	case stayHere:
		selectWindow(env, cfg, w, command)
	default:
		focusWindow(env, cfg, w, command)
	}
}

// note is what the warning about a window in another session says happened to it
// next. The warning itself is worth printing either way — a window of this
// repository's sitting in somebody else's session is a fact the reader has not
// been told — but what treewright did about it is the half that differs.
func (a arrival) note() string {
	if a == bringToFront {
		return "switching to it there"
	}
	return "leaving it where it is"
}

// openWindow puts a window on spec.Dir in the repository's session — or focuses
// the window already sitting there, wherever it turns out to be.
//
// The caller describes the worktree: its directory, window name, the slug and
// branch behind it, and — separately, in run — what the window should be
// running. What every window of a repository shares — the session it goes in
// and the repository's name — is filled in here from the config, so no caller
// has to remember it.
//
// The session is created when it does not exist yet, so the first `new` of the
// day is also what establishes the repository's session. Nothing here needs a
// client: outside tmux the window is still created and left current, and the
// caller is told how to attach.
//
// Whether the window was created or merely found is reported back, because the
// two differ in the one thing a caller cannot see: only a created window runs
// the command. A caller that folded something into that command — a kickoff
// prompt — needs to know when it never ran.
//
// A spec naming a scratch window is always created. That window is identified by
// itself rather than by the directory it opens on, so nothing standing in that
// directory — the base window least of all — is the window being asked for, and
// the name was checked against the open ones before this was reached.
func openWindow(env *Env, cfg *config.Config, spec tmux.Spec, run windowCommand, arrive arrival) (created bool, err error) {
	if !tmux.Available() {
		// The two things to type get a labelled line each, because that is what
		// they are: a directory to move to and a command to run there, both long
		// enough that "cd <path> and run <command> yourself" read as one run-on
		// line with no obvious seam.
		env.progressf("tmux is not installed, so no window was opened%s", asFields(
			field("cd", env.copyable(spec.Dir)),
			field("run", env.copyable(run.Command)),
		))
		return false, nil
	}
	spec.Session = sessionFor(cfg)
	spec.Repo = cfg.Name
	spec.Agent = run.Agent

	// The command stays as the user wrote it for everything below that talks
	// about it, while tmux gets the script around it: a message naming a command
	// has to name the command, not treewright's scaffolding around it.
	command := run.Command
	spec.Command = run.script()

	// A window already sitting in that directory is the window being asked for, so
	// switch to it rather than opening a duplicate beside it — unless it is the
	// pane treewright is being typed into, which answers the request with the
	// place the user is already standing.
	if spec.Scratch == "" {
		if w, ok := tmux.Windows(spec.Session)[spec.Dir]; ok && !isTheCallersOwnShell(w, spec.Dir) {
			arriveAt(env, cfg, w, command, arrive)
			return false, nil
		}
	}

	var w tmux.Window
	if tmux.HasSession(spec.Session) {
		w, err = tmux.NewWindow(spec)
	} else {
		w, err = tmux.NewSession(spec)
		if err == nil {
			env.progressf("created tmux session %s for %s's windows", spec.Session, cfg.Name)
		}
	}
	if err != nil {
		return false, err
	}
	arrive.reach(env, cfg, w, command)
	return true, nil
}

// arriveAt does what a caller asked about the client, for a window that was
// already open rather than one just created.
//
// The window may turn out to be in some other session — someone's own window, or
// one opened before this repository had a session of its own. Going to it is
// still better than opening a second one beside it, but it is worth saying where
// it went.
func arriveAt(env *Env, cfg *config.Config, w tmux.Window, command string, arrive arrival) {
	if session := sessionFor(cfg); w.Session != session {
		env.warnf("window %s is in session %s, not %s\n%s",
			w.Name, w.Session, session, arrive.note())
	}
	arrive.reach(env, cfg, w, command)
}

// isTheCallersOwnShell reports that the window found on dir is the pane
// treewright is being typed into, standing there without being the window
// treewright opened on it — a shell you happened to cd into the checkout, rather
// than the window that checkout's commands mean.
//
// That is the everyday state of affairs for `base`, since standing in the main
// checkout is where you type it from. Left in, the shell was found as the base
// window and treewright "switched" to it: a switch to the session the client was
// already in, which does nothing anyone can see. The repository was left with no
// session of its own, the agent never ran, and the only sign of any of it was a
// warning that the window was in another session rather than one that did not yet
// exist.
//
// A window treewright opened on this very directory is exempt, however it is
// reached, so `base` typed in the base window — or `resume` in a worktree's own
// window — stays the no-op it has always been: you are already there. So is any
// window that is not the caller's own, wherever it sits, because switching to one
// still beats opening a second window on the same checkout.
func isTheCallersOwnShell(w tmux.Window, dir string) bool {
	if w.Worktree == dir {
		return false
	}
	return w.ID == tmux.CurrentWindow()
}

// windowCommand is what a window is asked to run: the command itself, and —
// where the caller has one — what to run instead when that command fails
// without ever getting going.
//
// Only `resume` has the second. It runs resume_command, which is "carry on
// where I left off", and a checkout with nothing to carry on from meets that
// with an error and a window parked on it. command is what such a checkout is
// owed, so the recovery is to run it in the same window: the failure triggers
// it, rather than treewright predicting from somewhere outside the agent
// whether a conversation exists. Everything else — `new`, `move`, `base` —
// runs command already and has nothing to fall back to.
//
// Agent is the name the agent in the window answers to, recorded on the window
// as it opens: "" when the templates gave it none. It rides here rather than
// beside the spec because it is settled where the command is filled — the name
// goes into the command, and only the caller filling it knows whether every
// template it filled could take one.
type windowCommand struct {
	Command string // what the window runs
	Fresh   string // what runs instead when Command fails at once, "" for none
	Agent   string // the name the agent answers to, "" for none
}

// script renders what tmux is handed for this window.
func (c windowCommand) script() string {
	// A blank command is the setting that opens a window on a plain shell. There
	// is nothing there that can fail, so there is nothing to wrap and nothing to
	// fall back to — and a script around nothing would run the shell, exit 0, and
	// close the window that was meant to stay.
	if strings.TrimSpace(c.Command) == "" {
		return c.Command
	}
	// A fallback to the command that has just failed is not a fallback: it is the
	// same failure again, in the one shape that could be read as a retry loop.
	// The rule is one recovery and then the held-open window.
	if strings.TrimSpace(c.Fresh) == "" || c.Fresh == c.Command {
		return heldOpenOnFailure(c.Command)
	}
	return freshOnFastFailure(c.Command, c.Fresh) + heldOpenTail()
}

// heldOpenOnFailure wraps a window's command so that one which fails leaves its
// output on screen instead of taking the window down with it.
//
// tmux closes a window the moment its command exits, which means the whole of what
// went wrong — the `command not found`, the config error, the stack trace — is
// erased at exactly the speed it appeared. treewright can say afterwards that the
// window "closed as soon as it opened", and does, but that is a guess arriving in
// another terminal, without the one thing the user needs, which is the message.
//
// So a failing command's window stays up until the user has read it and pressed
// Enter. A successful one closes as before: the shell exits with the same status,
// so nothing about finishing normally changes.
//
// Which of those two happens is heldOpenTail's decision, taken from the status
// of whatever ran last — this being the shape of a window that runs one command,
// and freshOnFastFailure the shape of one that may run two.
//
// The wrapper is a shell script because tmux already runs the command through a
// shell, so this adds no layer that was not there: `command` is still one shell
// line, run as written, and still the thing the pane's foreground process is.
//
// It runs inside a subshell for the same reason post_create's steps do. A command
// that calls `exit` itself, or sources something that does — a wrapper script, a
// shell function, an activate — would otherwise end the whole script at that line
// and close the window with its output erased, which is the case this exists for.
//
// The line that reports what exited names the command rather than repeating it,
// which is the difference between a wrapper of a fixed size and one that grows
// twice as fast as what it wraps. See abbreviated for what that cost.
func heldOpenOnFailure(command string) string {
	return runStep(command) + heldOpenTail()
}

// runStep renders one command as a step of a window's script: the name the
// reports below give it, the command itself, and the status it exited with.
//
// The name goes in a variable rather than into each message, because a script
// can hold two commands and the line that reports a failure has to name
// whichever of them failed. A variable is how the shell knows which that was.
func runStep(command string) string {
	return "tw_command=" + shellinit.Quote(abbreviated(command)) + "\n" +
		"( " + command + "\n)\n" +
		"tw_status=$?\n"
}

// heldOpenTail is what a window's script ends with: nothing at all when the last
// command succeeded or was interrupted, and otherwise the window held open on
// its output until the user has read it and pressed Enter.
//
// Anything above 128 is let through untouched. That range is a command killed by
// a signal — usually the user's own Ctrl-C — and holding a window open to report
// a stop the user asked for would turn every deliberate quit into a keypress.
//
// This path also takes the agent state off the window. That state normally dies
// with the window — the agent is the window's command — and holding the window
// open past the command is the one place that stops being true: left alone, a
// dead agent's "working" would sit in the ls table for as long as the window sat
// unread, and its waiting marker would keep flagging a window whose agent is
// gone. The agent's name goes with them, since it is an address and nobody is
// at it any more: left on the window it would send the next message to a name
// no session answers to, where without it the reader is pointed at `send`,
// which recognizes a held-open window and says so. Its yield goes too, and for
// a sharper reason: a yield is the agent answering for what is in the window,
// and a window holding a dead agent's output is one nobody has answered for —
// closing it from the base window is exactly what that output must not be lost
// to. A hold goes as well, and the verb recorded beside the state: a dead agent
// is waiting on nobody's command, and a verb left behind would come back as the
// window's state when the queue let go of it. The entry itself stays on the
// list, where the person can still run or dismiss it.
//
// All of it is cleared best-effort, straight through tmux rather than through
// `treewright signal`, so the script stays runnable when the binary that wrote
// it has since moved off PATH. Inside the pane, $TMUX names the right server —
// including under TREEWRIGHT_TMUX_LABEL — and $TMUX_PANE targets the pane's own
// window, which display-message untargeted would not.
func heldOpenTail() string {
	return `if [ "$tw_status" -eq 0 ] || [ "$tw_status" -gt 128 ]; then exit "$tw_status"; fi` + "\n" +
		`if [ -n "$TMUX_PANE" ]; then` + "\n" +
		heldOpenUnsets() +
		`  tw_name=$(tmux display-message -p -t "$TMUX_PANE" '#{window_name}' 2>/dev/null) || tw_name=''` + "\n" +
		`  case "$tw_name" in ` + shellinit.Quote(tmux.WaitingMarker) + `*) tmux rename-window -t "$TMUX_PANE" "${tw_name#?}" 2>/dev/null || true ;; esac` + "\n" +
		"fi\n" +
		`printf '\n"%s" exited %s — this window is kept so the output above stays readable\n' "$tw_command" "$tw_status"` + "\n" +
		"printf '" + heldOpenNotice + "\\n'\n" +
		"read -r tw_done\n" +
		`exit "$tw_status"` + "\n"
}

// heldOpenUnsets is the wrapper's one tmux invocation that takes the dead
// agent's options off its window, each unset chained to the next with an
// escaped semicolon, which reaches tmux as the separator between commands in
// every shell the script may run under.
//
// One invocation, in tmux's short spelling — setw is set-window-option, -qu
// its -q and -u — because every byte here is spent in every window's script,
// against tmux's command-length budget (see tmux.MaxCommandLength). Five
// options cost that way about what three did at a line each. -q makes an
// option that is not there a success, which matters more chained than alone,
// since tmux abandons the rest of a command list at its first failure.
func heldOpenUnsets() string {
	options := []string{
		tmux.AgentStateOption, tmux.AgentSignaledOption, tmux.AgentHoldOption,
		tmux.AgentNameOption, tmux.YieldedOption,
	}
	unsets := make([]string, len(options))
	for i, option := range options {
		unsets[i] = `setw -qu -t "$TMUX_PANE" ` + option
	}
	return "  tmux " + strings.Join(unsets, ` \; `) + " 2>/dev/null || true\n"
}

// neverGotGoing is how long a command may run and still be read as one that
// never got going, in seconds.
//
// The question the fallback has to answer is "did the agent ever start", and
// treewright cannot ask it: whether a conversation exists is the agent's own
// fact, and every proxy treewright has kept for it drifted from it. How long the
// command ran is the one honest signal that belongs to nobody in particular. Any
// agent's *nothing to resume* is a message and an exit, over in well under a
// second; any agent a person actually used ran for minutes.
//
// Five seconds sits in the gap. It has to clear the slow end of a start that
// fails — a launcher script, a runtime coming off a cold page cache, a config
// read over a network home directory — and it has to stay far below anything a
// person worked in. What it must never do is fire on a session that ran and then
// died, because starting a fresh agent over that takes the alternate screen and
// erases the stack trace the user needs, which is the whole reason the held-open
// window exists.
//
// The alternative was matching the agent's own "no conversation found" on
// stderr. It reads as more precise and is worth less: it is an undocumented
// string from another program, in one language, for one agent — the coupling
// this mechanism exists to remove — and it fails silently on the day that
// program rewords it.
const neverGotGoing = 5

// freshOnFastFailure renders resume's two commands as one script: the resume
// command, and behind it the fresh one, run only when the first failed without
// ever getting going.
//
// The clock is `date +%s`, twice, because it is the one clock every shell tmux
// might run this through agrees on: $SECONDS is bash and zsh but not dash, and
// timing the command from Go is not available to a script treewright is no
// longer around to watch. It is read defensively — a missing or unusable date
// leaves the elapsed time unknown, and unknown means no fallback, which is
// exactly today's behavior. Second granularity is ample for a threshold of
// seconds.
//
// Nothing inside the `if` is indented, because a command reaching here can carry
// a prompt with newlines in it: indenting the block would put spaces inside the
// user's own quoted text.
func freshOnFastFailure(resume, fresh string) string {
	return "tw_started=$(date +%s 2>/dev/null)\n" +
		runStep(resume) +
		"tw_ended=$(date +%s 2>/dev/null)\n" +
		"tw_brief=0\n" +
		`case "$tw_started,$tw_ended" in *[!0-9,]*|,*|*,) ;; *) [ "$((tw_ended - tw_started))" -lt ` +
		strconv.Itoa(neverGotGoing) + ` ] && tw_brief=1 ;; esac` + "\n" +
		`if [ "$tw_brief" -eq 1 ] && [ "$tw_status" -gt 0 ] && [ "$tw_status" -le 128 ]; then` + "\n" +
		`printf '\n"%s" exited %s straight away — starting a fresh agent instead\n' "$tw_command" "$tw_status"` + "\n" +
		runStep(fresh) +
		"fi\n"
}

// heldOpenNotice is the last thing a held-open window prints before it blocks
// on Enter, and so the last line such a window shows for as long as it stands.
//
// It is a constant because it is read as well as written. `send` captures a
// pane before typing into it, and a window in this state has a shell in it
// rather than an agent — where the message would be text nobody reads and the
// Enter after it would close the window, taking with it the output the wrapper
// exists to preserve. Recognizing it costs nothing, the capture having been
// taken anyway.
const heldOpenNotice = "press Enter to close it"

// maxNamedCommand caps the copy of the command a held-open window prints above
// its "press Enter", in runes.
//
// Eighty is a terminal's width, and the line already spends seventy of it saying
// what happened, so what this really buys is enough of the command to recognize
// it by. The output that explains the failure is directly above.
const maxNamedCommand = 80

// abbreviated is the command as the held-open window names it: its first line,
// cut to something a reader takes in at a glance.
//
// The wrapper used to print it whole, and that made the script grow with the
// command instead of by a fixed amount — worse than twice as fast, because this
// copy is shell-quoted a second time. fillPrompt has already quoted the prompt
// into the command, so one apostrophe of ordinary English possessive is a
// four-character escape by the time it arrives here, and quoting that again
// makes it sixteen. A few thousand words of prompt then hit tmux's own
// command-length ceiling on the strength of the copy nobody runs, and the window
// that would have reported it was the window that could not be opened.
//
// Nothing is lost by cutting it. The copy is there so a reader can tell which
// command produced the output above it, not so it can be re-run; the copy that
// does run is kept byte-exact, that one being the pane's foreground process.
func abbreviated(command string) string {
	first, rest, _ := strings.Cut(command, "\n")
	kept := []rune(first)
	dropped := strings.TrimSpace(rest) != ""
	if len(kept) > maxNamedCommand {
		kept, dropped = kept[:maxNamedCommand], true
	}
	if !dropped {
		return first
	}
	// One column rather than three periods, as a window name shortened for the
	// status line is marked.
	return string(kept) + "…"
}

// checkCommandFits refuses a window command tmux would not run, naming the
// setting it came from.
//
// tmux's own refusal arrives too late to be worth anything. By the time a window
// is asked for, `new` has made the branch and the worktree, and it deliberately
// does not fail on a window it could not open — the path is already on stdout, so
// that `cd "$(treewright new eng-1)"` cannot be broken by tmux. So the whole of
// what the user got was tmux's raw "command too long" as a warning, with the
// doubled script in it, over a worktree with no window and no agent, and `new`
// refusing the slug from then on.
//
// Checked here instead, an over-long prompt is what it actually is: this
// invocation being wrong, refused in the same breath as a prompt the template
// cannot take, and before anything exists to clean up.
//
// What is measured is the whole script, rendered by the caller, because that is
// what tmux is handed — and for `resume` that is two commands and a prompt in
// each of them rather than one. A check that measured the setting alone would
// pass an invocation tmux then refuses, which arrives as tmux's raw "command too
// long" over a worktree that already exists.
func checkCommandFits(script, key, prompt string) error {
	size := len(script)
	if size <= tmux.MaxCommandLength {
		return nil
	}
	// The prompt is what fills this budget in practice, and a reader who has just
	// typed one needs to be told that rather than left to wonder what is wrong
	// with a config line they have not touched.
	//
	// The way out it names used to be pasting the text once the window was open,
	// which assumes a keyboard and a window — and there is no window, since
	// nothing was created. The route that works from where the reader is standing
	// is a file with the text in it and a prompt naming that file: it is what the
	// skill teaches an agent driving treewright, it needs no second command to
	// make sense of, and a person can take it too.
	subject, fix := key+" is", "shorten it"
	if prompt != "" {
		subject = "--prompt makes " + key
		fix = "shorten the prompt, or put it in a file and pass a prompt naming that file"
	}
	return fmt.Errorf("%s too long for tmux to run in a window%s\nnothing was created — %s",
		subject, asFields(
			field("size", count(size, "byte", "bytes")),
			field("limit", count(tmux.MaxCommandLength, "byte", "bytes")),
		), fix)
}

// focusWindow brings a window to the foreground, or says how to reach it when
// there is no client to move.
//
// Nothing here fails the command — it returns nothing a caller could fail on.
// The window exists by this point, created or found, so a client that could not
// be moved — or a window that has closed since — is news to report rather than
// grounds for calling the whole thing a failure.
//
// The way out comes from attachHint rather than being spelled here, because the
// session a window turned out to be in is not always this repository's.
func focusWindow(env *Env, cfg *config.Config, w tmux.Window, command string) {
	switch err := tmux.Focus(w); {
	case errors.Is(err, tmux.ErrNotFollowed):
		env.warnf("could not switch to session %s%s", w.Session,
			asFields(field("attach with", env.copyable(attachHint(env, cfg, w.Session)))))
	case err != nil:
		warnWindowVanished(env, w, command)
	case !tmux.Inside():
		env.progressf("window %s is open in tmux session %s%s", w.Name, w.Session,
			asFields(field("attach with", env.copyable(attachHint(env, cfg, w.Session)))))
	}
}

// selectWindow leaves the window current in its own session and leaves this
// client alone, which is what a command acting on another repository does.
//
// The select half is not a formality. tmux makes a new window current by
// itself, but a window that was already open is not made current by being found
// — so without this, "the window is ready over there" would be a promise that
// whoever attaches lands somewhere else entirely. It is the same reason
// `restore` selects the base window at the end rather than trusting the last
// window opened.
//
// Outside tmux this says what focusWindow says, because outside tmux nothing
// was declined: there is no client, no session was left, and the reader's whole
// question is where the window went. Inside it, the client staying put is the
// half the reader did not ask for and has to be told, so the message says it
// happened and names the way over.
func selectWindow(env *Env, cfg *config.Config, w tmux.Window, command string) {
	if err := tmux.Select(w); err != nil {
		warnWindowVanished(env, w, command)
		return
	}
	if !tmux.Inside() {
		env.progressf("window %s is open in tmux session %s%s", w.Name, w.Session,
			asFields(field("attach with", env.copyable(attachHint(env, cfg, w.Session)))))
		return
	}
	env.progressf("window %s is open in %s, and your client stayed where it is%s",
		w.Name, w.Session, asFields(field("go there with", env.copyable(attachHint(env, cfg, w.Session)))))
}

// warnWindowVanished reports a window that would not take a select or a switch.
//
// The window was there a moment ago, so what changed is that it closed: tmux
// closes a window as soon as its command exits, and a command that exits at
// once — a typo, a wrapper script that fails — looks exactly like this. Naming
// the command is what makes that guessable.
func warnWindowVanished(env *Env, w tmux.Window, command string) {
	env.warnf("window %s closed as soon as it opened\ndid %q exit straight away?", w.Name, command)
}

// attachHint says how to reach the session a window turned out to be in.
//
// The repository's own session is given as `treewright attach <repo>` rather than
// as the tmux command it runs, because that spelling stays correct: it names the
// session exactly, and it reaches the right server when TREEWRIGHT_TMUX_LABEL has
// aimed treewright at one a bare `tmux attach` would not find. Spelled with Argv0,
// so someone who typed tw is answered in the name they use.
//
// A window that ended up in some other session is not something `attach` can
// reach: it takes a repository, and it would send the user to this repository's
// session — which in the case that produced this message may not even be running.
// Being told to attach to a session that does not exist, in order to reach a
// window treewright has just said is somewhere else, is a dead end. So that one is
// spelled as the tmux command it is, server flags included for the same reason
// `attach` exists at all.
func attachHint(env *Env, cfg *config.Config, session string) string {
	if session == sessionFor(cfg) {
		return env.Argv0 + " attach " + cfg.Name
	}
	return "tmux " + strings.Join(tmux.AttachArgs(session), " ")
}

// attachCommand is the repository's session spelled as the command that reaches
// it, for the messages that have to hand a reader the way in — `attach` itself
// when a window failed, `restore` when it decided not to attach.
//
// The same spelling attachHint gives the repository's own session, and named
// separately because the two are asked different questions: that one is handed a
// session and works out whether `attach` can reach it, while this one already
// knows it is talking about this repository.
func attachCommand(env *Env, cfg *config.Config) string {
	return env.copyable(env.Argv0 + " attach " + cfg.Name)
}

// attachTo puts this terminal in a session, or moves the client already holding
// it.
//
// Both `attach` and `restore` end here, which is what keeps the three cases from
// being decided twice. The middle one is the trap: inside tmux there is already a
// client on this terminal, and attaching a second to the same session is the
// nesting tmux warns about — so the client is moved instead, which is the same
// thing from where the user sits and leaves the session's own current window
// current.
//
// The caller decides whether attaching is wanted at all. `restore` holds itself
// out of a session it could not finish opening, and skips this entirely without a
// terminal to hand over; nothing about that judgment belongs in here.
func attachTo(env *Env, session string) error {
	if tmux.Inside() {
		if tmux.CurrentSession() == session {
			env.progressf("already attached to %s", session)
			return nil
		}
		return tmux.SwitchTo(session)
	}

	// Outside it, tmux wants the terminal for as long as the client stays
	// attached, so it inherits treewright's own streams rather than the pipes
	// every other tmux call here runs through, and this returns when the user
	// detaches.
	attach := exec.Command("tmux", tmux.AttachArgs(session)...)
	attach.Stdin, attach.Stdout, attach.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := attach.Run(); err != nil {
		// tmux has already said what went wrong, on the stderr it was handed.
		return ErrSilent
	}
	return nil
}
