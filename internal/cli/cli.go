// Package cli parses treewright's arguments and runs the requested subcommand.
//
// Output follows one rule throughout: stdout carries the answer — the ls table,
// completion candidates, the shell integration script — and stderr carries
// everything else, so any command's output can be piped without progress lines
// or warnings contaminating it. Problems are prefixed "error: " or "warning: ",
// following git's convention; progress is unprefixed.
package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/jay-snyder/treewright/internal/config"
)

// Sentinels main uses to choose an exit code. Both mean "already reported".
var (
	// ErrSilent exits 1 without printing: the failure has been reported, or
	// needs no message, as when the user cancels a picker.
	ErrSilent = errors.New("silent failure")

	// ErrUsage exits 2, the conventional code for being invoked wrongly, as
	// distinct from a command that ran and failed.
	ErrUsage = errors.New("usage error")

	// ErrRefused exits 2 without printing, the refusal having been written to
	// stderr already. It is `guard` and nothing else: an agent's PreToolUse hook
	// reads 2 as "block this tool call" and hands stderr back to the agent as
	// the reason, so the exit code is the verdict and stderr is the message.
	//
	// It shares its code with ErrUsage because the hook protocol chose the code,
	// not treewright — 2 is the only value that blocks, and every other non-zero
	// exit is a note in the transcript with the call allowed through. That is
	// also why `guard` never returns a usage error: a mis-wired hook would
	// otherwise refuse every tool call in the session and hand back help text as
	// its reason. See cmdGuard.
	ErrRefused = errors.New("refused")
)

// WaitOutcome is how `cmdq wait` ended, when it ended any way but the one
// that exits 0: the command ran, and exited 0.
type WaitOutcome int

// The outcomes of a wait, each of which main gives a code of its own. Their
// numbers are main's to choose, and docs/compatibility.md lists them.
const (
	// WaitDismissed is an entry the person dismissed, or the agent withdrew.
	WaitDismissed WaitOutcome = iota + 1
	// WaitTimedOut is an entry still waiting when the time ran out.
	WaitTimedOut
	// WaitRunFailed is a run that failed after the wait began. The entry stays
	// on the list, for the person to try again.
	WaitRunFailed
)

// OutcomeError carries a wait's outcome to main, which turns it into an exit
// code — the one place codes are chosen. It has been reported already, on
// stdout in words, so main prints nothing for it.
//
// A type rather than a sentinel per outcome because the outcomes are one
// vocabulary with one table in main, and three sentinels would be three
// entries in main's list of things not to print, each a place to forget one.
type OutcomeError struct{ Outcome WaitOutcome }

func (e *OutcomeError) Error() string {
	switch e.Outcome {
	case WaitDismissed:
		return "dismissed or withdrawn"
	case WaitTimedOut:
		return "still waiting when the time ran out"
	case WaitRunFailed:
		return "a run failed"
	}
	return "waited"
}

// usageError is a command invoked wrongly: a bad flag, a missing or extra
// argument. Run turns it into a message plus that command's help.
type usageError struct {
	command string // "" for an error about treewright itself
	message string
}

func (e *usageError) Error() string { return e.message }

func usageErrorf(command, format string, args ...any) error {
	return &usageError{command: command, message: fmt.Sprintf(format, args...)}
}

// canonicalName is the binary's own name, as against the name a user typed for
// it. It is the fallback for Argv0, what a popup falls back to when it cannot
// find its own path, and the spelling `guard` recognizes in a command line —
// three places that have to agree, and none of which is help prose, where the
// word is written out for a reader rather than matched.
const canonicalName = "treewright"

// Env is everything a subcommand needs from the outside world. Passing this in
// rather than reading globals is what makes the subcommands testable: a test can
// point the streams at buffers and assert on exactly what each one received.
type Env struct {
	Args    []string  // arguments after the program name
	Argv0   string    // the name the binary was invoked by: "treewright", or "tw"
	Version string    // build version, for `treewright version`
	Stdout  io.Writer // the answer
	Stderr  io.Writer // progress, warnings, prompts

	// Stdin is a payload a caller pipes in. Only the commands agent hooks run
	// read it — `guard` its tool call, `session-start` and `signal clear` the
	// session starting or ending — and it is here rather than read from
	// os.Stdin directly for the reason every other stream is: a test points it
	// at a buffer.
	Stdin io.Reader

	// EvalFile is a path the shell integration wants shell commands appended
	// to, so treewright can affect the calling shell. From $TREEWRIGHT_EVAL_FILE.
	EvalFile string
}

func (e *Env) defaults() {
	if e.Argv0 == "" {
		e.Argv0 = canonicalName
	}
	if e.Stdout == nil {
		e.Stdout = os.Stdout
	}
	if e.Stderr == nil {
		e.Stderr = os.Stderr
	}
	if e.Stdin == nil {
		e.Stdin = os.Stdin
	}
	if e.EvalFile == "" {
		e.EvalFile = os.Getenv("TREEWRIGHT_EVAL_FILE")
	}
}

// The writers a subcommand reports through — progressf, warnf, errorf — live in
// message.go, with the rules about how a message that runs to several lines is
// laid out.

// ---- command table ---------------------------------------------------------

type flagDoc struct {
	names string // "-f, --force"
	desc  string
}

type command struct {
	name    string
	aliases []string // accepted spellings, kept out of help so one name is canonical
	args    string   // argument spec shown in usage, e.g. "<slug> [window-name]"
	summary string   // one line, for the command list
	long    string   // optional detail paragraphs
	flags   []flagDoc
	hidden  bool // kept out of help and completion

	// plugin marks an opt-in plugin rather than part of the worktree tool. It
	// is dispatched, documented and completed like any other command, and
	// listed in help under a heading of its own, after the core commands — so
	// the first screen of help is still the worktree tool, and a plugin reads
	// as something that can be ignored. See docs/plugins.md.
	plugin bool
	run    func(*Env, []string) error
}

// argRepo is how an optional repo name is spelled in a usage line. Named once
// because it appears in seven commands' specs and in the help those render: the
// commands that take a repo all take it the same way, and an eighth added later
// should read the same as the seven.
//
// These are the commands whose only argument is a repository, so a positional
// can be one. Every other command's positionals are slugs and messages, and
// there --repo is the spelling — argRepoFlag. Both are accepted everywhere; see
// namedRepo in address.go for why there are two and why naming it twice is
// refused.
const argRepo = "[repo]"

// argRepoFlag is how --repo is spelled in the usage line of a command whose
// positionals are already taken.
const argRepoFlag = "[" + repoFlag + " <name>]"

// commands is ordered as it should read in help: first the four that get you
// into a worktree, then inspection, then teardown, then installation.
//
// Several carry aliases for the name a newcomer is likelier to reach for.
// They are deliberately absent from help and completion: accepting a second
// spelling costs nothing, but listing it would present two names for one thing
// and leave the reader deciding which is real.
//
// Populated in init rather than as a var literal because the table names
// cmdComplete, which reads the table back to list a command's flags — written as
// one literal, Go rejects that as an initialization cycle.
var commands []*command

