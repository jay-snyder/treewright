package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/jay-snyder/treewright/internal/config"
	"github.com/jay-snyder/treewright/internal/git"
	"github.com/jay-snyder/treewright/internal/plugin/cmdq"
	"github.com/jay-snyder/treewright/internal/tmux"
	"github.com/jay-snyder/treewright/internal/ui"
)

// The cmdq plugin: commands an agent needs the person to run — a sudo, an
// interactive login — queued for them, with a list in a popup to run them
// from. docs/plugins.md is the design, and the rules every plugin is held to.
//
// This file is the half of the plugin that asks treewright: who is asking (the
// agent's name, off its window), the hold that shows that agent waiting on the
// person, which key opens the list, whether the guard would let the command
// through, the popup's size and doctor's report. internal/plugin/cmdq is the
// half that keeps the queue and runs what is in it, and knows nothing about
// worktrees or windows.

// Sub-commands of cmdq. The bare command is the list, which is what a person
// types and what the popup runs; these are what an agent runs.
const (
	cmdqCommand = "cmdq"
	cmdqAdd     = "add"
	cmdqWait    = "wait"
	cmdqStatus  = "status"
	cmdqDrop    = "drop"
	cmdqList    = "list"
	cmdqHistory = "history"
)

// cmdqSubcommands is the list completion offers after "cmdq", in the order
// help names them.
var cmdqSubcommands = []string{cmdqAdd, cmdqWait, cmdqStatus, cmdqDrop, cmdqList, cmdqHistory}

// The flags of cmdq: three for add and one for wait, in one set for the reason
// reviews gives — help documents a command's flags in one list.
const (
	whyFlag     = "--why"
	fromFlag    = "--from"
	cwdFlag     = "--cwd"
	timeoutFlag = "--timeout"
)

// waitLimit is how long wait waits unless told otherwise, and waitEvery how
// often it looks. A variable so the tests can look more often than a person
// would want a process to.
var (
	waitLimit = time.Hour
	waitEvery = 2 * time.Second
)

// maxCommand bounds what add reads from stdin. A queued command is something
// a person reads before running; one longer than this is not, and reading
// stdin without a bound is how a mistaken pipe fills the queue's disk.
const maxCommand = 1 << 20

func cmdCmdq(env *Env, args []string) error {
	args, command, hasCommand := splitCommand(args)
	var why, from, cwd, timeout string
	positional, err := parseArgs(cmdqCommand, args, nil, map[string]*string{
		whyFlag: &why, fromFlag: &from, cwdFlag: &cwd, timeoutFlag: &timeout,
	}, 2)
	if err != nil {
		return err
	}
	sub, id := at(positional, 0), at(positional, 1)
	given := func(names ...string) []string { return flagsGiven(args, names...) }
	if hasCommand && sub != cmdqAdd {
		return usageErrorf(cmdqCommand, "only add takes a command after --")
	}
	store := cmdq.Store{Dir: cmdq.Dir()}

	switch sub {
	case "":
		if extra := given(whyFlag, fromFlag, cwdFlag, timeoutFlag); len(extra) > 0 {
			return usageErrorf(cmdqCommand, "%s is for a sub-command, not the list", extra[0])
		}
		return showQueue(env, store)
	case cmdqAdd:
		if extra := given(timeoutFlag); len(extra) > 0 {
			return usageErrorf(cmdqCommand, "%s is for wait", timeoutFlag)
		}
		if id != "" {
			return usageErrorf(cmdqCommand, "the command goes after --, or on stdin — so nothing in it is read as a flag")
		}
		return queueCommand(env, store, queueRequest{
			why: why, from: from, fromGiven: len(given(fromFlag)) > 0, cwd: cwd,
			command: command, hasCommand: hasCommand,
		})
	case cmdqWait, cmdqStatus, cmdqDrop:
		allowed := []string{}
		if sub == cmdqWait {
			allowed = []string{timeoutFlag}
		}
		for _, f := range []string{whyFlag, fromFlag, cwdFlag, timeoutFlag} {
			if !slices.Contains(allowed, f) && len(given(f)) > 0 {
				return usageErrorf(cmdqCommand, "%s takes no %s", sub, f)
			}
		}
		if id == "" {
			return usageErrorf(cmdqCommand, "%s needs the ID add printed", sub)
		}
		switch sub {
		case cmdqWait:
			limit, err := waitTimeout(timeout, len(given(timeoutFlag)) > 0)
			if err != nil {
				return err
			}
			return waitForEntry(env, store, id, limit)
		case cmdqStatus:
			return entryStatus(env, store, id)
		default:
			return dropEntry(env, store, id)
		}
	case cmdqList, cmdqHistory:
		if extra := given(whyFlag, fromFlag, cwdFlag, timeoutFlag); len(extra) > 0 {
			return usageErrorf(cmdqCommand, "%s takes no flags", sub)
		}
		if id != "" {
			return usageErrorf(cmdqCommand, "unexpected argument %q", id)
		}
		return printEntries(env, store, sub == cmdqHistory)
	default:
		return usageErrorf(cmdqCommand, "no sub-command %q (have: %s)", sub, strings.Join(cmdqSubcommands, ", "))
	}
}

