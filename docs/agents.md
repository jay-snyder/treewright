# Agents

What treewright knows about coding agents, which is deliberately little: an
agent-neutral protocol for reporting state, a module per agent supplying the
wiring, and a way to hand one its first instruction. Part of the design notes —
[`design-notes.md`](design-notes.md) has the rest, and [`tmux.md`](tmux.md)
covers the windows agents run in.

---

## Agent state

treewright's whole point is several agents running in parallel, and the question
the ls table could not answer from git alone is *which one needs me?* An agent
blocked on a permission prompt looks exactly like one deep in a refactor: a
window name in a status line. `signal` closes that gap, and it is one half of a
deliberate split: treewright provides the agent-neutral protocol, and each
agent's own hook configuration provides the wiring that calls it. Nothing in
treewright knows any agent's name.

**The vocabulary is closed, and chosen from the human's chair**: `working`
(leave it alone), `waiting` (blocked on you), `done` (a result to look at), and
`clear` (no agent state). Free-form states lose the way free-form branch
prefixes would: every consumer — the AGENT column, its colors, the name marker —
needs to know what a state *means*, and a vocabulary nobody shares is a column
nobody can read.

**State lives on the window, not on disk.** A treewright window runs the agent
as the window's own command, so the agent dying *is* the window closing *is*
the option evaporating: no marker file to garbage-collect, no stale "working"
from an agent that crashed days ago. Which *conversation* an agent in the base
checkout is having is the one fact kept on disk, and the difference is the
point of it: a state is worth nothing once its agent is gone, while the
conversation is exactly what a restart must not take — see "A scratch session
outlives its window" in [`design-notes.md`](design-notes.md). The post_create
marker went the other way — a file beside the log — because a failed install
outlives any window; an agent's state never outlives its window, except in one
case treewright itself creates: a failed command's window is deliberately held
open so its output stays readable, and there the hold-open wrapper clears the
state and the name marker itself, best-effort, straight through tmux.

**The state goes on the window the agent is running in.** `signal` asks its own
pane first, through `$TMUX_PANE`, and uses that window when treewright opened it
for the repository the hook resolved; anywhere else it falls back to the window
belonging to the checkout it is standing in, which is how it found its window
before. The directory used to be the whole answer, and was always slightly
wrong: the base window's shell, walked into a worktree by `tw cd` and running an
agent there, stamped the worktree's window with that agent's state. Scratch
windows made it the common case, a scratch agent standing in the base checkout
exactly where the base window's does, so that asked by directory its `waiting`
put the `!` on the base window. The fallback keeps a window the user opened by
hand on a worktree getting the state it always got — and keeping its name.

**`signal` never makes noise.** It exits 0 and prints nothing everywhere except
being invoked wrong: outside tmux, outside a registered repository, in a
checkout with no window — silence, not a warning. The hooks that run it fire in
*every* session the agent has — plain terminals, ssh, repositories treewright
has never heard of — and each of those is out of scope, not broken. This is the
one command deliberately outside the "a background failure needs somewhere to be
reported" rule, and the reason is that a no-op signal is not a failure; a hook
that warns is an integration that nags, and those get ripped out.

**`waiting` — only waiting — marks the window's name** (`!eng-2318`), because it
is the one state that needs to reach you across the room, and a name shows in
any status line with nothing added to tmux.conf. The alternatives lose
concretely: setting `window-status-format` overwrites a format that is the
user's own — the same reasoning that keeps `set-titles` in the tmux-init snippet
rather than in the binary — and ringing the pane's bell requires being the pane.
The marker is display, not identity: `Windows` strips it as it parses, so every
message, table cell, and JSON field carries the name underneath, and only
windows treewright opened (stamped ones) are ever decorated — a window the user
opened by hand on a worktree's directory keeps its name however loudly its agent
waits. A custom status line can render `#{@treewright_agent_state}` directly,
like the other `@treewright_` options.

**Nothing clears a state on focus.** Switching to a waiting window is arrival,
not help; the agent's own next transition is the truth, and the protocol stays a
one-way street — agents write, treewright displays.

**A hold makes `done` read `waiting`, and changes nothing else.** An agent that
ends its turn having queued a command for its person is blocked on them, and its
Stop hook says `done` because a hook cannot know better. So the agent's own
`treewright cmdq add` holds the window it runs in, as `yield` marks it, by
setting `@treewright_agent_hold` to a line for a person. While it stands,
`signal done` shows `waiting`, and the `!` with it. Two things that used to be
one are kept apart for this:
- the verb the agent last sent, recorded in `@treewright_agent_signaled`, which
  is bookkeeping;
- the state the window shows, in `@treewright_agent_state`, which is the verb
  unchanged except for that one translation.

Every reader of state reads the second, so a status line, the AGENT column,
`ls --json` and the `!` agree.

Under a hold:
- `working` and the agent's own `waiting` show as themselves.
- `done` shows `waiting`.
- `clear` lifts the hold, since nobody is left in the window to be waiting.
- The held-open wrapper clears the hold and the recorded verb with the rest.

The plugin lifts the hold when nothing the window queued is still on the list.
After that the window shows the recorded verb again, so an agent that signaled
its own `waiting` in the meantime keeps it. The shown state is worked out by one
tmux command from what is on the server, run by whichever writer last changed
the verb or the hold, so two writers racing cannot leave an older answer on top.
See "The asking agent's window shows it waiting" in [`plugins.md`](plugins.md)
for the decisions and the alternatives they beat.

This stays a one-way street. Core never looks in the plugin's queue: `signal`
reads only the window's own options. The hold is a statement the agent made, by
running a command from its own pane. Lifting it puts back exactly what the agent
last said, so treewright still never invents a verb.

**The AGENT column appears only when some window carries a state**, the same
rule as the current-worktree marker column and for a stronger reason: for the
user whose `command` is `nvim`, the whole feature is invisible, which is the
agent-agnosticism promise kept in the table itself. `--json` always carries
`agent_state`, empty when nothing has signaled — a consumer's schema should not
depend on whether anyone happens to be signaling today.