func init() {
	commands = []*command{
		{
			name:    "new",
			aliases: []string{"create"},
			args:    "[-p <text>] " + argRepoFlag + " <slug> [window-name]",
			summary: "create a worktree and branch, and open a tmux window in it",
			long: `Creates the worktree repo-<slug> on branch <prefix><slug>, copies in the
configured carry_files, runs post_create in the background, and opens a tmux
window running the configured command.

A repo whose branch_prefixes lists several — "feature/", "bug/", "chore/" — picks
between them by naming one: "new bug/eng-1" branches bug/eng-1, while the worktree
stays repo-eng-1 and the slug stays eng-1. A bare slug gets the first in the list,
and a prefix that is not in it is refused rather than guessed at.

The window goes in this repository's own tmux session — named after its config —
which is created if it is not running yet, so one repository's windows never mix
with another's. Outside tmux the window is still created, detached, and treewright
prints the command to attach with.

The branch always forks from origin/<base_branch>; there is deliberately no flag
to base it on anything else. When origin is unreachable, the local base branch is
used instead and that is reported. Commits sitting unpushed in your main checkout
are not in the new worktree either, files and all, so that is reported too — push
and recreate it, or cherry-pick them over.

When a branch of that name already exists — your own earlier work, or a colleague's
pull request you have fetched — it is checked out rather than recreated, so this is
also how you get a worktree onto an existing branch.

The window is named after a ticket key found in the slug, or after the slug
itself, cut to fifteen characters when it is longer, unless [window-name]
overrides it. Either way it keeps the case you typed. A repository that tracks
no tickets sets ticket_pattern = "" and always gets the second.

--prompt hands the agent its first instruction, so the window opens already
working rather than waiting to be told what the work is. The text lands where
the command template says with {prompt} — the default is
"claude --name {name} {prompt}" — shell-quoted as one argument. Without the
flag the placeholder simply disappears; with the flag and no placeholder to
take it, the error says where to write one.

{name} is the name the window's agent answers to: the repository's config name,
a hyphen, and the slug — storefront-eng-142 — which an agent with messaging of
its own can reach it by. "treewright ls --json" reports it as agent_name.
Because those names are shared by every registered repository, a slug whose
name another repository's agent already answers to is refused.

--repo names the repository to make the worktree in, by the name its config is
registered under, instead of the one you are standing in. Everything follows
that repository: its branch prefixes, its base branch, its worktree directory
and its tmux session — and the progress lines say whose base branch is being
forked, since a branch name alone never did. Naming another repository also
leaves your tmux client where it is: the window is opened and left current in
that repository's session, and "treewright attach <repo>" is the way over.

--prompt-file is the same instruction, for a brief too long to type: the prompt
becomes one line telling the agent to read that file, so its size never counts
against the ceiling tmux puts on how long a command it will run. The path is
made absolute and travels in the agent's command line, so the file has to
outlive the command — treewright neither copies it nor deletes it, and clearing
it up once the work has landed is yours. The two flags fill one setting, and
passing both is an error rather than a precedence rule to learn.`,
			flags: []flagDoc{
				promptFlagDoc,
				promptFileDoc,
				repoFlagDoc,
			},
			run: cmdNew,
		},
		{
			name:    "move",
			args:    "[-p <text>] [--keep] <slug> [window-name]",
			summary: "move uncommitted work out of the main checkout into a new worktree",
			long: `For work you started in the main checkout before realizing it wants a
branch of its own. It makes the worktree exactly as "new" does — same fork
point, same carried files, same post_create, same window — and carries the
uncommitted work over on the way.

Everything not committed goes: staged and unstaged changes, and the files git
does not yet track. Files git ignores stay, since those are what carry_files
copies into every worktree. The main checkout is left as it was at HEAD.

Nothing is thrown away until the work has demonstrably arrived. It travels as a
patch under .git/treewright/, which is applied in the new worktree and checked
there before the main checkout is touched at all; a failure anywhere before that
leaves the checkout untouched, says so, and names the patch, which is a second
copy of the work and the way in by hand. --keep leaves the checkout alone even
on success, for when you want the work in both places.

While another agent reports working in the main checkout — a scratch window's,
or the base window's when this is run from somewhere else — the move is refused
before anything is written: clearing the checkout would change files under that
agent, and the work in it may be that agent's. Wait for it to finish, or pass
--keep, which copies the work and leaves the checkout alone.

The work arrives staged, because a three-way apply goes through the index.

stdout is the new worktree's path, so cd "$(treewright move eng-1)" works, and
--prompt and --prompt-file hand the agent its instructions as they do on "new".`,
			flags: []flagDoc{
				promptFlagDoc,
				promptFileDoc,
				{"--keep", "leave the work in the main checkout as well"},
			},
			run: cmdMove,
		},
		{
			name:    "resume",
			aliases: []string{"reopen"},
			args:    "[-p <text>] [--fresh] " + argRepoFlag + " [slug]",
			summary: "reopen a window on an existing worktree",
			long: `Opens a tmux window running the configured resume_command in the
worktree, or switches to the window already open there — following it into
another session if that is where it turns out to be.

With no slug a menu is shown. Naming a slug skips it, and an unambiguous prefix
of one is enough.

The scratch windows standing in the main checkout are rows too, under the base
row, and naming one — in full — switches to it. One whose window a restart or a
kill took is still a row, and resuming it reopens the window on the conversation
its agent was having. A scratch session ends when its agent is quit or when
"treewright close" closes it, and an ended one has nothing to resume:
"treewright scratch <name>" is what opens another.

The base checkout heads that menu, so the window you return to between worktrees
is reachable from the same key as the rest — and after a reboot, which a checkout
on disk survives and a tmux session does not, it is reopened along with them. Name
it "base" or name the branch it is parked on. It resumes like every other row,
on the base window's own conversation rather than the latest one in the main
checkout, which may be a scratch window's; "treewright base" is the way in that
opens it fresh.

Those conversations are the agent's to name. Its SessionStart hook reports each
one as it begins, and treewright keeps the id under .git/treewright/sessions/
for the base window and each scratch window. That needs an agent module that
resumes by id — agent = "claude" — and a resume_command left as the module's
own; otherwise every window resumes with resume_command, as a worktree always
does.

resume_command is "carry on where I left off", and there is not always anything
to carry on from: a worktree whose first window never opened, or an agent that
started once and ended before it recorded a session. Where it fails without ever
getting going, the window runs command instead and says which it is running, so
you get an agent rather than a window parked on "nothing to continue". One that
ran for a while and then failed is left on screen exactly as before — that
output is the whole reason the window is held open.

--fresh asks for the same thing outright: run command, not resume_command, and
start a new session however much there was to continue. It works on the base
checkout too.

--prompt hands the resumed agent its next instruction, at the {prompt}
placeholder of whichever command runs — so it has to fit both templates, since
either may be the one that ends up reading it. It only reaches an agent the
resume actually starts: a window that was already open is switched to as usual,
with a warning that the prompt went undelivered and how to reach the agent
standing in it — by its own messaging, at the name it answers to, where it has
one, and by "treewright send" where it does not.

--repo resumes a worktree of another repository, named by its config. As with
"new", your client stays where it is when the repository is not the one you are
standing in — the window is made current in its own session, and "treewright
attach <repo>" goes there.

--prompt-file names a file holding the instructions instead, and the prompt
becomes one line telling the agent to read it. See "treewright help new" for
what that buys and what it leaves you to clean up.`,
			flags: []flagDoc{
				{promptFlagNames, "text for the resumed agent, placed at the command's {prompt}"},
				promptFileDoc,
				{freshFlag, "start a new session: run command rather than resume_command"},
				repoFlagDoc,
			},
			run: cmdResume,
		},
		{
			name:    "send",
			args:    "[-n] " + argRepoFlag + " <slug> <message>",
			summary: "type one line at the agent in a worktree's window",
			long: `Types a message into the window open on a worktree and presses Enter,
which is how an agent already running gets its next instruction. --prompt only
reaches an agent a resume actually starts; this reaches the one standing there.

It is for a person, and for an agent with no messaging of its own. An agent that
can message another session by name should use that instead — each agent's
name is the agent_name "treewright ls --json" reports — since a message sent
that way arrives between the receiver's own steps rather than as keystrokes
landing on whatever its screen is showing. Everything below is what typing at a
screen takes to be safe, and it still cannot be made as safe as that.

An unambiguous prefix of a slug is enough, "base" reaches the main checkout's
window, and a scratch window's name reaches the agent in it. There has to be a
window open — "treewright resume <slug>" is what opens one.

What the window is showing is printed first, every time. An agent sitting on a
question with options takes the next keystrokes as the answer to it, so a
message sent blind can pick an option nobody read; reading the pane changes
nothing and costs one tmux call. --dry-run stops there and sends nothing, which
is also how you look at a window without having anything to say — the message
can be left off entirely.

One line only. Enter is what submits, so a message with a line break in it would
post the rest as further turns: that is refused, and the way through is the one
--prompt-file takes — put the text in a file and send a line naming it.

--repo reaches an agent in another repository, which is the way one agent hands
work to another across sessions: "treewright send --repo storefront base" types
at the agent in storefront's base window, and any of its slugs reaches a
worktree. Every rule above holds unchanged there and matters more, since the
sender cannot see the receiving session at all — which is exactly why the pane
is printed first.

The window you are running in is refused too. A message sent to yourself arrives
in this session ahead of whatever you were answering, and reads afterwards as an
instruction from somewhere else.

Nothing is printed to stdout: there is no answer here, only something done.`,
			flags: []flagDoc{
				{"-n, --dry-run", "show what the window is displaying and send nothing"},
				repoFlagDoc,
			},
			run: cmdSend,
		},
		{
			name:    "cd",
			args:    argRepoFlag + " [slug]",
			summary: "move your shell into a worktree",
			long: `Changes the calling shell's directory to a worktree, choosing from a
menu when no slug is given. An unambiguous prefix of a slug is enough, and "base"
moves you to the main checkout.

The path is also printed, so this works without the shell integration as
cd "$(treewright cd <slug>)" — but with the integration loaded, treewright moves your
shell for you.`,
			flags: []flagDoc{repoFlagDoc},
			run:   cmdCd,
		},
		{
			name:    "base",
			aliases: []string{"main", "home"},
			args:    argRepo,
			summary: "open a window on the main checkout",
			long: `Opens the persistent base window in the main checkout, for launching
worktrees and asking general questions rather than for feature work. Warns when
the checkout has drifted off the base branch.

It is the same window every time: one already sitting in the main checkout is
selected rather than a second one being opened beside it. Being the repository's
session's first window, it is also what keeps that session alive as worktrees come
and go.

"treewright resume" reaches the same window, since the base checkout is a row of its
menu. The difference is only ever visible on the first open of the day: this runs
command, for a general-purpose window, where resume runs resume_command.

Naming a repository other than the one you are standing in opens its base window
without moving your tmux client to it. "treewright attach" is what moves you.

A second agent in the main checkout is "treewright scratch", which this never
opens: however many scratch windows stand there, the base window is the one
this means.`,
			flags: []flagDoc{repoFlagDoc},
			run:   cmdBase,
		},
		{
			name:    "scratch",
			args:    "[-p <text>] [--reuse] " + argRepoFlag + " <name> [window-name]",
			summary: "open another window on the main checkout, under a name of its own",
			long: `Opens another agent window in the main checkout, for work that needs an
agent and no branch — investigating, answering a question, reviewing a pull
request, orchestrating the agents in the worktrees. It runs the configured
command, and there is no worktree to clean up afterwards.

You name it, and the name is how everything else reaches it: "treewright send
<name>" types at its agent, "treewright close <name>" closes it, and "treewright
resume <name>" switches to it. Its agent answers to the repository's config
name, a hyphen and this one — storefront-review-42 — for an agent with
messaging of its own, and a name another registered repository's agent already
answers to is refused. ls lists it under the base row, with the status
"scratch". The name follows a slug's rules, and one already answering for
something — a worktree, a scratch session, the base checkout — is refused,
since those commands take any of them and could not tell two apart.

Unlike "treewright base", this opens a new window rather than finding one: the
base window stays the one window "base" means, however many of these stand
beside it. The window is named after a ticket key in the name, or after the
name itself, as a worktree's window is, unless [window-name] overrides it.

Its conversation outlives its window. Lost to a restart or a kill, it is
listed with no window, "treewright resume <name>" reopens it on the same
conversation, and "treewright restore" reopens it with the rest. It ends when
its agent is quit, or when "treewright close <name>" closes it, window or no
window — after which the name is free again. This needs an agent module that
resumes by id, as "treewright help resume" says.

--reuse makes the name a handle to come back to: a scratch session already
answering to it is reached instead of refused. An open one is switched to, and
whether its agent gets the prompt depends on whether it has a name to be
messaged at: if it does, nothing is typed, and the prompt is reported
undelivered with that name, to be sent by the agent's own messaging; if it does
not, the prompt is typed at it, as "treewright send" types it. One lost to a
restart is reopened on its conversation, under the [window-name] given this
time. With no session by that name, one is opened as usual. A worktree's slug
and the base checkout's names are still refused, and nothing is matched by
prefix. A prompt with a line break in it is refused whichever of these it
meets, since it may be typed; --prompt-file's is one line.

--prompt and --prompt-file hand the agent its first instruction, as they do on
"new". --repo opens the window in another repository and leaves your tmux
client where it is. Without tmux the command runs here instead, in the main
checkout, as it does for "base" — and under --reuse, a session lost to a
restart has its conversation run here.

Nothing is printed to stdout: the answer is a window, and the name you gave it.`,
			flags: []flagDoc{
				promptFlagDoc,
				promptFileDoc,
				{reuseFlag, "reach a scratch session already answering to the name, rather than refuse it"},
				repoFlagDoc,
			},
			run: cmdScratch,
		},
		{
			name:    "restore",
			args:    "[-d] [--fresh] " + argRepo,
			summary: "reopen a repository's windows after a restart, and attach to them",
			long: `Opens the windows a repository's session should have after the
machine has restarted: the base window in the main checkout, then a window for
each scratch session the restart interrupted, then one window per worktree,
each carrying on where it left off with command behind it — the same resume
that "treewright resume" gives one window at a time. Then attaches this
terminal to the session.

What it opens is what "treewright ls" lists, which is why there is nothing to
preview and no --dry-run: the listing is the answer.

No layout is saved and none is replayed. The worktrees on disk are the record,
so what you get is a tidied session — the base window first, then its scratch
windows, then the worktrees, in the order ls prints them — rather than a
photocopy of the session you lost, with its window order and its splits. What
is kept is only which conversation each agent in the main checkout was having,
written by the agent's own hooks, so the base window and each scratch window
resume that one rather than the latest one there.

A window already open is left exactly as it is, so this is also what to type in
a session that is already up: it opens whatever is missing.

On a clean restore it attaches at once and says nothing, the session being its
own report. Where a window could not be opened it stays out instead, so that
report can be read, and names "treewright attach <repo>" as the way in. -d asks
to be left out either way. Without a terminal to hand tmux — a startup file, a
script — the attach is skipped and said rather than failed.

--fresh runs command rather than resume_command, as it does for resume: a new
agent session in every window, however much there was to continue.

One repository per invocation, and one terminal tab per repository is the shape
this is for. "treewright base" remains the way to open a repository's very first
window.`,
			flags: []flagDoc{
				{"-d, --detached", "leave the session running and stay out of it"},
				{freshFlag, "start new agent sessions: run command rather than resume_command"},
				repoFlagDoc,
			},
			run: cmdRestore,
		},
		{
			name:    "attach",
			args:    argRepo,
			summary: "attach this terminal to a repository's tmux session",
			long: `Puts you in the session holding a repository's windows, on whichever
window was current there when you left — which is what makes this different from
resume, that being a request for one particular worktree.

Inside tmux the client is moved instead, since attaching a second client to a
session the first one is already in is the nesting tmux warns about.

The session has to exist. "treewright restore" is what opens a repository's
windows after a restart, and so what usually brings its session back; "treewright
base" opens the first window of all.`,
			flags: []flagDoc{repoFlagDoc},
			run:   cmdAttach,
		},
		{
			name:    "popup",
			args:    "[-c <client>] [-d <dir>] <command> [arguments]",
			summary: "run a treewright command in a tmux popup sized to its output",
			long: `Opens a tmux popup and runs "treewright <command>" inside it, having
first worked out how big that popup needs to be.

tmux sizes a popup when it is created and offers no way to fit one afterwards:
-w and -h take cells or a percentage of the terminal. A percentage is the wrong
unit for a picker, whose height is the number of worktrees and whose width is the
widest slug — neither of which grows when the terminal does, so on a wide
terminal most of the popup is empty. This is what the key bindings printed by
"treewright tmux-init" go through.

--client names the terminal to draw on. It matters because a tmux command run
from outside tmux has no association with the client that asked for it, so with
two terminals attached to two sessions the popup opens over whichever has been
busier. A binding passes #{client_tty}, which run-shell expands.

--dir names the directory the popup is for, which decides both the repository
treewright answers about and the worktree it marks as the one you are in. It is
needed because run-shell does not run in the calling pane's directory: it runs in
the tmux server's, wherever that was started. A binding passes
#{pane_current_path}, expanded the same way.`,
			flags: []flagDoc{
				{"-c, --client", "terminal to open the popup on (a tmux client, e.g. #{client_tty})"},
				{"-d, --dir", "directory the popup is for (a pane's path, e.g. #{pane_current_path})"},
			},
			run: cmdPopup,
		},
		{
			name:    "signal",
			args:    "<state>",
			summary: "record the state of the agent running in this worktree",
			long: `Stamps the tmux window the agent is running in with an agent state —
working, waiting, done, or clear — as the window option @treewright_agent_state.
From a window treewright did not open, it stamps the one belonging to the
checkout you are standing in instead. The state shows in the AGENT column of
"treewright ls" and as agent_state in its JSON, and "waiting" also puts a marker
on the window's name (!eng-142), so the one window that needs a person shows in
any status line with nothing added to tmux.conf.

This is for an agent's own hooks to run rather than for typing: a hook that
fires when the agent starts work, blocks on you, or finishes runs
"treewright signal" with the matching state, and the ls table answers which of
your worktrees wants attention. The state lives on the window and dies with it,
so a closed window never leaves a stale claim behind.

"clear" is what an agent's SessionEnd hook runs, and it also reads that hook's
payload on stdin: when the agent in a scratch window ended because a person quit
it, the scratch session is over, and its recorded conversation goes with it.
Every other ending — a kill, a restart, a /clear — leaves the record alone.

Anywhere out of scope — outside tmux, outside a registered repository, in a
checkout with no window — it exits 0 and prints nothing. Hooks fire in every
session the agent runs, and most of those are none of treewright's business; a
hook that complains about that would nag from every plain terminal.`,
			run: cmdSignal,
		},
		{
			name:    "guard",
			summary: "refuse a tool call that would mutate another worktree",
			long: `Reads a coding agent's PreToolUse hook payload on stdin and decides
it: a tool call that would change a treewright worktree other than the one the
agent is standing in is refused, and everything else is allowed through.

This is for an agent's own hooks to run rather than for typing. The claude
plugin wires it, and the refusal it prints is what the agent reads: the work in
a worktree belongs to the agent in that worktree's window, so the way on is to
hand the instructions over with "treewright resume <slug> --prompt-file", or in
one line to the agent standing there — by its own messaging where it answers to
a name, and by "treewright send <slug>" where it does not — not to do the work
from here.

Reads of another worktree are never refused — reviewing what another agent
wrote is legitimate, and has to stay cheap. Neither is anything treewright's
own commands do, since rm, close, resume and send name worktree paths
constantly. What is refused is a write: an edit under that path, a
"git -C <path> commit", a "cd <path>" followed by something that changes it,
output redirected into it.

Anywhere out of scope — outside tmux, outside a registered repository, in a
repository with no worktrees, on a payload it cannot read, or invoked with
arguments it does not know — it exits 0 and allows the call. Agent hooks fire
in every session the agent has, and a guard that refused whatever it could not
place would be argued past rather than fixed.

Exit 2 is the refusal, that being the one code a PreToolUse hook blocks on, and
the reason goes to stderr for the agent to read. Nothing is printed to stdout.`,
			run: cmdGuard,
		},
		{
			name:    "session-start",
			summary: "run the optional features this repository switched on",
			long: `Runs whichever of a repository's optional features are due at the start of
an agent session, and prints what each of them did.

This is for an agent's own hooks to run rather than for typing. A SessionStart
hook's plain stdout is added to the session as context, so what this prints is
addressed to the agent: it is how the agent learns that the checkout it is
about to work in moved under it.

It also records, without a word, which conversation the session is, when it
starts in the base window or a scratch window: the id in the hook's payload on
stdin, kept under .git/treewright/sessions/. That is what lets resume and
restore reopen those windows on their own conversations, the directory not
being enough to tell them apart. It is not a feature and is not switched on:
it happens wherever the agent module resumes by id.

Features are off unless a config lists them by name, and off is the permanent
default — each one is work treewright does on its own initiative, at a moment
nobody typed anything:

    features = ["fresh-base"]

The features that exist:

` + featureHelp() + `
Anywhere out of scope — outside a registered repository, in a repository that
switched nothing on, in a checkout a feature does not apply to, or with a
feature that found nothing to do — it exits 0 and prints nothing. Agent hooks
fire in every session the agent has, and most of those are in repositories
treewright has never heard of.`,
			run: cmdSessionStart,
		},
		{
			name:    "ls",
			aliases: []string{"list", "status"},
			args:    "[--json] " + argRepo,
			summary: "list worktrees with their status",
			long: `Prints one row per worktree: slug, status, divergence from
origin/<base_branch>, and the tmux window open in it, by name. A window that is
not in this repository's session is shown as session:window, since that is why
resuming it would move you somewhere unexpected. The worktree you are standing in
is marked with an asterisk.

The base checkout heads the listing, as it heads the resume menu, under the branch
it is parked on. Its status is "base" rather than one of the removable ones, and
its divergence is how far your main checkout has drifted from origin — whether
what you are reading there is stale. Its scratch sessions follow, by name, with
the status "scratch" and no divergence of their own — with no window, where a
restart took one that resume and restore will reopen.

With no worktrees yet the table prints nothing, "no worktrees" being the whole of
the answer, while --json still carries the base row: a schema whose first row
comes and goes is one every reader has to test before using.

Changes no working tree, branch, or ref, though detecting a squash merge writes a
dangling object to the object database. It also does not fetch, so a branch that
landed since your last fetch still reads as active; rm and prune fetch before they
judge, and so can disagree with a stale listing.`,
			flags: []flagDoc{
				{"--json", "print machine-readable output instead of a table"},
				repoFlagDoc,
			},
			run: cmdLs,
		},
		{
			name:    "rm",
			aliases: []string{"remove", "delete"},
			args:    "[-f] [-y] " + argRepoFlag + " <slug>",
			summary: "tear down a worktree and its branch",
			long: `Removes the worktree, deletes the local branch, and prunes the stale
remote-tracking ref.

Refuses when the branch holds work that exists nowhere else — uncommitted changes
or commits on no origin ref — unless --force is given. Work that reached origin
only as a squash merge is recognized as landed and does not trigger the refusal.

An unambiguous prefix of a slug is enough to name it.

The tmux window open on that worktree is now pointing at a directory that no
longer exists, so treewright offers to close it — the window named after the worktree,
not whichever one you happened to run this from.`,
			flags: []flagDoc{
				{"-f, --force", "remove even when unsaved work would be lost"},
				{"-y, --yes", "close the worktree's tmux window without asking"},
				repoFlagDoc,
			},
			run: cmdRm,
		},
		{
			name:    "prune",
			args:    "[-y] " + argRepo,
			summary: "remove every merged, clean worktree",
			long: `Lists the worktrees whose branch has landed in origin/<base_branch> and
whose tree is clean. Nothing is removed until --yes is given.

A pushed but unmerged branch is never a target: prune reaps landed work, not open
pull requests.

Closing the tmux window left open on each removed worktree is asked about
separately: --yes answers for the worktrees, not for windows that may still have
something running in them.`,
			flags: []flagDoc{
				{"-y, --yes", "actually remove them, instead of listing"},
				repoFlagDoc,
			},
			run: cmdPrune,
		},
		{
			name:    "close",
			args:    argRepoFlag + " [slug]",
			summary: "close the tmux window open on a worktree",
			long: `Closes the window treewright opened on a worktree, and nothing else —
the worktree, the branch and any work in them are left alone. "treewright rm" is
what removes those.

Run with no slug inside a worktree or scratch window, it closes that window: the
one it is running in, found from the pane rather than from a name. That is how
an agent closes its own window, and the one way to do it that cannot name the
wrong window.

Which windows it may close depends on the window it is run in. From inside a
worktree or scratch window, only that window. The base window, from inside none
of treewright's windows, its own included: a person closes it from a shell
outside them, or by quitting its agent. From the base window, another window
once that window's agent has run "treewright yield", which is the agent
saying nothing in it would be lost. From outside treewright's windows, any.
Everything else is refused before anything happens, and there is no flag past
it.

It works after the worktree is gone, which is mostly what it is for. rm and
prune do not close a window without being asked, since something may still be
running in it, so with nobody to prompt they name this command instead. The
window is found by the directory treewright recorded on it, and that record
outlives the directory.

An unambiguous prefix of a slug is enough while the worktree is still there;
once it has been removed there is nothing to match against, so name it in full.
"base" names the main checkout's window, and a scratch window's name names
that one.

Closing a scratch window ends its session, not only its window: its
conversation is no longer kept, so neither resume nor restore will reopen it.
A scratch session whose window a restart took is ended the same way, with no
window to close. The base window's conversation is kept however its window is
closed.

--repo closes a window in another repository's session. Slugs collide across
repositories — two of them called "fix" is the ordinary case, not a contrived
one — so every hint treewright prints for this command names the repository, and
so should you.

Closing a session's last window ends the session, which moves an attached client
elsewhere or detaches it, and closing the window you are running in is the last
thing that happens in that session. Both are said before the window goes.

Nothing is printed to stdout: there is no answer here, only something done.`,
			flags: []flagDoc{repoFlagDoc},
			run:   cmdClose,
		},
		{
			name:    "yield",
			args:    "",
			summary: "mark the window you are in as safe for the base window to close",
			long: `Marks the window it is run in as safe to close: nothing the agent in it
is doing would be lost. It is how an agent answers the base window asking to
close it, since treewright cannot read a reply. "treewright close" and
"treewright rm --yes" from the base window close another window only once its
agent has run this.

It marks only the window it is running in, found from the pane, so no agent can
yield a window but its own. The mark lasts until the agent is handed its next
prompt, and goes with the agent if it exits; window_yielded in
"treewright ls --json" reports it.

Run it only when that is true. An agent with work in flight, or with work it
has not handed on, says so to whoever asked instead.

Outside a worktree or scratch window it is an error, there being no window here
for anyone to close. The base window is never closed from inside treewright's
windows, so it has nothing to yield.

Nothing is printed to stdout.`,
			run: cmdYield,
		},
		{
			name:    "setup",
			args:    "[-n] [--refresh] [name]",
			summary: "write a config for the repository you are standing in",
			long: `Registers the current repository by writing a config file for it,
filling in what can be detected: the main checkout, the base branch from
origin/HEAD, a branch prefix from your git email, and any gitignored env files
worth carrying into new worktrees.

Everything it guesses is reported and written as editable TOML — the file is the
record, not this command, and it says which values were read off the repository
and which were guessed. It refuses to overwrite an existing config.

The name defaults to the repository's directory name, and is what you pass to
commands that take a [repo].

--refresh regenerates a config that already exists, in place. Nothing is
detected again: every setting the file holds is written back as it stands, and
what changes is the version stamp, the commentary, and any key the generator has
learned to write since. That is how a repository registered two releases ago
gets the file treewright writes today. With no name it refreshes the config in
force where you are standing; with -n it prints the result instead.`,
			flags: []flagDoc{
				{"-n, --dry-run", "print the config instead of writing it"},
				{"--refresh", "regenerate an existing config in place, keeping its settings"},
			},
			run: cmdSetup,
		},
		{
			name:    "config",
			args:    argRepo,
			summary: "print the settings in force, defaults included",
			long: `Prints the configuration this repository is actually running under:
every setting with its value, defaults filled in, paths expanded, and the file it
was read from.

What a config file leaves out is where confusion lives — this is how you find out
which base branch a command would really fork from.`,
			flags: []flagDoc{repoFlagDoc},
			run:   cmdConfig,
		},
		{
			name:    "doctor",
			summary: "check the installation and every registered config",
			long: `Verifies the parts that have to line up for treewright to work: tmux
installed, the shell integration loaded, the registry readable, and for each
config its main checkout, origin remote, base branch, carry_files and command.

Exits non-zero when a check fails, so it can gate a setup script. Warnings — a
missing carry file, no tmux server running yet — do not fail the run.`,
			run: cmdDoctor,
		},
		{
			// Named for what it does to a shell, leaving "init" to read as
			// "initialize this repository" — which is what a newcomer expects it to
			// mean, and is what setup does.
			name:    "shell-init",
			args:    "<shell>",
			summary: "print the shell integration for zsh, bash, or fish",
			long: `Prints a snippet to load from your shell's startup file:

    eval "$(treewright shell-init zsh)"     # or bash
    treewright shell-init fish | source

It defines a wrapper function, so that cd can move your shell and rm can move it
out of a directory it just deleted, and registers tab completion.`,
			run: cmdInit,
		},
		{
			name:    "tmux-init",
			args:    "[--apply] [--{resume,new,reviews,cmdq}-key <key>]",
			summary: "print the tmux integration: popup key bindings and titles",
			long: `Prints tmux configuration to load from your tmux.conf:

    run-shell 'treewright tmux-init --apply'

    treewright tmux-init > ~/.config/treewright/treewright.tmux
    source-file ~/.config/treewright/treewright.tmux

It binds prefix + G to switch worktrees and prefix + N to start one, both by
opening treewright in a popup — which is the only way to reach it from a window
whose pane is the agent itself and has no shell to type into. It also turns
terminal titles on, and documents the window options treewright records for a
status line to read.

Both keys are free in stock tmux, and their lowercase twins are harmless if you
miss the shift: g does nothing to an ordinary pane and n is next-window. Where
that is not true of your own config, move them:

    treewright tmux-init --resume-key V --new-key C-n

An empty key omits its binding, so --new-key "" binds only the picker. Anything
more than the keys — the popup size, a binding of your own — is what printing to
a file is for.

--reviews-key binds the reviews plugin's picker, and is the one key with no
default: nothing about a plugin is bound until you ask for it. Given, the
snippet also prints the plugin's status-line pill and its click binding as
comments, for you to place in your own tmux.conf — treewright never sets your
status line. See "treewright help reviews".

--cmdq-key binds the cmdq plugin's list of commands an agent queued for you to
run, with no default for the same reason. See "treewright help cmdq".

--apply loads the same text into the running server, flags included, for the
one-line form above; printing is the default, since these are key bindings and
worth reading first.`,
			flags: []flagDoc{
				{"--apply", "load it into the running tmux server instead of printing it"},
				{"--resume-key", "prefix key that switches worktrees (default G, empty to omit)"},
				{"--new-key", "prefix key that starts a worktree (default N, empty to omit)"},
				{"--reviews-key", "prefix key that picks a pull request to review (no default)"},
				{"--cmdq-key", "prefix key that opens the list of queued commands (no default)"},
			},
			run: cmdTmuxInit,
		},
		{
			name:    "agent-init",
			args:    "[--local] [--print] <agent>",
			summary: "install the plugin that wires an agent to treewright",
			long: `Installs an agent's plugin into the agent's own user-level directory,
covering every repository you work in. It holds two things, one in each
direction: the agent's own hooks wired to "treewright signal", so the window it
runs in says whether it is working, waiting on you, or done — the AGENT column
of "treewright ls", and a marker on the window's name when it needs a person —
and a skill teaching the agent to drive treewright, from reading what is in
flight with "treewright ls --json" to starting parallel work with new and a
--prompt.

For claude that is ~/.claude/skills/treewright/ — or wherever claude's own
CLAUDE_CONFIG_DIR puts that directory, since the plugin has to land where the
agent will actually read it. claude loads it whole as treewright@skills-dir the
next time it starts. Nothing else is edited: no settings file, no dotfile, no
.gitignore. A repository treewright does not manage costs nothing by being
covered: outside a treewright window, signal does nothing, quietly.

stdout is the directory, so the path can be piped — and is the answer to where
this put things, whatever the environment says. Run it again after upgrading
treewright: the files are treewright's own, so a second run updates the wiring
rather than leaving a second copy of it somewhere.

--local installs it into the main checkout of the repository you are standing in
instead — .claude/skills/treewright/ for claude — and is the one form that needs
a config. Set agent = "claude" in that config as well, so every new worktree
gets a copy; without it the plugin reaches the main checkout and no worktree at
all. "treewright doctor" checks for exactly that gap, and for a plugin left
behind by an older treewright.

--print writes nothing and prints the files, for reading the hooks before
they run.`,
			flags: []flagDoc{
				{"--local", "install it for this repository alone, not every one"},
				{"--print", "print the plugin's files instead of installing them"},
			},
			run: cmdAgentInit,
		},
		{
			name:    "refresh",
			args:    argRepo,
			summary: "bring every checkout and the tmux server up to date with this treewright",
			long: `The command to run after upgrading treewright. It reinstalls the
agent plugin in the main checkout and in every worktree, and reloads the tmux
key bindings into the running server, reporting what moved in each place.

The worktrees are the reason it exists. A worktree gets its copy of the plugin
once, when it is created, and nothing looked at it again — so a worktree made
before an upgrade ran its agent against the old hooks and the old skill for as
long as it lived. This is what replaces them.

It refreshes what is installed and installs nothing new. A repository with no
plugin in it is left alone, with "treewright agent-init" named; the tmux
bindings are reloaded only if the server already holds some, on the keys they
are already on, so keys moved with --resume-key stay where you put them.

It reloads the shell wrapper too, when the one in your shell came from an
older treewright, but only in the shell you run it from: every other shell
keeps the wrapper it loaded at start. It names the line that reloads one by
hand, which is the line in your startup file.

"treewright doctor" is what says whether any of this is needed.`,
			flags: []flagDoc{repoFlagDoc},
			run:   cmdRefresh,
		},
		{
			name:    "version",
			args:    "[--check]",
			summary: "print the version, and with --check say whether a newer one is out",
			long: `Prints the version this binary reports. A release build is stamped
with its tag; a build from source reports what the go command recorded, which is
a tag with "+dirty" on it, a pseudo-version, or "dev" for a tree the toolchain
knows no version for.

--check asks GitHub for the newest published release and says whether this is
it, naming the upgrade command for the way treewright was installed. It is the
only thing here that touches the network, it happens only when asked, and it is
skipped in silence when there is nothing to compare or nowhere to ask — an
offline laptop gets no complaint, and neither does a build with no version to
compare. The result goes to stderr, so the version on stdout stays the one line
it has always been.`,
			flags: []flagDoc{
				{"--check", "ask whether a newer treewright has been released"},
			},
			run: cmdVersion,
		},
		{
			name:    reviewsCommand,
			args:    "[segment|click|refresh [--if-due]] [-d <dir>] " + argRepoFlag,
			summary: "pick a pull request waiting on you and review it in its own window",
			plugin:  true,
			long: `A plugin: the GitHub pull requests waiting on your review, in the
repository you are standing in. Needs gh, the GitHub CLI, logged in. Nothing
here runs unless you place it or type it.

With no sub-command it lists them, newest first: requests for your review,
requests you have reviewed without approving, and your own open pull requests,
each with its age and what it is to you. Choosing one opens a review in a
scratch window of that pull request's own, review-<number> — opened the first
time, reached again after that, reopened on its conversation after a restart —
as "treewright scratch --reuse" would. What the agent is told is the
repository's review_prompt, with {number} filled in; the default is plain
words any agent can act on, and a repository whose agent has a command of its
own for reviewing sets it in its config.

The list is read from a cache that holds every repository you have pull
requests in, under ~/.cache/treewright/reviews/, and that is refreshed in the
background while something is reading it — never sooner than five minutes
after the last refresh started, however it went. While refreshes fail they
wait longer, doubling with each failure in a row up to an hour, and half an
hour from the first when GitHub says it is rate-limiting. Only this plugin's
own commands ever ask GitHub anything.

The parts tmux runs:

  segment   prints the status-line pill for the repository a pane is in: the
            numbers of the fresh requests waiting on you, each one clickable,
            and nothing at all while nothing is waiting. --style takes a tmux
            style for it (default reverse) and --label the word in front of
            the numbers (default PR). Put it in your own status-right:

            set -g status-right "#(treewright reviews segment -d '#{pane_current_path}')<yours>"

  click     opens the pull request a clicked number names. Bound to the
            status line's mouse key, keeping tmux's own binding for every other
            click:

            bind-key -T root MouseDown1Status if-shell -F '#{m:tw-pr-*,#{mouse_status_range}}' { run-shell -b 'treewright reviews click -d "#{pane_current_path}" "#{mouse_status_range}"' } { switch-client -t = }

  refresh   asks GitHub now and rewrites the cache, saying what failed if
            anything did — whatever the failures before it, since a person
            asking is not a retry. With --if-due it asks only when the
            background refresh is due, which is how the pill starts it.

"treewright tmux-init --reviews-key R" binds the list to prefix + R, in a popup,
and prints both of those lines for you to place.

--dir names the directory a pane is in, which is how tmux says which
repository it means; --repo names one by its config instead. Nothing is
printed to stdout but segment's pill.`,
			flags: []flagDoc{
				{"-d, --dir", "directory whose repository this is about (a pane's path, e.g. #{pane_current_path})"},
				{"--style", "segment: tmux style for the pill (default reverse)"},
				{"--label", "segment: what the pill says in front of the numbers (default PR)"},
				{"--if-due", "refresh: ask only when the background refresh is due"},
				repoFlagDoc,
			},
			run: cmdReviews,
		},
		{
			name:    cmdqCommand,
			args:    "[add|wait|status|drop|list|history] [<id>] [-- <command>]",
			summary: "commands an agent queued for you to run, and the list to run them from",
			plugin:  true,
			long: `A plugin: commands an agent needs you to run — a sudo, an interactive
login, anything that wants your password or your terminal — queued for you,
with a list to run them from. Nothing runs until you press Enter on it there,
and nothing announces itself.

With no sub-command it opens the list, newest first: who asked and when, why,
the command, and where it runs. Up and down pick an entry, and Enter runs it
under bash in its directory, with a terminal of its own, so sudo asks for its
password as it would at a prompt; the list comes back when it ends. A run that
fails stays on the list, and one that exits 0 moves to the history, which
keeps the last fifty. d dismisses an entry, h shows the history, and u there
puts one back. Hidden characters — escape sequences, carriage returns,
direction overrides — are shown as stand-ins and never sent to the terminal,
in the command and in everything around it.

The parts an agent runs:

  add       queues a command and prints its ID. The command goes after --,
            or on stdin as a quoted heredoc, so the shell running add
            expands nothing in it:

            treewright cmdq add --why "install the toolchain" <<'EOF'
            sudo installer -pkg ./toolchain.pkg -target /
            EOF

            --why is required. --from is who asked, the asking agent's name
            unless given; --cwd is where it runs, here unless given. A
            command that would change another agent's worktree is refused,
            as guard refuses one.

  wait      waits for an entry, for an hour unless --timeout says otherwise,
            prints how it went, and exits 0 when it ran and exited 0, 5 when
            a run failed after the wait began, 3 when it was dismissed or
            withdrawn, and 4 when the time ran out.

  status    how an entry stands, and the last twenty lines of its last run.
  drop      withdraws an entry that is no longer needed.
  list      what is waiting, printed rather than shown.
  history   what ran or was dismissed lately, printed.

There is one queue per machine, under ~/.local/state/treewright/cmdq/.
"treewright tmux-init --cmdq-key Q" binds the list to prefix + Q, in a popup,
and the cmdq feature, in a repository's features, tells each agent session
that the queue is there. Nothing is printed to stdout but add's ID, and what
list, history, status and wait report.`,
			flags: []flagDoc{
				{"--why", "add: what the command is for, in one line (required)"},
				{"--from", "add: who is asking (default: the asking agent's name)"},
				{"--cwd", "add: the directory it runs in (default: here)"},
				{"--timeout", "wait: seconds to wait (default 3600)"},
			},
			run: cmdCmdq,
		},
		{
			name:    "__complete",
			args:    "<slugs|targets|repos|shells|flags [command]>",
			summary: "list completion candidates",
			hidden:  true,
			run:     cmdComplete,
		},
	}
}