// splitCommand takes everything after the first "--" as the command, words
// joined by spaces as a shell would hand them on. Nothing after it is read as
// a flag of treewright's: a queued `sudo rm -f x` is the person's to the last
// character.
func splitCommand(args []string) (rest []string, command string, ok bool) {
	i := slices.Index(args, "--")
	if i < 0 {
		return args, "", false
	}
	return args[:i], strings.Join(args[i+1:], " "), true
}

// ---- add ---------------------------------------------------------------------

type queueRequest struct {
	why, from, cwd string
	fromGiven      bool
	command        string
	hasCommand     bool
}

// queueCommand puts a command in the queue and prints its ID, which is the
// answer: the agent passes it to wait. Everything said to the agent besides —
// which key the person opens the list with, how to wait — goes to stderr.
//
// Refused before anything is written: an empty command, one holding a NUL
// (which no shell can be handed, so it could not run as it would be shown), a
// missing reason, a directory that does not exist, and a command the guard
// would refuse — see docs/plugins.md for why that one is here.
func queueCommand(env *Env, store cmdq.Store, r queueRequest) error {
	command := r.command
	if !r.hasCommand {
		read, err := commandFromStdin(env)
		if err != nil {
			return err
		}
		command = read
	}
	// A heredoc ends in a newline, which is not part of the command: dropped
	// here, so the text stored is the text shown and the text run.
	command = strings.TrimRight(command, "\n")
	switch {
	case strings.TrimSpace(command) == "":
		return usageErrorf(cmdqCommand, "the command is empty")
	case strings.ContainsRune(command, 0):
		return errors.New("the command holds a NUL byte\nno shell can be handed one, so it could not run as it would be shown")
	case len(command) > maxCommand:
		return fmt.Errorf("the command is longer than %d KiB, which is too long to read before running", maxCommand>>10)
	}
	why := cmdq.OneLine(r.why)
	if why == "" {
		return usageErrorf(cmdqCommand, `%s is required: say in one line what the command is for`, whyFlag)
	}

	here := orHere("")
	dir, err := runsIn(r.cwd, here)
	if err != nil {
		return err
	}
	// The window add runs in, asked once for both the things it answers: who
	// the list says asked, and which window to hold. Zero outside one.
	caller, _ := tmux.CallersWindow()
	from := cmdq.OneLine(r.from)
	if !r.fromGiven {
		from = askedBy(caller, here)
	} else if from == "" {
		return usageErrorf(cmdqCommand, "%s is empty", fromFlag)
	}

	if refusal, refused := guardRefusal(env, command, dir); refused {
		env.errorf("%s", refusal)
		return ErrSilent
	}

	request := cmdq.Request{Command: command, From: from, Why: why, Dir: dir}
	if caller.Stamped() {
		request.Window, request.Agent = caller.ID, caller.Agent
	}
	id, err := store.Add(request, time.Now)
	if err != nil {
		return fmt.Errorf("could not queue the command: %w", err)
	}
	// After the entry is written, never before: a list opening in between
	// settles every hold against the queue, and would lift one no entry named.
	if caller.Stamped() {
		if pending, err := store.Pending(); err == nil {
			settleHold(caller, pending)
		}
	}
	fmt.Fprintln(env.Stdout, id)
	env.progressf("queued for the person to run — tell them it is waiting%s", asFields(
		field("opens the list", cmdqOpener(env)),
		field("wait for it", env.copyable(env.Argv0+" cmdq wait "+id)),
	))
	return nil
}

