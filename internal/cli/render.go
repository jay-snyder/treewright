package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/jay-snyder/treewright/internal/config"
	"github.com/jay-snyder/treewright/internal/git"
	"github.com/jay-snyder/treewright/internal/tmux"
	"github.com/jay-snyder/treewright/internal/ui"
)

// resolveConfig picks the config for this invocation. An explicit name wins;
// otherwise the repository the caller is standing in decides.
func resolveConfig(name string) (*config.Config, error) {
	repoMain := ""
	if wd, err := os.Getwd(); err == nil {
		// Asking git, rather than walking up for a .git entry, works identically
		// from a worktree, where .git is a file rather than a directory.
		if main, err := (git.Repo{Dir: wd}).MainDir(); err == nil {
			repoMain = main
		}
	}
	return config.Resolve(name, repoMain)
}

// repoFor returns the repository a config describes.
func repoFor(cfg *config.Config) git.Repo { return git.Repo{Dir: cfg.MainDir} }

// statusColor maps a status to how urgently it wants attention: green is safe to
// throw away, red is work that exists nowhere else, yellow needs a decision, and
// cyan is in flight and fine.
func statusColor(s git.Status) ui.Color {
	switch s {
	case git.StatusMerged:
		return ui.Green
	case git.StatusUnpushed:
		return ui.Red
	case git.StatusDirty:
		return ui.Yellow
	case git.StatusBase:
		// Deliberately outside that scale. The base checkout is not a candidate
		// for removal, so it gets the one color that is not urging anything.
		return ui.Dim
	case git.StatusFresh:
		// Nothing in it would be lost, which reads like green — but green says
		// the work is done and the worktree is waiting to be cleared away, and
		// that is the misreading this status was split off from merged to stop.
		// The work has not started; it is in flight.
		return ui.Cyan
	default:
		return ui.Cyan
	}
}

// statusText spells out a status, carrying the count of what is at stake when
// there is one.
//
// The counts are already gathered, and they are the numbers the removal guards
// refuse over: "dirty (3)" says how much a --force would discard, where "dirty"
// alone leaves the reader to go and look.
func statusText(info git.Info) string {
	switch {
	case info.Status == git.StatusDirty:
		return fmt.Sprintf("dirty (%d)", info.DirtyFiles)
	case info.Status == git.StatusUnpushed:
		return fmt.Sprintf("unpushed (%d)", info.Unpushed)
	case info.Status == git.StatusBase && info.DirtyFiles > 0:
		// The base checkout keeps its own status — it is never removable, so
		// "dirty" would be answering a question nobody asks of it — but the count
		// still carries, because half-finished investigation left lying in the
		// window you launch everything from is worth seeing before you fork
		// another branch off it.
		return fmt.Sprintf("base (%d)", info.DirtyFiles)
	default:
		return string(info.Status)
	}
}

// slugCell names a row in the SLUG column.
//
// A worktree is named by its slug, which is also what you type at `resume` and
// `cd`. The base checkout has no slug — it is a checkout rather than something
// treewright created — so the column carries the branch it is parked on instead.
// That is the more useful of the two things it could say: the row is always the
// first one, so "base" would only repeat the position, while the branch is what
// tells you whether your general-purpose window is sitting on staging, on main,
// or somewhere you left it three days ago.
//
// A scratch window has no slug either, and its name goes in the column instead,
// for the reason a slug does: it is what you type at `send`, `close` and
// `resume` to reach it.
func slugCell(r row) string {
	switch {
	case r.scratch:
		return r.window.Scratch
	case r.Status != git.StatusBase:
		return r.Slug
	case r.Branch == "":
		return "detached"
	default:
		return r.Branch
	}
}

// windowCell says where a worktree's window is, in the width of a table column.
//
// The window's own name is more use than a bare "open" — it is what the status
// line shows — and a window that is not in this repository's session is named
// with the session it is in instead, since that is the surprising case and the
// one that explains why switching to it moves you somewhere unexpected.
func windowCell(w tmux.Window, session string) string {
	switch {
	case w.ID == "":
		return "-"
	case w.Session != session:
		return w.Session + ":" + w.Name
	default:
		return w.Name
	}
}