// lookup finds a command by its canonical name or any of its aliases.
func lookup(name string) *command {
	for _, c := range commands {
		if c.name == name {
			return c
		}
		if slices.Contains(c.aliases, name) {
			return c
		}
	}
	return nil
}

// suggest names the command a mistyped word most likely meant, or "" when
// nothing is close enough to be worth guessing at.
//
// Aliases are searched alongside canonical names but resolve to the canonical
// one, so a user who types "remov" is told about rm rather than about a name
// help does not list.
func suggest(name string) string {
	best, bestDist := "", 0
	for _, c := range commands {
		if c.hidden {
			continue
		}
		for _, candidate := range append([]string{c.name}, c.aliases...) {
			// A prefix of a command is nearly always that command — "wor" for
			// worktree — and beats any edit-distance reading of it.
			if len(name) >= 2 && strings.HasPrefix(candidate, name) {
				return c.name
			}
			// Otherwise a base of one edit plus one per three characters, so
			// short names are not matched by anything vaguely similar: "ls"
			// tolerates one typo, "resume" three.
			budget := 1 + len(candidate)/3
			if d := editDistance(name, candidate); d <= budget && (best == "" || d < bestDist) {
				best, bestDist = c.name, d
			}
		}
	}
	return best
}

// editDistance is the Levenshtein distance between two words: how many single
// character insertions, deletions or substitutions separate them.
//
// Only one row of the matrix is kept, since each cell depends solely on the row
// above and the cell to its left.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			curr[j] = min(prev[j]+1, min(curr[j-1]+1, prev[j-1]+cost))
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}

