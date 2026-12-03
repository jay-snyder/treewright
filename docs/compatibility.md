# Compatibility: what treewright promises not to break

What a version number means here, which surfaces are contracts, and how a break
is made when one is needed. Part of the design notes —
[`design-notes.md`](design-notes.md) defines most of the surfaces this file
promises things about, and where the two could disagree, that file's definition
wins.

treewright's compatible surface is unusually wide for a CLI, because its
consumers are not only people. A shim is `eval`'d into someone's interactive
shell at every start; a tmux server holds key bindings it loaded weeks ago; an
agent's hooks shell out to `signal` and `guard` on every transition of every
session it has; a script somewhere is parsing `ls --json`. Each of those reads
a contract treewright defines, and none of them re-reads the documentation when
treewright upgrades underneath it. That is the fact this document is built on:
the surfaces most worth freezing are the ones no person looks at.

---

## Today, at 0.x, nothing is promised

Semantic versioning says a 0.x may break anything in any release, and this
project has used that licence, deliberately and twice:

- **v0.3.0 removed `agent-init --global` outright**, along with the per-repo
  default it used to select. No deprecation period, no alias — the tag message
  says "a script that passes it now gets a usage error, and the fix is to drop
  the flag."
- **v0.2.1 began refusing a `--prompt` aimed at a command template with no
  `{prompt}` in it**, where it had previously been silently dropped. The tag
  message names it plainly: "one previously working invocation changes."

Both were right, and both were cheap only because nothing had been promised.
The alternative — carrying a dead flag and a silent drop into 1.0 so that
nobody's script ever notices — is how a CLI accretes the behavior it then
spends years apologizing for.

What 0.x already owes, and has paid both times, is *notice*: the tag message
names the invocation that changes and the one-line fix, before anyone hits it.
That habit is the part of this document that is already in force.

## What 1.0 freezes

Two tiers, and the difference between them is how a break surfaces. A broken
flag is a usage error on the next run, loud and self-describing. A broken
machine-read contract fails inside a file somebody wrote months ago — a hook, a
status line, a `jq` expression — with nothing pointing back at the upgrade that
did it.

### The machine-read contracts

The strong tier. Within a major version these only grow — a new JSON field, a
new config key, a new window option — and nothing existing is removed, renamed,
or changed in meaning.