// agentColor maps a signaled state to how much it wants from a person: waiting
// is the one asking for someone, done is a result to collect, and working asks
// nothing — the same cyan an in-flight branch gets.
func agentColor(state string) ui.Color {
	switch state {
	case stateWaiting:
		return ui.Yellow
	case stateDone:
		return ui.Green
	default:
		return ui.Cyan
	}
}

// scratchStatus is what the STATUS column and the JSON say for a scratch window.
// Not a git.Status, because the git statuses answer "how safe is this to
// remove", and a scratch window has nothing on disk to remove — which is also why
// its row carries no branch and no divergence: it stands on the base checkout,
// and repeating the base row's numbers under it would be noise.
const scratchStatus = "scratch"

// row is one line of the listing: a checkout or a scratch window, and the window
// that goes with it.
//
// The window used to be looked up by the row's directory, cell by cell, which
// was right while a directory named exactly one window. A scratch window stands
// on the base checkout without answering for it, so its row carries its window
// rather than finding one — a lookup by directory would hand it the base
// window's.
type row struct {
	git.Info

	window  tmux.Window
	scratch bool
}

// listing lays out the rows the table, the menu and the JSON share: the base
// checkout, then the scratch windows standing on it, then the worktrees. infos
// are as inspectAll returns them, base checkout first.
//
// Scratch windows go under the base row rather than among the worktrees because
// that is where they are — on the base checkout — and in name order, so a
// listing does not reshuffle as windows are opened. A recorded scratch session
// whose window is gone is one of them, carrying a window with no id. Under it rather than above
// it, because the base row is row 0 and a consumer of the JSON deciding where
// work goes reads row 0.
func listing(infos []git.Info, windows map[string]tmux.Window, scratch map[string]tmux.Window) []row {
	rows := make([]row, 0, len(infos)+len(scratch))
	for i, info := range infos {
		rows = append(rows, row{Info: info, window: windows[info.Dir]})
		if i > 0 || info.Status != git.StatusBase {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(scratch)) {
			w := scratch[name]
			rows = append(rows, row{Info: git.Info{Worktree: git.Worktree{Dir: info.Dir}}, window: w, scratch: true})
		}
	}
	return rows
}

// worktreeTable builds the table shown by `ls` and used as the `resume` and `cd`
// menus, so a menu is a picker over the same rows the user already knows.
//
// Callers put the base checkout at the head of the rows. It belongs in the list
// on both of the list's own terms: it is somewhere you return to between
// worktrees, and — since a tmux session does not survive a reboot while a
// checkout on disk does — it is something you reopen. Leaving it out made the one
// window that is always there, and that keeps the session alive, the one window
// the menu could not reach.
//
// The worktree the caller is standing in gets a leading asterisk, and the column
// holding it appears only when one of the rows is in fact the current directory:
// a marker column that is blank on every row would be a permanent indent paid
// for a case that is not occurring.
//
// The AGENT column follows the same rule for a stronger reason: it appears only
// when some window carries a signaled state, so for the user whose command is
// nvim the whole feature is invisible — the agent-agnosticism promise kept in
// the table itself rather than asserted in the README.
//
// A scratch window is never the row you are standing in: it stands in the base
// checkout, and so do you, and the row that says so is the base row.
func worktreeTable(rows []row, session string) *ui.Table {
	cwd, err := os.Getwd()
	here := -1
	if err == nil {
		for i, r := range rows {
			if !r.scratch && insideDir(cwd, r.Dir) {
				here = i
				break
			}
		}
	}

	hasAgent := false
	for _, r := range rows {
		if r.window.State != "" {
			hasAgent = true
			break
		}
	}

	headers := []string{"SLUG", "STATUS", "AHEAD/BEHIND", "WINDOW"}
	if hasAgent {
		headers = append(headers, "AGENT")
	}
	if here >= 0 {
		headers = append([]string{""}, headers...)
	}

	table := ui.Table{Headers: headers}
	for i, r := range rows {
		cells := []ui.Cell{
			ui.Text(slugCell(r)),
			statusCell(r),
			ui.Text(divergenceCell(r)),
			ui.Text(windowCell(r.window, session)),
		}
		if hasAgent {
			cells = append(cells, agentCell(r.window))
		}
		if here >= 0 {
			marker := " "
			if i == here {
				marker = "*"
			}
			cells = append([]ui.Cell{ui.Text(marker)}, cells...)
		}
		table.Add(cells...)
	}
	return &table
}