// unknownCommand reports a name that is not a command, pointing at the nearest
// one when there is a plausible candidate.
func unknownCommand(env *Env, name string) error {
	if did := suggest(name); did != "" {
		env.errorf("unknown command %q — did you mean %q?", name, did)
	} else {
		env.errorf("unknown command %q", name)
	}
	fmt.Fprintln(env.Stderr)
	writeOverview(env.Stderr, env.Argv0)
	return ErrUsage
}

// ---- dispatch --------------------------------------------------------------

// Run dispatches to a subcommand, returning an error rather than exiting so that
// main owns the exit code and tests can call it directly.
func Run(env Env) error {
	env.defaults()

	if len(env.Args) == 0 {
		// Invoked with nothing to do: help belongs on stderr here, because this
		// is an error, and exit 2 says so.
		writeOverview(env.Stderr, env.Argv0)
		return ErrUsage
	}

	name, rest := env.Args[0], env.Args[1:]

	switch name {
	case "-h", "--help", "help":
		// Asked for deliberately, so it is the answer: stdout, exit 0.
		if len(rest) > 0 {
			target := lookup(rest[0])
			if target == nil || target.hidden {
				return unknownCommand(&env, rest[0])
			}
			writeCommandHelp(env.Stdout, env.Argv0, target)
			return nil
		}
		writeOverview(env.Stdout, env.Argv0)
		return nil
	case "-v", "--version":
		// The flag spellings stay here, where every program's do; the word is a
		// command in the table like any other, because it grew a flag of its own
		// and a flag needs somewhere to be documented, parsed and completed.
		return cmdVersion(&env, nil)
	}

	cmd := lookup(name)
	if cmd == nil {
		return unknownCommand(&env, name)
	}

	// -h on a subcommand is a request for its help, not a flag it must accept.
	for _, a := range rest {
		if a == "-h" || a == "--help" {
			writeCommandHelp(env.Stdout, env.Argv0, cmd)
			return nil
		}
	}

	err := cmd.run(&env, rest)
	var ue *usageError
	if errors.As(err, &ue) {
		// A wrong invocation is worth showing the right one for.
		env.errorf("%s", ue.message)
		fmt.Fprintln(env.Stderr)
		if target := lookup(ue.command); target != nil {
			writeCommandHelp(env.Stderr, env.Argv0, target)
		} else {
			writeOverview(env.Stderr, env.Argv0)
		}
		return ErrUsage
	}
	return err
}