// commandFromStdin reads a command given on stdin, which is how a quoted
// heredoc arrives. A terminal there is somebody who forgot the command, and
// reading it would sit waiting for one.
func commandFromStdin(env *Env) (string, error) {
	if f, ok := env.Stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		return "", usageErrorf(cmdqCommand, "no command: give it after --, or on stdin")
	}
	data, err := io.ReadAll(io.LimitReader(env.Stdin, maxCommand+1))
	if err != nil {
		return "", fmt.Errorf("could not read the command from stdin: %w", err)
	}
	return string(data), nil
}

// runsIn is the directory a command will run in: the one --cwd names, made
// absolute, or the one add was run from. It has to exist now. It may be gone
// by the time the person gets to it, which the list says.
func runsIn(cwd, here string) (string, error) {
	if cwd == "" {
		return here, nil
	}
	dir := cwd
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(here, dir)
	}
	dir = filepath.Clean(dir)
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("no such directory: %s\n%s is where the command runs, and it has to exist", cwd, cwdFlag)
	}
	return dir, nil
}

// askedBy is who the list says asked, when add was not told: the name of the
// agent asking, read off the window it runs in. That is the name treewright
// gave it and the one other agents message it by, so the list, ls and a
// message all call it the same thing — where the git checkout's folder name,
// which the script used, cannot tell the base window's agent from a scratch
// window's, both standing in the main checkout.
//
// Outside a window with a name, the registered repository's config name, and
// outside a registered repository the checkout's folder, or the directory's.
// caller is the window add runs in, zero outside one.
func askedBy(caller tmux.Window, here string) string {
	if caller.Agent != "" {
		return cmdq.OneLine(caller.Agent)
	}
	if cfg, err := configAt(here); err == nil {
		return cfg.Name
	}
	if top, err := (git.Repo{Dir: here}).TopLevel(); err == nil {
		return filepath.Base(top)
	}
	return filepath.Base(here)
}

// guardRefusal is the guard's question asked of a queued command: would the
// guard refuse it, run as a Bash call from the directory it is queued in, by
// the agent queuing it? Without this, cmdq is the way around the guard, one
// Enter away — a command it turned back, queued for a person who is the
// reader least likely to notice whose worktree a path is in.
//
// The scope is the caller's, as the guard's is: the worktree the agent stands
// in is its own, and every other one of the repository's is somebody else's.
// The command starts in the directory it will run in, so a --cwd in another
// worktree and a `cd` into one inside the command are both found. Paths are
// compared as git spells them, which is with symlinks resolved.
func guardRefusal(env *Env, command, dir string) (string, bool) {
	scope, ok := guardScopeFor("")
	if !ok {
		return "", false
	}
	start := dir
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		start = resolved
	}
	found, ok := scope.reachesFrom(command, start)
	if !ok {
		return "", false
	}
	return found.refusal(env, scope.cfg), true
}

// cmdqOpener is how the person opens the list: the key tmux-init bound, read
// from the server, or the command when nothing is bound.
func cmdqOpener(env *Env) string {
	if keys := cmdqKeys(); keys != "" {
		return keys
	}
	return env.copyable(env.Argv0 + " " + cmdqCommand)
}

// cmdqKeys spells the keystroke that opens the list, or "" when no binding
// does. Asked of tmux for newWorktreeKeys' reason: the key is the person's,
// and a terminal emulator's mapping is something no plugin can see.
func cmdqKeys() string {
	return keystroke(canonicalName, " "+cmdqCommand)
}

// ---- the hold ----------------------------------------------------------------

// An agent that queues a command and ends its turn is blocked on the person,
// and its Stop hook says `done`, because a hook cannot know better. So add
// holds the window it runs in: while any entry asked from that window is on
// the list, a `done` there shows as `waiting`, with the marker on the name.
// docs/plugins.md, "The asking agent's window shows it waiting", has the
// decisions and the alternatives they beat.
//
// Only add makes a hold, and only on the window it runs in, which treewright
// opened. Everything else here lifts holds or recounts them. The hold is core's
// — a window option, written through internal/tmux — and core never looks in
// the queue: the plugin settles each hold against the queue from its own
// commands, at every moment the queue changes under one of them.

// holdLine is what a hold says to a person: how many commands are queued for
// them, from the window it is on. Prose, and promised as prose: what is
// promised is that the hold is set.
func holdLine(n int) string {
	if n == 1 {
		return "a command queued for you"
	}
	return strconv.Itoa(n) + " commands queued for you"
}