// statusCell renders a row's STATUS, which for a scratch window is the word that
// says what it is and not one of the answers about removing something.
func statusCell(r row) ui.Cell {
	if r.scratch {
		// Dim, as the base checkout is, and for its reason: nothing here is a
		// candidate for removal, so it gets the one color that urges nothing.
		return ui.Colored(scratchStatus, ui.Dim)
	}
	return ui.Colored(statusText(r.Info), statusColor(r.Status))
}

// divergenceCell renders AHEAD/BEHIND: "?" for a comparison that could not be
// made, which is unknown rather than zero, and "-" for a scratch window, which
// has no branch of its own to compare.
func divergenceCell(r row) string {
	switch {
	case r.scratch:
		return "-"
	case !r.Compared:
		return "?"
	default:
		return fmt.Sprintf("+%d/-%d", r.Ahead, r.Behind)
	}
}

// agentCell renders one window's signaled state, blank for a window nothing has
// signaled about — a "-" here would imply an answer ("no agent") to a question
// ("what is it doing?") that nothing has actually answered.
func agentCell(w tmux.Window) ui.Cell {
	if w.State == "" {
		return ui.Text("")
	}
	return ui.Colored(w.State, agentColor(w.State))
}

// popupSize estimates the popup a picker over these worktrees needs, in the
// cells display-popup takes.
//
// Estimated rather than measured. Measuring means building the table, and
// building the table means asking git for every worktree's status — the better
// part of a second on a repository with a few worktrees, and it would be paid twice
// before the popup so much as appeared. The inputs here are the two cheap
// listings the caller already has.
//
// It errs wide on purpose. A popup a few columns larger than its contents is
// invisible; one a few columns smaller wraps every row of the table, and one too
// short scrolls the head of the list away before it can be read.
//
// The rows are the table's, but filled in only as far as the width needs: the
// status and divergence columns are measured from their widest possible content
// rather than from these, so nothing here has to have been inspected. What the
// caller must get right is how many rows there are and what goes in the two
// columns the data can stretch, which is why the cells are measured through the
// very functions that render them.
//
// The layout mirrored here is worktreeTable's, and TestPopupSizeCoversTheTable
// renders a real one to check this still covers it.
func popupSize(rows []row) (width, height int) {
	const (
		// The two columns whose width the data cannot push past: the longest
		// status is "unpushed (nnn)", and divergence never outgrows its header.
		statusCol     = len("unpushed (nnn)")
		divergenceCol = len("AHEAD/BEHIND")
		gap           = 2
		// The current-worktree marker column, which appears only sometimes, and
		// is cheaper to always allow for than to predict.
		markerCol = 1 + gap
		// display-popup spends a row and a column on each side drawing a border,
		// so the interior is two smaller than what -w and -h ask for.
		border = 2
		// The picker's own prompt line, which is what sets the floor on a
		// repository with one short slug in it.
		promptCol = len("select 1-nn (Esc to cancel): ")
	)

	slugCol, windowCol := len("SLUG"), len("WINDOW")
	for _, r := range rows {
		slugCol = max(slugCol, len(slugCell(r)))
		windowCol = max(windowCol, len(windowCell(r.window, "")))
	}
	// The AGENT column, which worktreeTable adds only when some window carries a
	// signaled state — so it is measured from the same data, and contributes
	// nothing when the table would not show it.
	agentCol := 0
	for _, r := range rows {
		if state := r.window.State; state != "" {
			agentCol = max(agentCol, gap+max(len("AGENT"), len(state)))
		}
	}
	// The "n) " the picker puts in front of every row, and the same indent it
	// gives the header.
	indexCol := len(strconv.Itoa(len(rows))) + 2

	width = indexCol + markerCol + slugCol + gap + statusCol + gap + divergenceCol + gap + windowCol + agentCol
	width = max(width, promptCol) + border

	// A header, a row each, a blank line, and the prompt.
	height = 1 + len(rows) + 1 + 1 + border
	return width, height
}