**Two option names are reserved, not designed**, so nothing else squats on
them while the states prove whether they are enough:
`@treewright_agent_message` for a short "why" (the permission being asked for,
from a hook's stdin payload), and `@treewright_agent_since` for when the state
was set ("waiting for 25m" in `ls`). The hold did not take the first, though it
is also a "why". The two reasons last different lengths of time:
- the agent's own reason lasts exactly as long as its own `waiting`, and its
  next verb takes it off;
- a hold's reason lasts across verbs, until the queue says otherwise.

With both writing one option, each would erase the other's. So the hold has a
name of its own, and the agent's reason keeps the reserved one.

### Yielding a window

The base window closes another window only once that window's agent has said
nothing in it would be lost. The reason is the one `warnIfAgentWorking` gives
for warning: the agent is the window's command, so closing the window stops it,
and whether that loses anything is a fact only the agent has. The state does not
answer it — `done` says a turn ended, not that nothing is half finished — so the
agent is asked. The maintainer's rule, when it was decided: if the window cannot
confirm either way, it cannot be closed.

**treewright cannot read the answer to a question.** A reply to a message goes
to the agent that asked, never to the binary, and `send` has no reply channel at
all. So the answer is something the binary can check: `tw yield`, run by the
agent in its own window, sets `@treewright_yielded` on the window found from its
pane. It can only ever mark the window it runs in, so no agent can answer for
another, and how the question travelled does not matter. `ls --json` reports it
as `window_yielded`, which is how an asker with no reply channel reads it.

**It is current only until the agent works again.** `signal working` takes it
back, and that is every `UserPromptSubmit`: an agent handed a new prompt has
taken on something since it said it was done. The question itself arrives as a
prompt, so it clears any older mark, and the mark on a window is always the
answer to the latest question. `signal clear` takes it back too, the agent
having left, and the held-open wrapper clears it with the state — a dead agent's
output is exactly what nobody has answered for.

**No answer means no close.** A window held open on a dead agent's output, a
window running only a shell, and an agent stuck `waiting` on a person all carry
no mark, so all are refused from the base window. They are left for a person,
who closes them from outside treewright's windows, where the rule does not
reach. There is no `--force`, for the reason `warnIfAgentWorking` gives.

**`rm`'s and `prune`'s y/N is the exception, and it is not one.** A person at the
terminal answering "close its window?" is the confirmation the mark stands in
for; the mark exists for an agent asking on its own behalf, which never has a
tty.

**Asking comes before removing.** After `rm`, the agent in that window stands in
a directory that no longer exists. `tw yield` itself does not care — it reads
the pane and the registry, never the working directory — but an agent's own
tool calls may, so the guide teaches asking first: ask, read `window_yielded`,
then remove and close. The route the question takes is the one every message
takes — the agent's own messaging to the name on its window where it has one,
`send` where it does not, as "Agents reaching each other" below sets out — and
the refusal spells it in one place, `askToYield` in `close.go`.

**Why `yield`.** `release` was the first name, and lost because it already means
two things in a tool that drives git: a software release, and treewright's own
release check in `version --check`. `yield` is what a process does when it gives
up what it holds of its own accord, which is what the agent is doing with its
window.

## Agent modules

`signal` is half of a deliberate split: treewright's core provides agent-neutral
protocols, and everything that is a fact about a *particular* agent — what
launches it, what resumes it, which gitignored files hold its per-project
state, how its hooks are wired to `signal` — lives in `internal/agentinit`, one
module per agent. Supporting another agent is a folder and a file beside
`claude.go`, not edits across the tree. The modules are the third instance of a
pattern the repo already had twice: like the shell shims and the tmux snippet,
the wiring is emitted by the binary (`agent-init claude`), so it can never drift
from the `signal` vocabulary it targets.

### Which of the agent's hooks a module wires

Six, for claude. Four are the agent-state protocol above — `UserPromptSubmit`,
`Notification`, `Stop` and `SessionEnd` each report the matching `signal` state.
`PreToolUse` runs the other way and is the subject of "Enforcing the handoff"
below. The sixth is `SessionStart`, and it runs `treewright session-start`: the
one verb behind every optional behavior a config switched on (see "Optional
behaviors" in `docs/design-notes.md`).

**`SessionStart` still carries no agent state, and that part has not changed.** A
fresh window sits at the agent's prompt because a human just made it, so
signalling `waiting` there would make every `new` open a window already demanding
attention. What is new is that the event carries a *different* verb — one that
asks whether this repository wanted anything done before its agent starts
reading.

**It is also where a session's conversation is recorded.** The hook's payload
carries the `session_id` of the conversation beginning, and for the base window
and each scratch window `session-start` writes it down, so `resume` and
`restore` can reopen that conversation rather than whichever ran last in the
base checkout. Nothing about it is optional or printed, and it needed no new
hook: every copy of the plugin already runs `session-start` here. See "A scratch
session outlives its window" in [`design-notes.md`](design-notes.md).

**`SessionEnd` reads its payload too.** `signal clear` is what it runs, and a
scratch session whose agent a person quit is over, so its record goes. The
payload's `reason` is what says a person quit — `prompt_input_exit` for claude,
the module's `QuitReason` — and nothing else ends a record, because claude ends
a killed session with `other` and a reboot kills every one.

**A verb rather than a feature per hook**, because the plugin copy is a snapshot.
It is installed once, carried into worktrees, and rewritten only by `agent-init`
or `refresh`. A hook per feature would mean every feature shipped after the copy
was made is a hook that copy does not have: enabled in the config, silent in
practice, with nothing to say so. One verb makes the line a constant, so a
feature added two releases from now runs in wiring installed today — and for the
same reason the *toggle* is not in the JSON either. The plugin's default
placement is user-level, one copy for every repository, so `features` is read
when the hook fires rather than baked in at install time.

**The matcher is `startup|resume|clear`, and the omissions are load-bearing.**
Claude Code fires `SessionStart` with source `startup`, `resume`, `clear`,
`compact` or `fork`. The first three are a session beginning. `compact` and
`fork` fire in the *middle* of one — so a feature that moves a checkout would
move it underneath an agent already using it, which is precisely the case the
moment was chosen to avoid. Widening this matcher reads like widening coverage
and is the safety going away; `TestTheSessionStartHookSkipsMidSessionSources`
says so in a form that fails rather than in a comment that can be skimmed.

**A `SessionStart` hook's plain stdout is added to the session as context**,
which is why `session-start` prints its answer to stdout and needs no JSON
envelope of its own. Core stays agent-agnostic: it writes plain text, and the
agent decides what to do with it.

### The wiring is a plugin, not a paste

For a long time `agent-init` printed a JSON hooks fragment and named a settings
file to paste it into. That is strictly worse than what its two siblings do
without trying. `eval "$(treewright shell-init zsh)"` re-runs at every shell
start and `run-shell` re-reads at every tmux start, so what the user's file
holds is a *reference*: treewright upgrades itself and both integrations follow.
JSON has no `eval`, so the hooks could only ever be a **snapshot** — a frozen
copy of treewright's wiring, in a file treewright would never read again. Add a
fifth signal state or rename a verb and every installed user is silently wired
to the old vocabulary, with `doctor` reporting only that *some* hooks exist.
The reason given for not applying it — a JSON merge would reorder a file the
user owns — was a true statement about the *write*, and not the actual cost.

Claude Code loads any folder under a skills directory that contains a
`.claude-plugin/plugin.json` manifest as a plugin named `<name>@skills-dir`, on
the next session, with no marketplace and no install step. The target path is
one treewright had already claimed for the skill, so the manifest turns a
directory treewright was already writing into a place the hooks can live too:

```
.claude/skills/treewright/
├── SKILL.md                     the driving guide
├── .claude-plugin/plugin.json   the manifest that makes it a plugin
└── hooks/hooks.json             the wiring, in settings' own hooks format
```

`hooks/hooks.json` takes the `hooks` object from a settings file unchanged,
which is what let the fragment move across verbatim. Only `plugin.json` goes
inside `.claude-plugin/` — putting a component in there is the mistake Claude
Code's own documentation calls out, and it fails quietly, loading the plugin
without the part that was moved. A plugin shipping exactly one skill puts its
`SKILL.md` at the root rather than under `skills/`, which is why the path
treewright already used did not have to move.

**`agent-init` writes; its siblings print, and that is not an inconsistency.**
`shell-init` and `tmux-init` print because their output belongs in a file the
user owns and has edited fifty times — and so did the hooks, which is what made
applying them mean a merge. The plugin has no such problem: nothing else lives
in `.claude/skills/treewright/`, treewright named it, and treewright is the only
thing that will ever write there. The half-measure it replaces was already a
write in all but name, since `--skill` printed a `mkdir -p … && treewright … >
…` one-liner for the user to paste back; with three files that recipe stops
being reviewable and starts being a way to install a plugin with one file
missing. Writing is also what makes a second run mean something: a paste can
only be layered on, where rewriting the files treewright wrote makes
`agent-init` after an upgrade an *update*. Unchanged files are left alone and
changed ones are named, so the run says what the upgrade moved.

`--print` keeps the read-before-you-run path that made tmux-init print by
default — these are hooks that will run on every transition of an agent. It
prints each file under the path that placement would write it to, so reading the
files is also reading where they land.

**Three consequences of the plugin, none of them free.** The skill is
namespaced: `/treewright:treewright`, where the same file without the manifest
beside it was `/treewright`. That is only the typed spelling, since what makes
Claude reach for the skill by itself is the description, and naming the skill
something that reads better under the namespace would make the model-facing
name and the tool's name disagree. A project-scope plugin sits behind the
workspace trust dialog, and it does **not** walk up to the repository root: it
loads from the `.claude/skills/` of the directory Claude is started in. For
treewright that is precisely the semantics wanted — every worktree is its own
root, and the carry is what puts the plugin in each one — but it means the
plugin reaches a worktree only because it was copied there, never because the
main checkout has one. And hooks do not hot-reload, so a session already open
keeps whatever it loaded at start until `/reload-plugins`.

**The plugin's files are checked in, and each is embedded by name.** They live
under `internal/agentinit/plugins/claude/`, so the plugin a contributor reads is
the plugin that gets written: `claude plugin validate` can be pointed straight
at the checkout, and the JSON is JSON an editor will format and lint. Dot
directories survive into a module zip, so `go install` gets the same tree.

The first version embedded the folder — `//go:embed all:plugins/claude`, walked
at startup — on the appealing logic that the directory *is* the plugin and a
file added to it should simply work. That is the wrong trade for what a plugin
directory can hold. Claude Code loads `bin/` as executables on the Bash tool's
PATH and `.mcp.json` as servers to start, so a file appearing in that folder is
not new documentation, it is new code running on the machine of everyone who
installs it, carried into every worktree besides. "A file was added" is the
easiest thing to miss in a diff, and a name beginning with a dot is easier
still; a stray editor artifact would ride along the same way, quietly. So each
file reaches the binary through a `//go:embed` that names it, and a file ships
because somebody wrote its name in Go. (Naming the file also sidesteps the `all:`
prefix entirely: the rule that skips paths beginning with a dot is a rule about
walking a directory, which these deliberately do not do.)

The directory is held to the list from the other side too.
`TestThePluginShipsOnlyWhatItDeclares` walks the real folder — not an embedded
copy, which by construction could not see the file it is looking for — and fails
on anything checked in that no module names. A file that ships nothing while
sitting in the plugin's own directory is its own kind of surprise: the same
failure catches the accident and the contributor who added `hooks/extra.json`
and is wondering why it has no effect.

**Each module owns its whole skill, guide included.** An earlier shape kept the
driving guide as one agent-neutral document that every module wrapped in its own
frontmatter, on the reasoning that the CLI is the same whoever runs it. It is —
but the document is not the CLI. It assumes a reader that loads instructions
from a description, is told which of its own transitions the hooks cover, and is
asked to leave `signal` to them; an agent whose skills are prompt files with no
frontmatter, or whose state reporting works some other way, needs those
paragraphs written differently rather than inherited. So the copies are held
honest by a test instead of by a shared file: `TestThePluginTeachesTheCLIThatExists`
reads every module's plugin and checks that every `treewright <command>` it
names is in the command table and every JSON field it explains is a tag of the
`ls` schema, so a rename that forgets one module's skill fails the build. The
guide's commands spell `treewright`, never `tw`, and here the Argv0 rule bites
hardest: the reader is an agent running commands in a non-interactive shell,
where the `tw` function from a startup file may simply not exist.

**A rule an agent can read and still walk past is not written yet.** Two of the
guide's paragraphs exist because that is what happened, in this repository, to
an agent that had read the section covering the case. Teardown's rule — the
printed `tmux kill-window` line is a question to put to the person, not homework
to hand back — carried an exception for the window the agent was running in, on
the reasoning that closing it ends the session mid-answer. But an agent asked to
tear down the worktree it is standing in meets that window *every* time, so the
exception fired in the only case the rule was written for, and the line went
back as homework. The maintainer's answer is that closing your own window is the
last step of a cleanup rather than an alternative to finishing it: the question
covers it like any other, and what the session ending buys is an ordering —
honour the yes after the final message, not instead of it.

That answer had to be hardened once more, because agents kept finding new
conditions to weigh where the guide had named none: the answer looked obvious,
or the caveats read like prerequisites, or `--yes` had been reflexively added
to `rm` — whose only meaning is answering the window question for the person —
so the binary closed the window and the question never existed to be asked. The
rule is now stated as unconditional: every removal that leaves a window ends in
the question, `rm` is driven without `--yes`, and the one removal with nothing
to ask about is one where treewright itself named no window. Any condition an
agent may weigh before asking eventually becomes the reason it does not ask.

The handoff rule fails differently, and shows what a stated principle is worth
on its own. "The work belongs to the agent in that window" was read and then
ignored twice in one conversation, because a value gives an agent nothing to
notice itself doing. The guide names the symptom — a command naming a worktree
path you just created — and the recovery, which is the part that could not be
guessed: `resume --prompt` looks like the repair and is not, since a window
already open is switched to with the prompt warned as undelivered, so the
worktree has to be removed and remade. That recovery is cheap exactly while the
worktree is clean and unpushed, and the `rm` guards refuse it precisely when it
would stop being cheap — the guide can recommend it without a caveat about
losing work, because the CLI already holds that line.

That paragraph was revised five times and the rule still failed, which is what
the next section is about.

### Enforcing the handoff

**Prose that has been rewritten five times and still leaks is not a wording
problem.** The handoff rule — hand a worktree's work to the agent in its window,
do not carry it out from the window you are in — went through five revisions and
failed again in the same turn an agent read it. The failure was never ignorance.
It was rationalization, and three properties of the text made it available:

- **The escape hatch was cover.** "Without `--prompt` the window opens on an
  agent waiting to be told what to do, which is a legitimate thing to want" was
  written to describe a real case — a worktree readied for a person. An agent
  that had already decided to do the work itself classified into it and moved
  on. A named alternative is a named permission; it now survives only as
  something said out loud, never as what a command falls into by omission.
- **The tell named two tools.** "An Edit or a Write beneath it is the handoff
  not having happened" is checkable, which was the point — but the agent used
  neither. It ran `git -C <worktree> commit` and `cd <worktree> && gh pr create`
  from the window it was already in, and its self-check passed honestly. The
  tell is now any command naming that path, with `git -C`, `cd` and `gh` spelled
  out, and stated as a tripwire rather than a principle: principles get weighed.
- **Finished work was not ruled on.** Every example was work in progress. The
  case that arose was work already complete, with only a commit and a pull
  request left, and nothing said which way that goes — so the agent decided.
  **Publishing is not an exception**: a worktree is created with a prompt, full
  stop, and where the instructions depend on session context a fresh agent
  cannot have — a commit body arguing a design decision, a description
  recounting an audit — the caller writes a file and passes `--prompt-file`.
  There is deliberately no judgment left in it.

**And the prose stopped being the only line of defence.** The plugin's
`PreToolUse` hook runs `treewright guard`, which refuses a tool call that
mutates a worktree other than the one the calling agent is standing in. A hook
fires whether or not the agent has talked itself into something, which is the
property no revision of the text could have.

**It is a subcommand rather than a shell script**, and that is the same call
`signal` made. treewright already knows every worktree path, which configs are
registered, and where the caller is standing; a shell reimplementation globbing
sibling directories would drift from `git worktree list` the first time somebody
moved a checkout, and it would have to be right about path containment, which
is where a string-prefix comparison quietly says `<main>-eng-12` is inside
`<main>-eng-1`.

**What it refuses, and what it must not.** A write into another worktree: an
edit under its path, a `git -C <path>` that is not a read, a `cd <path>`
followed by anything that changes it, a redirect into it. Reads are always
allowed — reviewing another agent's work is the ordinary way to check on it, and
a guard that made review expensive would be worked around rather than obeyed —
and so is everything treewright's own commands do, `rm`, `close`, `resume` and
`send` being both full of worktree paths and the way out the refusal names.

The read/write split is a closed list of read-only programs and git subcommands,
with everything absent from it treated as a write. That is conservative in one
direction on purpose: nothing is consulted until a command has already been
found reaching into somebody else's worktree, where the question is not "is this
safe" but "is this a review". The list deliberately omits the commands that read
in one form and write in another — `git branch` lists branches and also deletes
them — because splitting those on their flags would put a second, subtler parser
in the guard for a question `ls --json` already answers without touching the
worktree at all.

**It is silent and permissive out of scope, and for a sharper reason than
`signal` has.** Outside tmux, outside a registered repository, outside git, in a
repository with no worktrees, on a payload it cannot parse, on a tool it does
not know, or invoked with arguments it does not understand — exit 0, print
nothing, allow. `signal` is quiet out of scope because a hook that nags gets
ripped out; this one can *block*, and a refusal fired where treewright has no
business is not a nag but work somebody has to argue their agent past.

**Being invoked wrong is one of those out-of-scope cases**, which is the one
place `guard` steps outside the "Adding a subcommand" checklist. A PreToolUse
hook blocks on exit 2 and on nothing else, and `ErrUsage` is also exit 2 — so a
`guard` that returned a usage error would refuse every tool call in the session
and hand back its own help text as the reason. Every other non-zero exit is a
note in the transcript with the call allowed through, so the fail-open direction
is the default one.

**The refusal is the point of the hook, not a side effect of it.** A refusal
that only refuses teaches an agent to look for a spelling that gets past it;
one that names the fix ends the turn the way it should have gone. So it names
the worktree, what was refused, and the two routes to the agent standing there
— a brief through `resume --prompt-file`, and one line by the agent's own
messaging or by `send`, as "Agents reaching each other" below decides — through
the same message writers as everything else, because
the agent reads it now and the maintainer reads it in the transcript later.

**The window is deliberately not part of the test.** The guard asks where the
work lives, not whether anyone is currently home: a worktree whose window has
been closed is exactly the state an agent could manufacture to get past a
window-shaped rule, and `resume --prompt` is the way back into one either way.

**Reaching into another repository is not what the guard is about.** It refuses
tool calls that would mutate another *worktree* — an `Edit` under its path, a
`git -C` against it — and treewright's own commands are never refused, so
`tw new --repo other`, `tw send --repo other` and the rest pass exactly as their
same-repository spellings do. That is the distinction the rule has always drawn:
doing another agent's work yourself is what is refused, and handing work to an
agent is what treewright is for. Across repositories that is the only route
there is, since the other repository's worktrees are not even listed here.

**It also refuses a raw tmux kill, and that is the one judgement it makes that
is not about paths.** `tmux kill-window`, `kill-pane`, `kill-session`,
`kill-server`, the two `respawn-` verbs and `unlink-window` — by alias, by the
unambiguous prefix tmux accepts, and after a `;` that starts a second tmux
command — are refused from any of treewright's windows, the base window's
included, when they would reach the server that window is on. `close` decides
which windows an agent may close, and a raw kill decides nothing: the incident
that made `close` strict began with an agent asking tmux which window it was in
and being told about another, and a raw kill is the same mistake with the check
taken out. The refusal names the bare `tw close`, which closes the agent's own
window and nothing else.

The server is resolved as tmux resolves it — `-S` outright, `-L` under the
socket directory, neither meaning `$TMUX`'s — so a line naming some other server
passes. That is a scratch server, which is where CLAUDE.md sends every
experiment, and its own demo ends in `tmux -L twscratch kill-server`. Scope is
the pane, as everywhere else in the guard: outside a window treewright opened
there is nothing of treewright's for the line to close by mistake, and a Bash
call with no kill verb in it never costs a tmux round trip to find that out.

### Procedure belongs in the binary, not in the guide

An audit put roughly a hundred of the guide's two hundred and forty lines in one
category: *procedure*. Ordered command sequences with a distinct silent failure
at each step, written out as prose for an agent to follow. Two of them lost work
when it did not.

Prose is the wrong container for that, and the two rules above say why in the
strongest terms available — those paragraphs exist because an agent read the
section covering its case and did the other thing anyway. A sequence an agent can
deviate from is a sequence an agent will deviate from, however carefully it is
worded, and the fix is not better wording. Four sections became commands:

- **The long brief** — a file in `/tmp` and a sentence pointing at it — is
  `--prompt-file`. Twenty-five lines of where to put the file and what to say
  about it were a path decision and a template, both of which a binary can hold.
- **Moving work out of the base checkout** is `treewright move`. Six commands in
  a strict order, where the order was the safety and `git clean -fd` was the
  improvisation to expect.
- **Reaching an agent in an open window** is `treewright send`. Four mechanical
  rules the prose could only ask for, in the one place the whole guide stepped
  outside the binary and taught raw `tmux`.
- **Which window is your own, and which ends its session**, is two fields in
  `ls --json` rather than a `tmux display-message` and some arithmetic.

**And one rule was deleted rather than moved.** The guide told an agent to read
the base row's `unpushed` before `new` and push first — which `warnIfBaseIsAhead`
had been doing all along and better, comparing the base branch against origin's
rather than against the checkout's working state, and offering the cherry-pick. A
rule asking an agent to do by hand what the tool already does on its own is worse
than no rule: it is one more thing to get right for no gain, and it goes stale
silently the day the tool's own version improves.

What stays in the guide is the judgment each of those was carrying.

For the brief, **when the file is deleted**. Placement no longer needs teaching,
there being nothing to construct — but treewright neither copies the file nor
removes it, and a temporary directory swept eventually is not cleanup. The two
alternatives the old prose warned against are worth recording here, since they
are what agents actually chose: a `BRIEF.md` in the worktree just created arrives
as an untracked file in the diff a maintainer reviews, and `.git/treewright/` —
the tidy-looking one, picked by two different agents — stays out of `git status`,
which is exactly why nothing would ever remove it and nobody would ever see it
again.

For the move, **that it is not to be done by hand**, and the shape of why: until
the work is somewhere else the main checkout is the only copy of it. The `git
stash` warning stays too, that being the shortcut a reader proposes next.

For reaching an open window, **whose session it is**. `send` refuses what the
prose could not — the caller's own window, and one held open after its agent died
— so what is left is that `waiting` is the state this exists for, that a window is
somebody else's session and takes instructions rather than keystrokes driving
their UI, and that a window a person is typing in is one to leave alone. See
"Typing at the window" in [`tmux.md`](tmux.md).

`send` also gives the botched handoff above a second way out, and the guide says
so rather than leaving two paragraphs to disagree: the idle agent `new` left in a
window can be typed at, so "the worktree has to be removed and remade" is the
recommendation while the worktree is empty rather than the only route. Reaching
the agent in place is what still works once the worktree holds something `rm`
would rightly refuse to throw away.

**The manifest's version is not treewright's.** A skills-directory plugin is
discovered in place rather than copied into a cache, so nothing compares
versions to decide whether to reload — the files on disk *are* the plugin.
Stamping the running binary's version into the manifest would rewrite it on
every release to report a change the wiring did not make. What actually catches
a stale install is `doctor`, which compares the installed files with the ones
`agent-init` would write today: a byte comparison, with no false positives, and
the check the pasted fragment made impossible.

### The copy in a worktree, and why it needed a command of its own

The plugin is treewright's to rewrite, and for a long time only one of its copies
was actually rewritten. `agent-init --local` writes to the main checkout — run
from inside a worktree it resolves the config and writes to the main checkout
too, not to where you are standing — and the copy in a worktree is made once, by
the carry, at `new` time. Nothing looked at it again: `doctor` inspected the main
checkout and the user-level directory and enumerated no worktrees at all.

So a worktree created the day before an upgrade ran its agent against the old
hooks and the old skill for as long as the worktree lived, no command fixed it,
and the report said `ok`. That is the frozen snapshot this whole design exists to
abolish — "a copy of treewright's wiring in a file treewright would never read
again" — reintroduced one directory below the file that abolished it. Rename a
signal verb and every pre-upgrade worktree errors on every agent transition,
invisibly.

Two things close it. `doctor` walks the repository's worktrees and byte-compares
each carried copy the way it already did for the main checkout, reporting at most
two findings — the copies that are out of date, and the worktrees that never got
one — each carrying its worktrees as a list rather than a finding apiece. And
`refresh` rewrites every copy at once, which is the command those findings name.
A missing copy is only worth reporting where the config carries the plugin: a
worktree with nothing in it and no carry configured is the "reaches no worktree"
finding already said once about the repository, and saying it again per worktree
would turn one misconfiguration into a column of them.

The carry itself stays a one-time copy, deliberately. Making `new` the moment the
plugin is checked would put a byte comparison of every plugin file in the path of
the command whose whole job is to be fast, to catch a staleness that only arises
between releases. The check belongs where the question is asked — see "Upgrading
treewright itself" in [`design-notes.md`](design-notes.md).

### Where the wiring goes, and the trap between the placements

Machine-wide is the default, and it is the agent's own
`~/.claude/skills/treewright/` — or wherever `$CLAUDE_CONFIG_DIR` puts that
directory, which is the subject of the last part of this section: one install,
covering every checkout the agent is ever started in, worktrees included. `--local` puts it in the main checkout's
`.claude/skills/treewright/` instead, for a machine where treewright's wiring
should touch one repository and no other.

Per-repo was the default for a while, on the argument that treewright is a tool
you use in *some* repositories and the wiring should follow that rather than
assert itself in every checkout on the machine. That argument turned out to
describe the config registry rather than the wiring. A repository treewright does
not manage has no treewright window in it, so `signal` there does nothing and
says nothing, `guard` finds no worktree to protect, and the skill describes a
tool the agent is not being asked to drive — the whole install costs one
directory nobody looks at. Machine-wide asserts nothing; it just answers the
question before it is asked.

What per-repo costs is the other side of the ledger, and it recurs. That
directory is uncommitted — treewright invented the path, so nothing ignores it
and nothing tracks it until somebody says which — so **every worktree treewright
creates starts without it**, and wiring placed there reaches the base checkout's
window and no worktree at all unless something carries it. Project-scope plugins
loading from the start directory rather than the repository root make that exact,
not approximate. The half-configured state looks finished, which is why `doctor`
checks for it and why `agent = "claude"` exists to close it — but it is a second
step, and the person who needs it is by definition the person who has not read
this far. The user-level placement has no such step: it is current in every
worktree because there is only ever one copy of it. The committed project file
would work mechanically and is offered nowhere: it imposes treewright on every
teammate who clones the repo.

Writing outside a repository by default is a real cost and the reason it is
acceptable is the rule the whole write list is held to — *whose file is it*.
`~/.claude/skills/treewright/` is a directory named after treewright, holding
nothing a person put there, which a developer can find and `rm -r` on the day
they stop using the tool. What changed with the default is only when the consent
is given: it used to be the `--global` flag, and it is now running `agent-init`
at all — a command whose entire purpose is to install the wiring, which prints
the directory it wrote on stdout and offers `--print` to anyone who wants to read
the files first. See "What treewright is allowed to write" in
[`design-notes.md`](design-notes.md).

Which directory that actually is comes from the agent, not from treewright.
Claude Code reads `$CLAUDE_CONFIG_DIR` and falls back to `~/.claude`, so anyone
keeping their home directory to the XDG layout has pointed it under
`~/.local/state` — and the module carries both halves, `UserDir` for the default
and `UserDirVar` for the variable that moves it, with the plugin and settings
paths relative to whichever wins.

Hard-coding the default instead is the shape this had first, and what it cost is
worth recording, because every part of it reported success. `agent-init` wrote a
valid plugin and printed the directory; `doctor` compared that same directory
against what it would write and called the wiring current; `refresh` kept it up
to date. The agent, reading the directory it had been pointed at, loaded none of
it. There was no error anywhere — only the AGENT column staying empty and a
skill the agent had never heard of, which reads as treewright's state protocol
being broken rather than as a plugin sitting in the wrong folder. A default that
is wrong for a whole class of users is worse than an unset value, because it
produces a confident answer instead of a question, and that is the argument for
asking the agent's own environment wherever a user-level path is resolved.

`.claude/settings.local.json` keeps its place on the carried list, and for a
different reason than it used to have: it no longer holds hooks, but it does
hold the "always allow" permission decisions the agent records as it works, and
a worktree starting without them re-asks every one from scratch.

**What is per-project is what is carried, derived rather than listed.**
`Agent.LocalState()` is computed from the module's project paths instead of
being a field beside them, because a module that named a per-project artifact
and forgot to carry it would recreate the trap one directory deeper — which is
exactly what happened to the skill, whose first version was user-level only.
Deriving the list means a module cannot describe a per-project file it does not
also carry, and with the plugin read off an embedded directory that now reaches
the artifacts themselves: a file added to the folder is carried without anyone
editing a list. The list names each file rather than the directory holding them,
because `carryFiles` copies files one at a time and a `carry_files` entry naming
a directory would have no meaning for the warn-when-missing rule such an entry
exists for. Whether any of it ends up in git is the repository's business:
treewright writes to no `.gitignore` and generates none.

**The `agent` config key is a defaults bundle, and the carry is the point.**
`agent = "claude"` names a module and takes its command and resume_command as
defaults — explicit keys still win field-by-field, so agent-plus-command is
override rather than a load error; the file still says which command runs. What
the key adds that has no other spelling is the carry: the module's local-state
files are copied into every new worktree as if `carry_files` listed them, which
dissolves the placement trap and gives every worktree both the plugin and the
permission decisions already granted in the main checkout. The implicit carry
differs from an explicit entry in exactly one way — absent from the main
checkout it is skipped silently, because unlike a `carry_files` entry nobody
asserted it exists. An unknown agent name is a load error naming the modules
there are: the key's whole value is the module it names, and a misspelling that
fell back to the global defaults would leave the carry quietly not happening.

**The module is never inferred from `command`.** Two configs saying
`command = "claude"` behaving differently on an invisible guess is the kind of
rule the config format exists to avoid; the key is one line, and writing it is
what asks for the bundle. The one place a guess is allowed is `doctor`'s
wiring check, which may sniff the command's first word — a warn-level hint can
rest on a guess in a way behavior never can. `setup` writes the key when it
finds the agent's binary on PATH, which is as close to consent as detection
gets — and one commented line to remove when it guessed wrong.

**What `doctor` asks about the wiring**, in order: is the plugin installed, in
the checkout or at user level; is what is installed what this treewright would
write; does the per-repo copy reach the worktrees; is each worktree's own copy
what this treewright would write; does git either ignore it or track it; and is
there a hooks paste left in a settings file. The paste is the
upgrade path — one an older treewright printed still works, because Claude Code
runs hooks from every scope it loads, so it is reported as wiring nothing can
update when it is all there is, and as a duplicate to delete once the plugin is
in.

The ignore check is the one `agent-init` already speaks to, and saying it twice
is deliberate. `agent-init` says it unconditionally, at install time, because the
answer costs a git call to learn and the sentence is worth reading either way —
but that sentence is read once, by somebody in the middle of installing, and the
state it warns about outlives it. A plugin neither ignored nor committed shows as
untracked in the main checkout and, being carried, in every worktree made after
it: a `??` beside a directory the developer did not create, in eight checkouts at
once. `doctor` is where a half-configured repository gets asked again, and it is
also where the question can be answered rather than assumed, git already being in
hand. Both ways out are named because both are the repository's decision and not
treewright's: ignoring keeps the wiring local to whoever wants it, committing
hands it to everyone who clones, and a team may well want the second. treewright
still writes to no `.gitignore` — what `doctor` reports is a state, and what it
offers is a sentence.

## The kickoff prompt

`new` used to open a window whose agent sat waiting to be told what the ticket
was, when the person typing the command knew perfectly well. `--prompt` closes
that gap on `new` and `resume` both, and the mechanism is a placeholder in the
command template — `command = "claude {prompt}"` — because where an agent's
CLI wants its prompt is a fact about the agent, and the template saying so is
what keeps treewright out of guessing.

Three rules, each load-bearing:

- **With a prompt, the placeholder becomes the shell-quoted text**: one
  literal argument however many spaces, quotes and backslashes the prompt
  holds, through the same `shellinit.Quote` the eval file trusts.
- **Without one, the placeholder is removed entirely — never substituted as
  `''`.** An empty argument is not the absence of an argument: to most agents
  it is an instruction, an empty one, and `claude ''` opening every window
  with a blank prompt to answer is the bug this rule avoids. Every consumer of
  `command` and `resume_command` fills the template, `base` included, or the
  literal `{prompt}` would leak into a shell line.
- **A prompt aimed at a template with no placeholder is refused, not
  appended.** Appending happens to be right for claude and is still a guess
  about an arbitrary agent's CLI; the error names the setting and shows where
  the text belongs. It is checked before anything is created, so the refusal
  never leaves a half-made worktree behind an error about a flag.
- **A prompt too long for tmux to run is refused at that same point.** tmux
  carries a command to its server in one message and refuses anything past
  16364 bytes, which `new` cannot usefully report after the fact: the branch and
  the worktree exist by the time a window is asked for, and `new` deliberately
  does not fail on a window it could not open. So the assembled command is
  measured where the placeholder is checked, and the error names the size, the
  limit, and the two ways on — shorten the prompt, or put it in a file and pass
  a prompt naming that file. See "Reporting what failed" in
  [`design-notes.md`](design-notes.md) for the ceiling itself.

  The second of those used to be "paste the text to the agent once the window is
  open", which asks for two things the reader does not have. There is no window:
  the refusal happens before anything is created, so the paste route silently
  requires opening one without a prompt first. And there is no keyboard whenever
  the caller is an agent, which for `--prompt` is the common case — the flag
  exists to hand work to an agent, and the thing typing it is increasingly
  another one. The file route needs neither, works for a person as well, and is
  now `--prompt-file` rather than a sentence to compose.

### `--prompt-file`, and why the sentence is treewright's

The file route was taught before it was built: twenty-five lines of the claude
module's guide spelling out where to put the brief, what sentence to point at it
with, and which two obvious homes fail invisibly. All of that is a path decision
and a template, and both belong in the binary — prose is something an agent can
read carefully and still deviate from, where a flag is not.

So `--prompt-file <path>` takes the file and builds the prompt:
`read <path> in full — it is your complete brief`. The wording lives in one
place, `promptPointer`, because it is the whole of what the flag adds and
because it has to survive being read by an agent that will act on it — "in full"
is what stops a reader skimming the first heading and starting work.

Three things it does that the taught version could not be relied on to:

- **The path is made absolute.** The command runs in the new worktree, so a
  relative path resolved there names a file that is not in it. A reader typing
  `--prompt-file brief.md` from the main checkout gets the file they meant.
- **The file is checked before anything is created** — missing, a directory, or
  empty — beside `fillPrompt`'s own refusals and for the same reason: a bad
  invocation should not leave a half-made worktree behind an error about a flag.
  Empty is on that list because an agent sent to read nothing has nothing to go
  on and no way to say so.
- **It fills one setting with `--prompt`, and passing both is an error.** Any
  precedence we picked would be a rule to learn, in the one place where the cost
  of guessing wrong is an agent working from the wrong instructions.

The ceiling is a consequence rather than the point. A pointer is short whatever
the file holds, so it never approaches `checkCommandFits`'s limit — but the file
is worth it well before then, since it can be re-read after a compaction and
outlives the session that wrote it.

**treewright neither copies the file nor deletes it**, and the help says so.
The path travels in the agent's command line, so the file has to be there when
the window opens and for as long as the agent may want it again; deleting it
once the work has landed stays the caller's, which is the one part of the old
prose that survives into the guide.

**A prompt that reached no agent is warned about.** The command carrying it
runs only in a window that was actually created, and `resume` mostly finds
windows rather than creating them — so `openWindow` reports which of the two
happened, and a prompt that landed on an already-open window gets a warning
naming the recovery: the agent's own messaging and the name it answers to,
where it has both, and `send` where it does not — see "Agents reaching each
other" below. It used to say "paste it there", which is a person's answer, and
the reader is as often the agent that ran the resume to hand work over.
Silently dropping text the user typed once and cannot retype from memory would
be the quiet failure everything else here refuses to be. `base` takes no
`--prompt` at all, since reusing its one window is its normal case — the flag
would warn more often than it worked.

## Agents reaching each other

`send` reaches the agent in another window by typing at its pane. Claude Code
now carries messages between sessions itself — the `ListAgents` and
`SendMessage` tools, on by default since 2.1.224 — and what it needs from
treewright is the one thing a slug is not: an address. **Every agent treewright
launches is given a name, and a Claude agent reaches another by that name
rather than by typing at its window.** `send` stays, for a person and for an
agent with no messaging of its own.

### Why a message beats a keystroke

All of this was observed on 2026-10-28 against claude 2.1.312, with throwaway
named sessions on a scratch tmux server:

- **A message never goes through the keyboard.** A busy session reads it
  between tool calls, and an idle one starts a turn on it. It cannot answer a
  question or a permission prompt — the hazard `send` prints the pane first to
  make less likely, and cannot rule out.
- **It arrives marked as another session's.** The receiver's
  `UserPromptSubmit` payload holds
  `<cross-session-message from="uds:…" from-name="<name>" from-mode="prompting">…`,
  not text that reads as its user's own typing.
- **A slash command in it does not run.** `/exit`, sent as a message, did not
  end the receiver, which said it would not act on another session's `/exit`.
- **It may span lines.** A three-line message arrived intact, where `send` has
  to refuse a line break because Enter is what submits.
- **The receiver can reply**, by sending to the `from` address.
- **The state protocol needs nothing new.** `UserPromptSubmit` fires when a
  message starts a turn in an idle session and `Stop` fires after it, so the
  plugin's `signal working` and `signal done` keep `@treewright_agent_state`
  right with no change.
- **Permission modes.** A receiver in the default mode took a message from a
  sender in auto mode without holding it, those two being one permission class.
  Claude's documentation says a session in the other class — bypassing
  permissions — has incoming messages held for its user's approval and dropped
  after five minutes, and the sender is told when that happens.

**treewright does not send, and cannot.** There is no `claude` subcommand for
it, and each session's socket and token go to that session's own hooks and Bash
commands and to nothing else. Reaching another session's would mean reading its
token out of `~/.claude/sessions/`, which is the protection this is for. So the
agent sends, with its own tool, and what treewright adds is the address and the
sentence that names it. Speaking claude's socket protocol from Go stays out of
scope for the same reason.

### The name, and why it is that name

A worktree's agent is `<config>-<slug>`, a scratch window's is
`<config>-<scratch name>`, and the base window's is `<config>`:
`storefront-eng-142`, `storefront-review-42`, `storefront`. What claude does
with names decided the shape, and was read off the same sessions:

- **`--name` sets the address** (`nameSource: "user"` in
  `~/.claude/sessions/<pid>.json`). Without it claude names a session after its
  directory plus two random characters, which nobody can predict, so nobody can
  be handed it.
- **Names are kept exactly as given.** Upper case, `.`, `_` and seventy-four
  characters all came through. The receiver's display cut the long one at
  about sixty-four with an ellipsis, but sending to the full name delivered. So
  treewright can predict the address to the character.
- **An exact name wins over a longer one it is a prefix of.** With `tw-probe`
  and `tw-probe-one` both live, sending to `tw-probe` reached `tw-probe`; a bare
  prefix that matches nothing exactly fails and lists the candidates. So
  `storefront` is safe beside `storefront-eng-142`.
- **Two live sessions under one name do not fail closed.** The send went to the
  one the sender had already talked to, with only a note. So treewright must
  never give one name twice — see the collision rule below.
- **Names survive resuming.** `--resume <id>` without `--name` kept the old
  name; `--resume <id> --name new` and `--continue --name new` both took the
  new one.
- **The SessionStart payload carries the name** as `session_title`, on
  `startup` and `resume` alike. That is undocumented, and nothing depends on it.

The scheme is also what claude would have derived from a worktree's directory,
minus the random tail, and it matches the directory outright when the config is
named after the checkout. Within one repository two names never collide, since
slugs and scratch names already share one namespace there.

**The value is core's and the flag is the module's.** `{name}` is a placeholder
like `{prompt}`, filled in the same pass and shell-quoted the same way —
one pass, so a prompt that mentions `{name}` and a slug that happens to hold
braces can never fill each other. The claude module's three templates carry
`--name {name}`, and so do the config defaults, which must agree with the
module so that writing `agent = "claude"` never changes what runs. A template
without `{name}` launches an agent with no name: that is how a repository whose
agent cannot take one says so. Resuming is named too, not only starting: a
resumed session keeps its name anyway, but one started before treewright gave
names had a random one, and being resumed is when it gets a real one. A claude
too old to know `--name` would exit on it at once, in every window; a repository
stuck on one writes `command` and `resume_command` out without `{name}`.

**The name is recorded on the window as it opens**, in `@treewright_agent_name`,
and everything reads it from there — `ls --json`'s `agent_name`, the guard's
refusal, the undelivered-prompt warning, `scratch --reuse`. The config only says
what the *next* agent will be called. A window opened under an older
treewright, or an older command, is running one called something else for as
long as it stays open, and an address that names nobody is worse than none: the
answer to none is `send`, which reaches the agent either way. It is recorded
only when every template that may run in the window gave the name — a resume
window runs `resume_command` with `command` behind it — and the held-open
wrapper takes it off with the agent state, since a dead agent's name is an
address nobody answers.

### The collision is refused when the name is given out

Hyphen-joined names collide across two registered repositories whenever one
config is named after the other plus a hyphen. `api` with a worktree `v2-fix`
and `api-v2` with a worktree `fix` are both `api-v2-fix`, and `api`'s worktree
`v2` is `api-v2`, the name of the other repository's base window. Since
duplicates do not fail closed, `new`, `move` and `scratch` refuse a name another
registered repository's agent answers to — its base window, a worktree, or a
scratch session, open or recorded — and say which, before anything is created.
That is the rule scratch windows already follow ("a collision is refused when
the name is given out"), one level up: refused once, while choosing another name
costs nothing, rather than detected at every send.

What is not checked, and why. Names claude derives itself always carry a random
suffix, so they cannot collide with these and are ignored. A repository whose
templates give no names takes none. And the base window's own name is never
refused, there being no other name for it to take — so a repository registered
as `api-v2` beside an `api` that already has a `v2` worktree is the one collision
this cannot stop, and `new` refuses every one after it.

Separators that could not collide were considered and rejected, though not
tested. `/` is the only character barred from both config names and slugs, but
`@storefront/eng-142` reads as a file mention in claude's prompt, and
`<repo>/<slug>` is ruled out of treewright's vocabulary already — see "A
repository is named by `--repo`" in `CLAUDE.md`. `:` is barred from slugs only,
and `@server:resource` is how an MCP resource is written.

### Native where there is a name, `send` where there is not

That is the rule each message follows. The route is native when the window's
agent was recorded under a name **and** the config's agent module names a tool
to reach it by — `MessageTool`, which is `SendMessage` for claude. The wording
is the module's because the tool is a fact about claude. Everywhere else it is
`send`. A config with no `agent` key still names its agents, since the default
command does, but treewright does not tell anyone to use a tool it cannot be
sure the agent has; it names `send`, which reaches a named agent as surely as an
unnamed one.

- **`resume --prompt` on an open window** names the agent and the tool, or
  `send` with the repository.
- **The guard's refusal** keeps `resume --prompt-file` as the route for a brief,
  and gives the one-line route as `SendMessage to <name>` where the refused
  worktree's window has a named agent.
- **`scratch --reuse` on an open window** types nothing at a named agent. It
  switches to the window and reports the prompt undelivered, as `resume` does,
  naming the agent. Typing was the one route that could land as the answer to
  whatever the agent's screen was asking, and the caller of `--reuse` is
  usually an agent with the safer route itself. An agent with no name is still
  typed at, through `deliver`. See "Coming back to a scratch session by its
  name" in [`design-notes.md`](design-notes.md).
- **The skill** teaches `SendMessage` to `agent_name`; `ListAgents` before
  sending, since a name it does not list has no live session and `resume` is the
  way back; replying to the `from` address; `notify_when_idle` rather than
  watching `agent_state`; and that a slash command runs only as the prompt a new
  session starts on, never in a message. `send` survives in it for an agent
  whose `agent_name` is empty, and its pane, one-line and held-open rules live
  in `treewright help send` rather than in the guide.

### A config that spelled out the old default

`Config.SessionResumeCommand` — resuming the base checkout's windows by
conversation id — applies while `resume_command` is the module's own, compared
by value. Adding `--name` changed the module's own, so a config that had written
the old default out in full would have stopped recording sessions and gone back
to resuming its base window by directory, with nothing anywhere to say so.

Two answers were on the table: count the old default as the module's too, or
have `doctor` say so. **The old default counts as the module's**, through the
module's `FormerResumeCommands`. The config chose nothing the module lacked —
the module moved under it — so there is no decision for its owner to make, and
a warning would have arrived after the records it was about had already stopped
being written. Such a config's worktrees still resume with the command it wrote,
unnamed; its base and scratch windows resume by id with the module's template as
it stands, name included.

## When there is nothing to resume

`resume` runs `resume_command`, and `resume_command` is "carry on where I left
off" — `claude --continue` and its like. There is not always anything to carry
on from. A worktree whose first window never opened has never had an agent in
it; so has one whose agent started and ended before it recorded a session, which
is a thing that happens in the seconds after `new` when somebody closes the
window they just opened. Either way the command exits on saying so, and the
held-open window parks on the error.

Such a checkout used to be unreachable. `new` refuses the slug, the worktree
being right there, and names `resume` as the way in: the one command that could
not work. `ls` shows a healthy row with an empty WINDOW column and nothing to
say why. Removing the worktree and starting over was the only way out — a long
way to go for a window that failed to open.

**The recovery is the failure, not a prediction of it.** `resume` hands its
window one script holding both commands: `resume_command`, and behind it
`command`, run only if the first failed without ever getting going. The window
says which it is doing and carries on, so what the user gets is an agent rather
than a message about a conversation that does not exist. `--fresh` asks for the
same thing outright, for the session you would rather leave behind than
continue.

**What "without ever getting going" means is how long it ran**, and the
threshold is `neverGotGoing` — five seconds, in `internal/cli/session.go`. Any
agent's *nothing to resume* is a message and an exit, over in well under a
second; any agent a person actually used ran for minutes. What the guard is
protecting is the other direction: an agent that ran for an hour and then died
leaves its stack trace on screen, and starting a fresh one over it takes the
alternate screen and erases the one thing the user needs. A failure is a
recovery only where nothing had started yet. Exit 0 and anything above 128 — the
range of a signal, and usually the user's own Ctrl-C — are untouched, since
restarting an agent somebody just quit would be worse than useless.

Matching the agent's own "no conversation found" on stderr reads as more precise
and is worth less. It is an undocumented string from another program, in one
language, for one agent, and it fails silently the day that program rewords it —
which is the coupling this whole mechanism exists to remove. How long a command
ran belongs to nobody in particular.

**The clock is `date +%s`, read twice, and read defensively.** It is what every
shell tmux might run the script through agrees on — `$SECONDS` is bash and zsh
but not dash — and a missing or unusable `date` leaves the elapsed time unknown.
Unknown means no fallback, which is exactly the behavior that came before it:
the window is held open, and nothing is erased.

**It runs once.** A `command` that also fails at once is held open, not tried
again, and the line naming what exited names whichever of the two it was.

**A window in the base checkout resumes by conversation, not by directory.**
The base window and each scratch window stand in one directory, where
`--continue` cannot tell their conversations apart, so each is resumed on the id
its own `SessionStart` recorded — `claude --resume <id>`, the module's
`SessionResumeCommand` — with `command` behind it all the same. The fallback
matters more there: a record outlives the conversation it names when the
agent's history is cleaned up under it, and one written by a session that never
said anything names a conversation that was never saved. `--resume` exits 1
within a second for either, which is a failure that never got going.

**`restore` hands every window it opens what `resume` would**, built by the same
functions rather than assembled a second time. That is what makes a restored
session honest: after a restart some worktrees have a conversation to continue
and some do not, and the ones that do not get an agent rather than a window
parked on an error in a session nobody has looked at yet. `--fresh` reaches all
of them at once.

**The base checkout gets all of this**, which is the half the mechanism this
replaces could never reach. That mechanism was a marker file —
`.git/treewright/no-agent-yet-<slug>`, written by `new` and removed once a
window ran the command — and the base checkout is not a worktree treewright
made, so there was no moment at which anything could honestly write that nothing
had run in it. It is a row in every picker all the same. The marker had three
other faults worth recording, since somebody built it deliberately: it was a
proxy for a fact it did not own, and every proxy for somebody else's state
drifts from it; it was the negative, so *absence* had to mean "assume a
conversation exists", which made every worktree created before it — or by
anything other than `new` — a latent instance of the bug; and it was cleared
when the *window* opened rather than when an *agent started*, which are the same
thing except in the case it existed for.

Nothing reads those files now. treewright no longer writes them and does not
delete the ones it wrote: they are inert, they sit in `.git/treewright/` beside
post_create's logs, and `rm .git/treewright/no-agent-yet-*` takes them off any
repository that still has some.

Reading the agent's own session storage — `$CLAUDE_CONFIG_DIR/projects/…` and
its `.jsonl` transcripts — was the other alternative, and it is a real check
rather than a proxy. It loses for the same reason the error string does: an
undocumented layout treewright does not own, with a path-mangling rule that
cannot be fully derived, answering for exactly one agent, and failing silently
when it changes. There is no supported way to ask, either: `claude --help` has
no session-listing subcommand. Trading a brittle file you control for a brittle
assumption you do not is not an improvement.

The session record the base checkout's windows now keep is not a return to
this. It reads nothing of the agent's storage: the id arrives in the agent's own
`SessionStart` payload, a documented field handed to a hook, and it goes back
through `--resume`, a documented flag. And it answers a different question —
not whether a conversation exists, which the fast failure still answers, but
which of several in one directory a window was having.