// settleHolds settles every hold on the server against the queue: lifts each
// one that no entry still waiting accounts for, and recounts the rest.
//
// It starts from the windows that carry a hold, never from the windows the
// entries name, which is what keeps it from writing to a window that is not
// the one that asked: a window that has closed is not there to be found, and
// one that never held anything is never touched. It never makes a hold either,
// only lifts or recounts one, so it is safe to run as often as the queue might
// have changed: as the list opens and after each change it makes, in drop, and
// in wait as it returns — the last being what repairs a release that was missed
// anywhere else, since wait runs in the asking agent's own pane, on its server.
//
// A queue that cannot be read lifts nothing. A hold left a little long costs a
// `!`, where one lifted from under a command the person still owes says
// nothing is owed.
func settleHolds(store cmdq.Store) {
	held := tmux.Held()
	if len(held) == 0 {
		return
	}
	pending, err := store.Pending()
	if err != nil {
		return
	}
	for _, w := range held {
		settleHold(w, pending)
	}
}

// settleHold puts one window's hold in step with the entries waiting: the
// line counting them, or no hold at all when none is left.
//
// An entry counts for the window it names only while the agent name it
// recorded is the one on the window now. Window ids are unique only for a
// server's life, and come round again after a restart: an old entry naming @4
// would otherwise keep a new @4's hold up for a command the agent there never
// asked for. The same name is the same worktree's agent, or the same scratch
// session's, which the person does still owe it.
func settleHold(w tmux.Window, pending []cmdq.Entry) {
	n := 0
	for _, e := range pending {
		if e.Window == w.ID && e.Agent == w.Agent {
			n++
		}
	}
	// Best-effort, as every write signal makes: a window that has closed since
	// it was listed needs no hold, and anything that goes wrong here is put
	// right the next time the queue changes.
	switch {
	case n == 0 && w.Hold != "":
		_ = tmux.Release(w)
	case n > 0 && holdLine(n) != w.Hold:
		_ = tmux.Hold(w, holdLine(n))
	}
}

// ---- wait, status, drop -------------------------------------------------------

// waitTimeout reads --timeout: whole seconds, above zero.
func waitTimeout(value string, given bool) (time.Duration, error) {
	if !given {
		return waitLimit, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		return 0, usageErrorf(cmdqCommand, "%s takes a whole number of seconds above 0, not %q", timeoutFlag, value)
	}
	return time.Duration(n) * time.Second, nil
}

// waitForEntry waits until an entry has been seen to: it ran, a run of it
// failed after the wait began, it was dismissed or withdrawn, or the time ran
// out. Whichever it was, the entry's status is printed on stdout, so an agent
// reading the output has the outcome in words as well as in the exit code.
//
// The exit code is main's to choose, as every one is: what is returned is the
// outcome, in an OutcomeError, and main holds the table from outcome to number.
func waitForEntry(env *Env, store cmdq.Store, id string, limit time.Duration) error {
	if _, err := store.Find(id); err != nil {
		return noEntry(id, err)
	}
	// However the wait ends: see settleHolds for why here.
	defer settleHolds(store)
	start := time.Now()
	for {
		e, err := store.Find(id)
		if err != nil {
			return fmt.Errorf("%s left the history while it was being waited for", id)
		}
		if e.InHistory() || (!e.Failed.IsZero() && !e.Failed.Before(start)) {
			printStatus(env, store, e)
			switch e.Outcome {
			case cmdq.Ran:
				return nil
			case cmdq.Waiting:
				return &OutcomeError{Outcome: WaitRunFailed}
			case cmdq.Dismissed, cmdq.Withdrawn:
			}
			return &OutcomeError{Outcome: WaitDismissed}
		}
		elapsed := time.Since(start)
		if elapsed >= limit {
			printStatus(env, store, e)
			env.progressf("still waiting after %d s", int(limit/time.Second))
			return &OutcomeError{Outcome: WaitTimedOut}
		}
		time.Sleep(min(waitEvery, limit-elapsed))
	}
}

// entryStatus prints how an entry stands, and the last lines of its last run.
func entryStatus(env *Env, store cmdq.Store, id string) error {
	e, err := store.Find(id)
	if err != nil {
		return noEntry(id, err)
	}
	printStatus(env, store, e)
	return nil
}

// printStatus is status's answer, which wait prints too: one line saying how
// the entry stands, then what its last run left, each line through Visible.
func printStatus(env *Env, store cmdq.Store, e cmdq.Entry) {
	fmt.Fprintln(env.Stdout, cmdq.Describe(e, time.Now()))
	output := strings.TrimSuffix(store.Output(e), "\n")
	if output == "" {
		return
	}
	for line := range strings.SplitSeq(output, "\n") {
		fmt.Fprintln(env.Stdout, "  | "+cmdq.Visible(line))
	}
}