// worktreeJSON is the machine-readable form of one worktree.
//
// Ahead and Behind are pointers so that an impossible comparison serializes as
// null rather than as 0, which would claim the branch is level with its base.
type worktreeJSON struct {
	Slug string `json:"slug"`

	// Base marks the main checkout, which is in this listing for the same reason
	// it is in the table but is not one of the worktrees: it has no slug, and
	// `rm` and `prune` cannot name it. A consumer deciding what to tear down —
	// an agent reading this to work out where a ticket should go — needs the
	// distinction spelled out rather than inferred from an empty slug.
	Base bool `json:"base"`

	// Scratch marks a scratch session: a second agent session standing on the
	// base checkout, listed under the base row. Its slug is the name it was
	// opened under — what send, close and resume take — and no worktree answers
	// to it, so rm and prune cannot name it either. Its dir is the main
	// checkout's, its branch is empty and its divergence null, since it has no
	// branch of its own to compare; the base row already says where that
	// checkout stands. Its window fields are empty when it is a recorded session
	// whose window a restart took, as a worktree's are when its window is
	// closed — resume and restore reopen it. Spelled out for the reason Base is:
	// a consumer reading this to decide where work goes or what to tear down is
	// never handed one by mistake.
	Scratch bool `json:"scratch"`

	Dir        string `json:"dir"`
	Branch     string `json:"branch"`
	Status     string `json:"status"`
	Ahead      *int   `json:"ahead"`
	Behind     *int   `json:"behind"`
	DirtyFiles int    `json:"dirty_files"`
	Unpushed   int    `json:"unpushed"`

	// The open window, in three fields rather than one: the name is what a human
	// reads, the id is what `tmux kill-window -t` takes, and the session is what
	// `tmux attach -t` takes. All three are empty when no window is open.
	Window        string `json:"window"`
	WindowID      string `json:"window_id"`
	WindowSession string `json:"window_session"`

	// WindowIsCurrent marks the window this command is running in, which a
	// consumer deciding what to close needs and can work out no other way: it
	// is the one window whose closing ends the session it is reporting from,
	// and the one an agent must never take down before it has finished
	// answering. False outside tmux, where there is no such window, and false
	// when no window is open on the worktree at all.
	//
	// Reported rather than left to the caller because the alternative is a
	// second command and a comparison — `tmux display-message -p
	// '#{window_id}'` against window_id — which is a fact treewright already
	// has and a shell-out an agent can get wrong.
	WindowIsCurrent bool `json:"window_is_current"`

	// WindowLastInSession says that closing the window would end its session
	// with it, moving an attached client elsewhere or detaching it. False when
	// no window is open, and false for a window with company.
	WindowLastInSession bool `json:"window_last_in_session"`

	// WindowYielded says the agent in the window has run `treewright yield`
	// since it was last handed work: nothing in the window would be lost to
	// closing it, which is what `close` from the base window waits for. It is
	// how an agent that asked through `send`, which has no reply, reads the
	// answer. False when no window is open.
	WindowYielded bool `json:"window_yielded"`

	// AgentState is the state the window shows its agent in, from what that
	// agent last said via `signal`: working, waiting, or done — except that a
	// done reads waiting while AgentHold is set, the agent having ended its turn
	// blocked on the person. Empty like the window fields when no window is
	// open — and when one is open but nothing has ever signaled, since an
	// option never set is not an answer.
	AgentState string `json:"agent_state"`

	// AgentName is the name the agent in the window answers to — the address
	// an agent with messaging of its own sends to, rather than typing at the
	// window. Read off the window, where treewright recorded it as the agent
	// was launched under it, and so empty wherever treewright gave the agent
	// none: no window open, a command template with no {name}, an agent whose
	// window predates names, or one that has died and left its window held
	// open. Empty means `send` is the way to it.
	//
	// Reported rather than left for a consumer to build from the repository's
	// name and the slug, for the reason window_is_current is: the scheme is a
	// fact treewright has, and a name built by hand is right only until the
	// first window it does not describe — which is every window opened before
	// the scheme, for as long as it stays open.
	AgentName string `json:"agent_name"`

	// AgentHold is set while the agent in the window has a command queued for
	// the person with `cmdq add`, to a line saying so, and empty otherwise. It
	// is what tells a reader that a waiting is the queue's to answer rather
	// than the window's: the person is owed a look at the list, not at the
	// agent. That it is set is the promise; the line is prose.
	AgentHold string `json:"agent_hold"`
}