// ---- help ------------------------------------------------------------------

const tagline = "treewright - give every piece of work its own git worktree, tmux window, and agent session"

// The usage lines print argv0 — the name the user actually typed, "treewright"
// or its installed shorthand "tw" — so that help never scolds a user with a
// longer name than the one they are using. The same goes for every runtime hint
// that says a command to type ("attach with: tw attach proj"). What keeps the
// canonical name is help prose and anything destined for a file — tmux.conf
// lines, shell startup evals — which programs read and shell functions never
// reach.
func writeOverview(w io.Writer, argv0 string) {
	fmt.Fprintf(w, "%s\n\nusage: %s <command> [arguments]\n\ncommands:\n", tagline, argv0)

	// Measured from the same string that is printed. Sizing the column from
	// `name + " " + args` while printing the trimmed form let a command with no
	// arguments contribute a trailing space to the width — a phantom column that
	// indented every summary in the list by one, for a character none of them
	// carried.
	//
	// One width across both lists, core and plugins, so the summaries make one
	// column down the whole overview rather than stepping in at the heading.
	width := 0
	for _, c := range commands {
		if c.hidden {
			continue
		}
		width = max(width, len(usageSpec(c)))
	}
	list := func(plugins bool) {
		for _, c := range commands {
			if c.hidden || c.plugin != plugins {
				continue
			}
			fmt.Fprintf(w, "  %-*s  %s\n", width, usageSpec(c), c.summary)
		}
	}
	list(false)
	fmt.Fprintf(w, "\nplugins, each switched on by placing it or typing it:\n")
	list(true)

	fmt.Fprintf(w, "\nrun \"%s help <command>\" for detail on one command,\n", argv0)
	fmt.Fprintf(w, "or \"%s setup\" inside a repository to register it.\n", argv0)
	fmt.Fprintf(w, "\nconfig: %s/<name>.toml\n", config.Dir())
}

// usageSpec is how a command is spelled in a usage line: its name and its
// argument specification, with the space between them gone for a command that
// takes no arguments. Named once because the command list measures a column of
// these and then prints them, and those two have to be the same string.
func usageSpec(c *command) string { return strings.TrimSpace(c.name + " " + c.args) }

func writeCommandHelp(w io.Writer, argv0 string, c *command) {
	fmt.Fprintf(w, "usage: %s %s\n", argv0, usageSpec(c))
	fmt.Fprintf(w, "\n%s\n", c.summary)
	if c.long != "" {
		fmt.Fprintf(w, "\n%s\n", c.long)
	}
	if len(c.flags) > 0 {
		width := 0
		for _, f := range c.flags {
			if len(f.names) > width {
				width = len(f.names)
			}
		}
		fmt.Fprint(w, "\nflags:\n")
		for _, f := range c.flags {
			fmt.Fprintf(w, "  %-*s  %s\n", width, f.names, f.desc)
		}
	}
}