// dropEntry withdraws an entry nobody needs any more, which a wait on it
// reports as such.
func dropEntry(env *Env, store cmdq.Store, id string) error {
	err := store.Retire(id, cmdq.Withdrawn, time.Now())
	settleHolds(store)
	if errors.Is(err, cmdq.ErrNoEntry) {
		if e, found := store.Find(id); found == nil {
			return fmt.Errorf("%s has already left the list%s", id, asFields(field("it was", cmdq.Describe(e, time.Now()))))
		}
		return noEntry(id, err)
	}
	if err != nil {
		return fmt.Errorf("could not withdraw %s: %w", id, err)
	}
	env.progressf("withdrew %s", id)
	return nil
}

func noEntry(id string, err error) error {
	if errors.Is(err, cmdq.ErrNoEntry) {
		return fmt.Errorf("no entry %s\nan ID is what add printed, and the history keeps the last %d", id, cmdq.HistoryKeep)
	}
	return err
}

// ---- list, history -----------------------------------------------------------

// printEntries prints the waiting list, or the history, for a reader who is
// not at the list: an agent checking on what it queued, or a person over ssh
// with no popup. The entries are the answer, so they go to stdout; an empty
// list prints nothing there and says so on stderr.
func printEntries(env *Env, store cmdq.Store, history bool) error {
	read, empty := store.Pending, "nothing waiting"
	if history {
		read, empty = store.History, "no history yet"
	}
	entries, err := read()
	if err != nil {
		return fmt.Errorf("could not read the queue: %w", err)
	}
	if len(entries) == 0 {
		env.progressf("%s", empty)
		return nil
	}
	now := time.Now()
	for i, e := range entries {
		if i > 0 {
			fmt.Fprintln(env.Stdout)
		}
		fmt.Fprintf(env.Stdout, "%s  %s  (%s)\n", e.ID, cmdq.Visible(e.From), cmdq.Describe(e, now))
		fmt.Fprintf(env.Stdout, "  why: %s\n", cmdq.Visible(e.Why))
		fmt.Fprintf(env.Stdout, "  in:  %s\n", cmdq.Visible(e.Dir))
		for j, line := range strings.Split(cmdq.Visible(e.Command), "\n") {
			mark := ">"
			if j == 0 {
				mark = "$"
			}
			fmt.Fprintf(env.Stdout, "  %s %s\n", mark, line)
		}
	}
	return nil
}

// ---- the list ----------------------------------------------------------------

// showQueue opens the list on the terminal, which it needs: it reads keys one
// at a time and draws a screen of its own. Drawn on stderr, as every picker
// is, so stdout keeps the contract of carrying nothing but an answer, and
// there is none.
func showQueue(env *Env, store cmdq.Store) error {
	in, inOK := env.Stdin.(*os.File)
	out, outOK := env.Stderr.(*os.File)
	if !inOK || !outOK || !term.IsTerminal(int(in.Fd())) || !term.IsTerminal(int(out.Fd())) {
		return fmt.Errorf("the list needs a terminal%s", asFields(
			field("open it with", cmdqOpener(env)),
			field("or print it", env.copyable(env.Argv0+" cmdq list")),
		))
	}
	// Closing the popup from outside — tmux's display-popup -C, or anything
	// else that tells treewright to end — closes the list as q does, and a
	// command running from it is stopped and recorded as stopped first. Left
	// to Go's default, the signal ended treewright on the spot: the command
	// was left with the hangup of a closed terminal, which a command that
	// ignores it outlives, and the entry recorded nothing at all.
	//
	// SIGINT among them though the terminal will not send it, being raw:
	// whatever sends it from outside means the same as the other two.
	quit, stopListening := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT)
	defer stopListening()

	state, err := term.MakeRaw(int(in.Fd()))
	if err != nil {
		return fmt.Errorf("could not take the terminal: %w", err)
	}
	defer func() { _ = term.Restore(int(in.Fd()), state) }()

	resized := make(chan os.Signal, 1)
	signal.Notify(resized, syscall.SIGWINCH)
	defer signal.Stop(resized)

	return cmdq.Screen{
		Store:   store,
		Keys:    cmdq.NewKeyboard(in),
		Out:     out,
		Term:    out,
		Resized: resized,
		Quit:    quit.Done(),
		Color:   ui.ColorEnabled(out),
		Changed: func() { settleHolds(store) },
	}.Show()
}