| Surface | The promise |
|---|---|
| The output contract | stdout carries the answer and nothing else, and each command's answer is the one the table under "Output contract" in [`design-notes.md`](design-notes.md#output-contract) gives it. `cd "$(tw new x)"` and `tw ls --json \| jq` keep working. `TestStdoutCarriesOnlyTheAnswer` is the enforcement. |
| `ls --json` | The field names and types: `slug`, `base`, `scratch`, `dir`, `branch`, `status`, `ahead`, `behind`, `dirty_files`, `unpushed`, `window`, `window_id`, `window_session`, `window_is_current`, `window_last_in_session`, `window_yielded`, `agent_state`, `agent_name`, `agent_hold`. `agent_name` is the name the window's agent answers to, read off the window, and empty wherever treewright gave it none. `agent_state` is the state the window shows, which reads `waiting` where its agent signaled `done` while the window is held, and `agent_hold` is that hold's line for a person: set while the agent has a command queued for the person, empty otherwise. `ahead` and `behind` stay nullable — `null` means the comparison was impossible, which is not `0`. The base row stays row 0 in every repository the command can answer about. A row after it is a worktree unless it carries `"scratch": true`, which marks a scratch session: its `slug` is the name it answers to, its `branch` is empty, its divergence `null`, and its window fields are empty while it is a recorded session whose window is gone — so anything that treats the rows after row 0 as worktrees filters on `scratch`, and anything that wants what is running reads `window_id`. Fields are added, never removed or retyped. |
| Exit codes | `0` success, `1` ran and failed, `2` invoked wrong — and `2` also for `guard`'s refusal, frozen the hardest of all because the number is owned by somebody else's specification: a PreToolUse hook blocks on 2 and on nothing else. |
| `cmdq wait`'s exit codes | `0` the command ran and exited 0, `3` dismissed by the person or withdrawn with `drop`, `4` still waiting when the time ran out, `5` a run failed after the wait began — beside the `1` and `2` every command has. An agent's next step is built on which one it got, from the first release, and the numbers are the script's that cmdq replaced but for the failed run, which was `2` there and had to move. See [`plugins.md`](plugins.md#what-an-agent-is-told-and-what-wait-says-back). |
| The config file format | The keys and their meanings — `version`, `main_dir`, `base_branch`, `branch_prefix`, `branch_prefixes`, `agent`, `carry_files`, `command`, `resume_command`, `post_create`, `features`, `ticket_pattern`, `tmux_session`, and `review_prompt` with its `{number}` — including the load-bearing empty strings: `ticket_pattern = ""` turns the search off, `command = ""` opens a shell. Unknown keys stay rejected. The registry stays at `${TREEWRIGHT_CONFIG_DIR:-${XDG_CONFIG_HOME:-~/.config}/treewright/repos}`. A config written today loads in every later 1.x. |
| The pasted lines | `eval "$(treewright shell-init zsh)"` and its two siblings, and `run-shell 'treewright tmux-init --apply'`, keep meaning what they mean. These are the two edits treewright asks a person to make in files it will never touch again — breaking either breaks every install at once, in a file its owner has long since stopped thinking about. |
| A plugin's pasted lines | What a plugin asks a person to put in their `tmux.conf` keeps meaning what it means: for `reviews`, the `#(treewright reviews segment -d …)` fragment with its `--style` and `--label`, the `MouseDown1Status` binding running `treewright reviews click -d … <range>`, the `treewright popup … reviews` that `--reviews-key` binds, and the `tw-pr-<number>` range names the segment draws and that binding matches on; for `cmdq`, the `treewright popup … cmdq` that `--cmdq-key` binds. The pasted-lines argument above, with one more reason: a status line has nowhere to show an error, so a renamed sub-command or range turns into a pill that is simply gone. The segment printing nothing when nothing is waiting is part of the promise — a fragment that started printing a placeholder would put one in every status line it sits in. A plugin's commands and flags are otherwise in the second tier like any other. |
| The eval-file protocol | Commands append lines to the file named by `TREEWRIGHT_EVAL_FILE`, restricted to what zsh, bash, and fish all parse identically. The shim sourcing that file may be weeks older than the binary writing it, so the writer holds to the oldest reader. |
| The `signal` vocabulary | The verbs a hook passes — `working`, `waiting`, `done`, `clear` — and the states they leave readable, which are the first three and empty. Closed, and each keeping its meaning: the verbs are wired into hook configurations sitting in plugin copies treewright may never rewrite, so renaming one errors every pre-upgrade worktree on every agent transition, invisibly. One verb has a second reading: a `done` sent while the window is held shows `waiting`, until the hold is lifted and it shows `done` again. That keeps `waiting`'s meaning, "blocked on you", rather than bending it, but a reader that waited for `done` to mean "the turn is over" also has to accept `waiting` with `agent_hold` set. See [`plugins.md`](plugins.md#the-asking-agents-window-shows-it-waiting). |
| The `session-start` verb | `treewright session-start` stays the one command an agent's SessionStart hook runs, whatever optional behaviors exist behind it, and stays silent everywhere out of scope. Same argument as the `signal` vocabulary and the reason there is one verb rather than one per feature: the line is wired into plugin copies treewright may never rewrite, so a feature shipped two releases from now has to run in wiring installed today. Features are added to the registry; the verb does not change, and never gains a required argument. |
| `guard`'s behavior at the edges | Exit 2 refuses; everything out of scope — outside tmux, an unparseable payload, an unknown tool, wrong arguments — exits 0 in silence. Failing open is the promise rather than a detail of how it currently happens: a `guard` that started failing closed would refuse every tool call in a mis-wired session, and hand back its own help as the reason. |
| The tmux window options | `@treewright_repo`, `@treewright_worktree`, `@treewright_slug`, `@treewright_branch`, `@treewright_scratch`, `@treewright_agent_state`, `@treewright_agent_name`, `@treewright_agent_hold` — names and values, the public, greppable interface [`tmux.md`](tmux.md#window-identity) declares for status lines. A window carrying `@treewright_scratch` is identified by that name rather than by `@treewright_worktree`, which on it says only where it stands. `@treewright_agent_state` holds the state the window shows: what its agent last signaled, except a `done` reads `waiting` while the window is held. `@treewright_agent_hold` is set while the window's agent has a command queued for its person; that it is set is the promise, and the line it holds is prose. The two reserved names, `@treewright_agent_message` and `@treewright_agent_since`, stay reserved. |
| Statuses | `dirty`, `fresh`, `merged`, `unpushed`, `active`, `base` on the base row, and `scratch` on a scratch window's, with the precedence "Statuses" in [`design-notes.md`](design-notes.md#statuses) gives them. These reach machines through `ls --json`'s `status` field. |
| Environment variables | `TREEWRIGHT_CONFIG_DIR`, `TREEWRIGHT_EVAL_FILE`, `TREEWRIGHT_SHELL_INIT_VERSION`, `TREEWRIGHT_SHELL_INIT_SHELL`, `TREEWRIGHT_ARGV0`, `TREEWRIGHT_TMUX_LABEL`, `TREEWRIGHT_POPUP` keep their meanings, and `NO_COLOR` and `TERM=dumb` stay honored. A variable an agent owns — `CLAUDE_CONFIG_DIR` — follows that agent, named by its module and never by core. |

Why this tier is strong: its consumers hold on. A shell keeps the shim it
loaded at start until the terminal closes; a tmux server keeps its bindings
until it is killed; a worktree's plugin copy is a genuine snapshot, made once
by the carry. The fingerprint machinery — `TREEWRIGHT_SHELL_INIT_VERSION`, the
`@treewright_tmux_init` stamp, the byte-compared plugin, all of it under
"Upgrading treewright itself" in [`design-notes.md`](design-notes.md) — exists
so `doctor` can *say* a copy is stale; it cannot keep a stale copy working.
Detection is not a licence to break, and the contract has to be that old wiring
keeps working until its owner gets around to `refresh`.

### Command and flag names

The second tier. At 1.0, every command and flag name keeps working through the
major version: new ones may be added freely, and an existing one is retired
only through the deprecation path below, never by vanishing between minor
releases the way `--global` did.

The tier is weaker because the failure is louder. A script hitting a removed
flag gets a usage error naming the invocation, at exit 2, the next time it
runs — an unpleasant morning, not a silent corruption. That difference in how
the failure arrives is the whole reason the tiers are worth separating: the
strong tier gets the stronger promise because its breaks are the ones nobody
sees happen.

Help text, aliases, and completion are not part of this tier. Aliases are
deliberately absent from help and completion already, and what `tw help`
prints is prose.

**`--repo` was added under this tier's additive rule.** It appears on every
command that resolves a config, and nothing it touches is a break: a command
that took no repository now takes one, and the seven that already took an
optional `[repo]` positional keep it, unchanged, as the shorthand they have
always had. No existing invocation means anything different than it did.

That last clause is the part worth recording, because the alternative would not
have passed. A qualified target — `tw rm storefront/eng-1` — collides with the
branch prefixes those commands already strip, so what `tw rm feature/eng-1`
meant would have started depending on the contents of the registry rather than
on anything in the repository being acted on. Registering a config named after
somebody's branch prefix would then change, silently, which repository a
deletion lands in. That is a strong-tier break dressed as a feature, with no
version bump anywhere near it, and it is why the addressing is a flag. See
"Naming the repository a command acts on" in
[`design-notes.md`](design-notes.md).

The behavior change that rides along — a command acting on a repository other
than the caller's own no longer moves the tmux client — is not a promised
surface. Nothing machine-read reads it, and it is a correction rather than a
choice: the old behavior threw an attached operator out of the session they
were watching. `attach` and `restore`, whose answer *is* a session, are
untouched.

**`yield` and `window_yielded` were added under the same rule**, a command and an
`ls --json` field that did not exist before, and so does the bare `close`: an
invocation that was a usage error everywhere now closes the window it runs in
when that is a worktree or scratch window, and is still a usage error anywhere
else. What `close` now refuses is the part that is not additive — from inside
one of treewright's windows, a close that used to succeed is refused unless it
is the caller's own window, or the base window closing one whose agent has
yielded. That is made at 0.x, announced in the release that carries it, and for
the reason the client move was: it is a correction, after the old behavior
closed an operator's base window out from under them. From outside
treewright's windows nothing changed. See "Closing a window: its own agent, or
from outside" in [`design-notes.md`](design-notes.md).

## What is never promised

This section matters as much as the freeze, because a promise that quietly
covered any of these would stop work the project depends on doing freely.

- **The exact prose of any message.** Everything on stderr — narration,
  warnings, errors, prompts, `doctor`'s findings — is written for a person and
  rewritten whenever scanning improves, which "Messages are written for
  scanning, not for reading" in [`design-notes.md`](design-notes.md) treats as
  ongoing work. Scraping stderr was never supported; the split
  `TestStdoutCarriesOnlyTheAnswer` enforces is what makes that safe to say,
  because everything machine-readable was already on stdout.
- **Table layout.** Column widths, column order, and which columns appear at
  all — the AGENT column only exists when some window carries a state, and the
  marker column comes and goes the same way. The table is an answer for eyes;
  the JSON is the schema.
- **Color.** Decoration by rule — off down a pipe, off under `NO_COLOR` — so
  no meaning may ever live in it, and none of it is promised.
- **Window display names.** The fifteen-column cap, the case rule, and the
  `…` mark are display decisions, and v0.3.0 moved two of them. A window's
  identity is `@treewright_worktree`, never its name, so a script that finds a
  window by name is reading a label: cut to fit, and decorated with `!` while
  its agent waits.
- **How an agent's name is built.** `<config>-<slug>` is the scheme today, and
  `agent_name` in `ls --json` is the promise: a consumer that builds the name
  rather than reading it is right only until the first window the scheme does
  not describe, which is every window opened before it, for as long as it stays
  open.
- **`@treewright_agent_signaled`.** The verb an agent last sent, which
  `signal` records beside the state the window shows so that lifting a hold
  can put that verb back. Bookkeeping: read `@treewright_agent_state`, which is
  what the window shows and what every reader in treewright reads.
- **The contents of `.git/treewright/*`.** Log formats, marker files, patch
  file names, the session records under `sessions/` — internal bookkeeping,
  named in messages when a person needs to find one, never a format to parse.
- **A plugin's cache and state.** What `reviews` keeps under
  `$XDG_CACHE_HOME/treewright/reviews/`, what `cmdq` keeps under
  `$XDG_STATE_HOME/treewright/cmdq/`, and whatever a later plugin keeps beside
  them: the file names, the format and the lock are the plugin's to change in
  any release, and a reader that wants the queue runs the plugin. What `cmdq`
  promises is the IDs `add` prints, which `wait`, `status` and `drop` take.
- **How a plugin's output looks.** The pill's default label and style and the
  attribute each kind is drawn with are decoration, as color is; `--style` and
  `--label` are how a person fixes them for themselves. What is promised is the
  ranges inside it, which a binding matches on.
- **The agent plugin's internal layout.** The files under a
  `skills/treewright/` directory are treewright's own wiring, byte-compared
  against what this binary would write and rewritten wholesale by `refresh`.
  They are a build artifact that happens to be readable, not an API.
- **The fingerprints' values.** `TREEWRIGHT_SHELL_INIT_VERSION` and
  `@treewright_tmux_init` exist and carry a digest — that much is the strong
  tier — but the digest changes whenever the text it fingerprints does, by
  design. A value that survived an upgrade would be the bug.

## How a break is made

At 0.x, the procedure is the one already in use: make the change, and write
the tag message so it names the working invocation that changes and the
one-line fix. The v0.3.0 and v0.2.1 messages are the house style — "a script
that passes it now gets a usage error, and the fix is to drop the flag" says
everything a stranded user needs, in the order they need it.

After 1.0, a name in the second tier is retired in two steps. First a
deprecation: the old spelling keeps working and says so on stderr each use —
which is one more reason stderr stays unpromised, since a frozen stderr could
never grow a warning. The deprecation lasts the remainder of the major
version; the removal lands in the next one, with the same tag-message shape.
That is `--global`'s retirement with a waiting period added, which is the part
1.0 buys.

The strong tier does not get a deprecation path, because its consumers cannot
read warnings — a hook config does not have a stderr to be warned on. A change
there is additive within a major version or it waits for the next one, and
when it lands, the stale copies are the migration problem: `doctor` names what
is out of date, `refresh` rewrites everything treewright installed, and the
tag message says both. What a user is owed, in every tier and at every
version, is that the tag message names what changed out from under them before
they find out by hitting it.

## The version scheme

Releases follow semantic versioning, and 1.0.0 is the release at which the two
tiers above harden from practice into promise — nothing else about the number
is special. Two other version-shaped values deliberately do not follow it:

- **`config.FormatVersion` counts revisions of the generator, not releases.**
  It moves when what `setup` writes moves, and stays put across releases that
  change nothing there — it is `1` today and has never moved since it arrived.
  A 1.0.0 of the binary does not drag the config format anywhere or imply
  anything about it; the config file is the one artifact that lives on a
  user's disk and outlasts any binary, and its compatibility story is the
  format row in the table above, not the release number. See "The version
  key" in [`design-notes.md`](design-notes.md).
- **The integration fingerprints are digests, not versions.** They order
  nothing and compare across releases to nothing; their one job is telling
  "this binary's text" from "any other text", including between two `dev`
  builds no release number could tell apart.

## What has to settle before 1.0

Two things, and neither is a feature.

**A second agent module.** `internal/agentinit` is built as a module system —
one `Agent` per coding agent — and has exactly one implementation. Several of
its fields are shaped by that one agent's layout: a user directory and the
variable that moves it, a `skills/` directory, a settings JSON. An interface
with one implementation has not been tested as an interface, and the module
boundary is precisely where a wrong shape would otherwise force a breaking
change just after 1.0 instead of just before it.

**Use by people who are not the maintainer.** Every surface above froze first
as a habit; what promotes a habit to a promise is somebody else depending on
it, and the breaks that matter are the ones discovered in other people's
scripts. A promise made before anyone is holding the other end costs nothing
and proves nothing.

No dates, and this is not a roadmap. When both have happened, 1.0 is a tag
rather than a milestone.