// worktreesJSON renders the listing. current is the window the caller is
// running in, from tmux.CurrentWindow — passed in rather than asked for here so
// that one invocation asks the server once, and so a test can say where it is
// standing without a client to be standing in.
func worktreesJSON(rows []row, current string) []worktreeJSON {
	out := make([]worktreeJSON, 0, len(rows))
	for _, r := range rows {
		w := r.window
		status, slug := string(r.Status), r.Slug
		if r.scratch {
			status, slug = scratchStatus, w.Scratch
		}
		entry := worktreeJSON{
			Slug:          slug,
			Base:          r.Status == git.StatusBase,
			Scratch:       r.scratch,
			Dir:           r.Dir,
			Branch:        r.Branch,
			Status:        status,
			DirtyFiles:    r.DirtyFiles,
			Unpushed:      r.Unpushed,
			Window:        w.Name,
			WindowID:      w.ID,
			WindowSession: w.Session,
			AgentState:    w.State,
			AgentName:     w.Agent,
			AgentHold:     w.Hold,
			// The empty id has to be excluded explicitly: outside tmux current
			// is empty too, and every row with no window open would otherwise
			// come back as the caller's own.
			WindowIsCurrent:     w.ID != "" && w.ID == current,
			WindowLastInSession: w.LastInSession(),
			WindowYielded:       w.Yielded,
		}
		if r.Compared {
			ahead, behind := r.Ahead, r.Behind
			entry.Ahead, entry.Behind = &ahead, &behind
		}
		out = append(out, entry)
	}
	return out
}

// writeJSON emits indented JSON with a trailing newline, so output reads well in
// a terminal and still parses.
func writeJSON(env *Env, v any) error {
	encoded, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(env.Stdout, string(encoded))
	return nil
}

// parseArgs splits args into recognized flags and positional values, rejecting
// unknown flags and more positionals than the command accepts.
//
// Flags are accepted in any position, so `treewright rm slug -f` and `treewright rm -f
// slug` both work. Go's flag package stops at the first non-flag argument and
// would read the former's -f as a positional, which is why this is hand-rolled.
//
// A flag in flags is a switch and takes no value; one in values takes the next
// argument, or the text after an "=". Both spellings are accepted because both
// are what people type: --resume-key T and --resume-key=T.
func parseArgs(cmd string, args []string, flags map[string]*bool, values map[string]*string, maxPositional int) ([]string, error) {
	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" {
			positional = append(positional, a)
			continue
		}

		// "--key=value" is split here so the two spellings meet at the same place.
		name, inline, joined := strings.Cut(a, "=")
		if target, ok := flags[name]; ok {
			if joined {
				return nil, usageErrorf(cmd, "flag %q takes no value", name)
			}
			*target = true
			continue
		}
		target, ok := values[name]
		if !ok {
			return nil, usageErrorf(cmd, "unknown flag %q", name)
		}
		if joined {
			*target = inline
			continue
		}
		// A flag consuming the next argument must not swallow another flag: that
		// turns a forgotten value into a silently mis-parsed command line rather
		// than into a message about the value being missing.
		if i+1 >= len(args) || (strings.HasPrefix(args[i+1], "-") && args[i+1] != "-") {
			return nil, usageErrorf(cmd, "flag %q needs a value", name)
		}
		i++
		*target = args[i]
	}
	if len(positional) > maxPositional {
		// Silently dropping an argument hides a typo: a slug with a stray space
		// in it would look as though it had simply been accepted.
		return nil, usageErrorf(cmd, "unexpected argument %q", positional[maxPositional])
	}
	return positional, nil
}

// at returns the nth positional argument, or "" when absent.
func at(positional []string, n int) string {
	if n < len(positional) {
		return positional[n]
	}
	return ""
}