// cmdqPopupSize is the popup the list opens in: most of the terminal it opens
// on. A command's output is what it ends up holding, and nobody can predict
// how wide that is — the one popup whose contents cannot be measured ahead.
func cmdqPopupSize(client string) (width, height int) {
	const (
		fallbackWidth, fallbackHeight = 120, 36
		minWidth, minHeight           = 60, 16
	)
	w, h, ok := tmux.ClientSize(client)
	if !ok {
		return fallbackWidth, fallbackHeight
	}
	return min(w, max(minWidth, w*9/10)), min(h, max(minHeight, h*9/10))
}

// ---- doctor ------------------------------------------------------------------

// checkCmdq reports on the queue, once somebody has used it — the directory
// existing, which only add and the list create, as reviews' cache does.
//
// It counts what is waiting, and the entries whose directory has gone, which
// is the one thing in the queue that goes wrong without anybody doing
// anything: `rm` took the worktree a command was queued in, and says nothing,
// since core knows nothing of the plugin. The list marks such an entry, and
// this is where somebody who has not opened the list hears of it.
func checkCmdq(r *report) {
	store := cmdq.Store{Dir: cmdq.Dir()}
	if !store.Exists() {
		return
	}
	r.in(cmdqCommand)
	pending, err := store.Pending()
	if err != nil {
		r.addf(levelWarn, "queue", "cannot be read\n%v", err)
		return
	}
	history, _ := store.History()
	r.addf(levelOK, "queue", "%s, %d in the history\n%s",
		count(len(pending), "command waiting", "commands waiting"), len(history), store.Dir)
	gone := 0
	for _, e := range pending {
		if info, err := os.Stat(e.Dir); err != nil || !info.IsDir() {
			gone++
		}
	}
	if gone > 0 {
		r.addf(levelWarn, "directories", "%s queued in a directory that has gone\nopen the list and dismiss them with d",
			count(gone, "command", "commands"))
	}
}

// ---- session-start -----------------------------------------------------------

// cmdqBriefing is what the cmdq feature tells an agent at the start of each
// session: that the queue is there, when to use it, and how. The reader is an
// agent, so it is written as instructions, with the commands spelled out as
// they are to be typed and the exit codes it will be handed.
//
// The key is read from tmux when the session starts, so the agent tells the
// person the key they actually have.
//
// It says what the hold does to the agent's own window, because two things the
// agent decides depend on it: the "!" points the person at the window and not
// at the list, so the key still has to be named; and a wait in the foreground
// keeps the turn open, so the window would never get as far as showing
// waiting.
func cmdqBriefing(*config.Config) string {
	opener := `"treewright cmdq" at a prompt`
	if keys := cmdqKeys(); keys != "" {
		opener = keys + ` (or "treewright cmdq" at a prompt)`
	}
	return `treewright's command queue is on in this repository (the cmdq feature).

When a command needs the person rather than you — sudo, an interactive login,
anything that asks for a password or wants their terminal — queue it instead of
pasting it into your reply:

    treewright cmdq add --why "one line on what it is for" <<'EOF'
    sudo installer -pkg ./toolchain.pkg -target /
    EOF

Keep the heredoc's delimiter quoted as shown, so your shell expands nothing on
the way in. add prints the entry's ID. Straight after it, start the wait in the
background, so you hear as soon as the person has run it:

    treewright cmdq wait <ID>

Then tell the person what you queued and that ` + opener + ` opens the
list, where Enter runs it. wait prints how it went and the last lines of
output, and exits 0 when it ran and exited 0, 5 when a run failed (it stays
queued, and the person may try again), 3 when the person dismissed it, and 4
when it was still waiting after an hour (--timeout to change that).
"treewright cmdq status <ID>" says the same at any time, and
"treewright cmdq drop <ID>" withdraws one you no longer need.

In a window treewright opened, your window shows waiting when your turn ends,
with a "!" on its name, while anything you queued is still on the list: you
are blocked on the person. It lets go as they run or dismiss what you queued,
and drop lets go with the entry. The "!" points them at your window, not the
list, so still tell them what you queued and how to open the list. Keep the
wait in the background: in the foreground your turn stays open, and the
window says working instead.

A run the person stopped is a failed run too, and exits 5, but wait's first
line says "last run stopped by the person" where a failure gives its exit
status. That was their decision, not the command's error: ask them what
happened before you change the command or queue it again.

Queue only what needs the person. Anything you can run yourself, run.`
}