// splitPrefix resolves what the user typed into the branch prefix it names and
// the slug that remains, reporting the split rather than applying it silently.
//
// What the report says depends on what the split meant. With one prefix
// configured, typing it is redundant — the branch gets it either way — so this is
// a correction, and reads as one. With several, typing it is how you choose, and
// all that needs saying is which part was read as the name: the line that follows
// on `new` ("creating branch feature/eng-1 off origin/main") already shows the
// choice itself.
func splitPrefix(env *Env, cfg *config.Config, typed string) (prefix, slug string) {
	prefix, slug, matched := cfg.SplitPrefix(typed)
	switch {
	case !matched:
	case len(cfg.Prefixes()) == 1:
		// What was done, then why it was done, rather than one sentence with the
		// result of it in a parenthesis at the end: the slug that survived is the
		// part the user has to recognize, and it was the last thing on the line.
		env.progressf("stripped the %q prefix from the slug, leaving %q\nthe branch gets the prefix automatically",
			prefix, slug)
	default:
		env.progressf("%q reads as branch prefix %q and slug %q", typed, prefix, slug)
	}
	return prefix, slug
}

// prefixList names the configured branch prefixes, for an error that has to say
// what the choices are.
//
// Quoted, because an empty prefix is a legitimate entry — a repo where some
// branches are namespaced and some are not lists "" among the rest — and it would
// otherwise render as a gap between two commas.
func prefixList(cfg *config.Config) string {
	quoted := make([]string, 0, len(cfg.Prefixes()))
	for _, p := range cfg.Prefixes() {
		quoted = append(quoted, strconv.Quote(p))
	}
	return strings.Join(quoted, ", ")
}

// slugsOf lists worktree slugs, for naming the alternatives in an error. A
// slice rather than a joined string, because what an error does with them is
// set them out one per line: a repository with a dozen worktrees is exactly the
// one where a reader has to find a name in the list.
func slugsOf(worktrees []git.Worktree) []string {
	slugs := make([]string, 0, len(worktrees))
	for _, wt := range worktrees {
		slugs = append(slugs, wt.Slug)
	}
	return slugs
}

// resolveSlug turns what the user typed into the worktree they meant.
//
// An exact slug always wins. Failing that an unambiguous prefix is accepted,
// because a slug carries both a ticket key and a description —
// "eng-2351-checkout-summary-redesign" — while people refer to that work as
// "eng-2351". The expansion is reported rather than applied silently, since the
// caller may be about to delete what it resolved to.
//
// An ambiguous prefix is an error listing the candidates: guessing among them
// would eventually guess wrong on a command that destroys something.
//
// The config is here for the messages rather than for the resolution: what a
// miss has to name is the repository it looked in and a command to type, and
// both of those are the config's — the same slug exists in two repositories as
// a matter of course, so "no worktree eng-1" without a repository beside it
// answers a question nobody asked.
func resolveSlug(env *Env, cfg *config.Config, managed []git.Worktree, want string) (git.Worktree, error) {
	var prefixed []git.Worktree
	for _, wt := range managed {
		if wt.Slug == want {
			return wt, nil
		}
		if strings.HasPrefix(wt.Slug, want) {
			prefixed = append(prefixed, wt)
		}
	}

	switch len(prefixed) {
	case 1:
		env.progressf("%s matches worktree %s", want, prefixed[0].Slug)
		return prefixed[0], nil
	case 0:
		// A repository with no worktrees at all gets its own sentence. The list
		// form would render "have:" with silence under it — asLines contributes
		// nothing for an empty slice, which is right for a list and wrong for a
		// line that promised one — and what the reader needs is not the empty
		// set but the way to a non-empty one.
		if len(managed) == 0 {
			return git.Worktree{}, fmt.Errorf("no worktree %q — %s has no worktrees at all\nstart one with %s",
				want, cfg.Name, hint(env, cfg, "new", want))
		}
		return git.Worktree{}, fmt.Errorf("no worktree %q in %s\nhave:%s",
			want, cfg.Name, asLines(slugsOf(managed)))
	default:
		return git.Worktree{}, fmt.Errorf("%q matches %d worktrees — name one exactly:%s",
			want, len(prefixed), asLines(slugsOf(prefixed)))
	}
}
