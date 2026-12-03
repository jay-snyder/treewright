package reviews

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The spacing of automatic refreshes, which is measured from when the last one
// started, whatever became of it.
//
// MaxAge is the gap after a refresh that worked. It is the floor on how often
// GitHub is asked, whatever number of status lines are drawing the pill: tmux
// runs the segment every status-interval for every attached client, and a query
// per redraw would be a rate limit within the hour.
//
// After a failure the gap doubles with each one in a row — five minutes, ten,
// twenty, forty — and never passes MaxWait. A failure GitHub said was a rate
// limit doubles from RateLimitedWait instead. Measuring from the start rather
// than from a success is the point: a success is the one outcome a refresh
// cannot count on, and spacing successes alone is what turned one failure into
// a search every few seconds, until GitHub's secondary rate limit refused them.
// See "Spacing the refreshes" in docs/plugins.md.
const (
	MaxAge  = 5 * time.Minute
	MaxWait = time.Hour
	// RateLimitedWait is a guess, made long on purpose. gh's sentence about a
	// limit does not carry GitHub's Retry-After, so how long the limit lasts is
	// not known here; GitHub's own message says "a few minutes", and every
	// request made while it holds can extend it. Half an hour waits that out
	// several times over, and costs a pill half an hour behind — which the
	// picker says, and `reviews refresh` overrides for a person who wants it
	// now. A second limit in a row doubles it to MaxWait.
	RateLimitedWait = 30 * time.Minute
)

// lockStaleAfter is how long a refresh may hold the lock before the next one
// breaks it. A refresh is a single gh call given far less than this, so a lock
// older than it belongs to one that was killed halfway — and left in place it
// would wedge every refresh after it for good.
const lockStaleAfter = 2 * time.Minute

// File names inside the cache directory. The format of each is the plugin's
// own business and promised to nobody; they are named here once so the reader
// and the writer cannot disagree.
const (
	cacheFile  = "pulls.json"
	lockDir    = "refresh.lock"
	recordFile = "refresh.json"
	// formerFailureFile is where the 0.7 releases kept the last failure, as
	// bare text. Nothing reads it; the first record written removes it, so a
	// failure from before an upgrade is not left lying beside the record that
	// replaced it.
	formerFailureFile = "refresh-failed"
)

// Dir is the cache directory: ${XDG_CACHE_HOME:-~/.cache}/treewright/reviews.
//
// The XDG default on macOS too, where the platform's own answer would be
// ~/Library/Caches. Somebody removing treewright looks for what it left beside
// ~/.config/treewright, where the registry is, and a second convention for one
// plugin's cache is a second place to forget. See docs/plugins.md.
func Dir() string {
	base := os.Getenv("XDG_CACHE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return filepath.Join(".cache", "treewright", "reviews")
		}
		base = filepath.Join(home, ".cache")
	}
	return filepath.Join(base, "treewright", "reviews")
}

// Cache is what the last successful refresh found.
type Cache struct {
	Fetched time.Time `json:"fetched"`
	Pulls   []Pull    `json:"pulls"`
}

// Load reads the cache in dir. A cache that is missing or unreadable is the
// empty one — never fetched, and so due for a refresh — because every reader
// would otherwise have to treat the two the same way by hand, and the status
// line has nowhere to report either.
func Load(dir string) Cache {
	data, err := os.ReadFile(filepath.Join(dir, cacheFile))
	if err != nil {
		return Cache{}
	}
	var c Cache
	if err := json.Unmarshal(data, &c); err != nil {
		return Cache{}
	}
	return c
}

// Exists reports whether the plugin has ever written its directory: whether
// anybody placed the pill, bound the key or typed the command. It is how
// doctor tells a plugin in use from one nobody opted into, without asking tmux
// or GitHub anything.
func Exists(dir string) bool {
	info, err := os.Stat(dir)
	return err == nil && info.IsDir()
}

// Save writes the cache, whole or not at all: to a temporary file in the same
// directory, renamed over the old one. A reader in the middle of a status-line
// redraw sees the old list or the new one, never half of either.
func Save(dir string, c Cache) error { return writeJSON(dir, cacheFile, c) }

func writeJSON(dir, name string, v any) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, name+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}

// Record is what the refreshes so far leave for the next one: when the last
// started, and how many in a row have failed, ending with it. Every refresh
// writes it — as it starts, and again when it knows how it went — and the
// automatic ones read it to decide whether they may start at all.
//
// The start is recorded, rather than only the outcome, so that a refresh that
// never reports one still counts: one killed halfway, or still out asking when
// its lock went stale, would otherwise leave the next status-line redraw
// believing nothing had been tried.
//
// The failure is kept for the picker and doctor to report, too: nothing waits
// for a refresh the status line started, so without this its failure would be
// invisible — a pill that simply stops changing.
type Record struct {
	// Started is when the last refresh began, whatever became of it.
	Started time.Time `json:"started"`
	// Failures is how many refreshes in a row have failed, ending with the
	// last one: zero once one has worked.
	Failures int `json:"failures,omitempty"`
	// Failed is when the last failure was recorded, and Why is what it said.
	Failed time.Time `json:"failed,omitzero"`
	Why    string    `json:"why,omitempty"`
	// RateLimited is whether GitHub said the last failure was a rate limit.
	RateLimited bool `json:"rate_limited,omitempty"`
}

// LoadRecord reads the record in dir. One that is missing or unreadable is the
// empty record — nothing started, nothing failed — for the reason Load treats
// a cache that way, and the gap after the last success is still kept by the
// cache's own time: see Next.
func LoadRecord(dir string) Record {
	data, err := os.ReadFile(filepath.Join(dir, recordFile))
	if err != nil {
		return Record{}
	}
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return Record{}
	}
	return r
}

// SaveRecord writes the record, whole or not at all, as Save writes the cache.
func SaveRecord(dir string, r Record) error {
	if err := writeJSON(dir, recordFile, r); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(dir, formerFailureFile))
	return nil
}

// Failing reports whether the last refresh failed.
func (r Record) Failing() bool { return r.Failures > 0 }

// Wait is how long after the last refresh started the next automatic one
// waits: MaxAge after one that worked, then doubling from MaxAge — or from
// RateLimitedWait when GitHub said it was a rate limit — with each failure in a
// row, to no more than MaxWait.
func (r Record) Wait() time.Duration {
	if !r.Failing() {
		return MaxAge
	}
	wait := MaxAge
	if r.RateLimited {
		wait = RateLimitedWait
	}
	// Doubled a step at a time rather than shifted by the count, which a
	// long enough run of failures would overflow.
	for range r.Failures - 1 {
		if wait >= MaxWait {
			break
		}
		wait *= 2
	}
	return min(wait, MaxWait)
}

// Next is when the next automatic refresh is due: Wait after the last one
// started, or after fetched — the cache's own time — when that is later, as it
// is for a cache written before there was a record to keep. The zero time is
// a refresh due at once, there having been none.
func (r Record) Next(fetched time.Time) time.Time {
	last := r.Started
	if fetched.After(last) {
		last = fetched
	}
	if last.IsZero() {
		return time.Time{}
	}
	return last.Add(r.Wait())
}

// Due reports whether an automatic refresh may start at now.
func (r Record) Due(fetched, now time.Time) bool { return !now.Before(r.Next(fetched)) }

// RecordStart notes that a refresh is starting, before it asks GitHub
// anything, keeping the failures before it.
func RecordStart(dir string, now time.Time) error {
	r := LoadRecord(dir)
	r.Started = now
	return SaveRecord(dir, r)
}

// RecordFailure notes what stopped the refresh that is ending, one more in the
// run of failures the next is spaced by.
func RecordFailure(dir, why string, now time.Time) error {
	r := LoadRecord(dir)
	r.Failures++
	r.Failed = now
	r.Why = strings.TrimSpace(why)
	r.RateLimited = RateLimited(why)
	return SaveRecord(dir, r)
}

// RecordSuccess ends the run of failures, once a refresh has worked: the next
// is MaxAge away again, and there is no failure left to report.
func RecordSuccess(dir string) error {
	r := LoadRecord(dir)
	return SaveRecord(dir, Record{Started: r.Started})
}

// RateLimited reports whether a failure's text says GitHub refused the request
// for the rate it was asked at: a 429, or a 403 naming a rate limit — the
// primary one, the secondary one, or GraphQL's RATE_LIMITED — or the abuse
// detection that GitHub called the secondary limit before it was renamed.
//
// The text, because the text is all there is: gh reports a failed call as a
// sentence on stderr and an exit status of 1, whatever the HTTP status was.
// Hyphens and underscores are read as spaces so "rate-limited" and
// RATE_LIMITED match too.
func RateLimited(why string) bool {
	text := strings.NewReplacer("-", " ", "_", " ").Replace(strings.ToLower(why))
	return strings.Contains(text, "rate limit") ||
		strings.Contains(text, "http 429") ||
		strings.Contains(text, "abuse detection")
}

// ErrLocked reports that another refresh is already running.
var ErrLocked = errors.New("another refresh is already running")

// Lock takes the refresh lock, returning the function that releases it.
//
// A directory rather than a file, because creating one either succeeds or
// fails as a single step on every filesystem, where a lock file needs an
// O_EXCL that some network filesystems do not honor. A lock older than
// lockStaleAfter belongs to a refresh that was killed, and is broken.
func Lock(dir string) (release func(), err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, lockDir)
	if err := os.Mkdir(path, 0o755); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		info, statErr := os.Stat(path)
		if statErr == nil && time.Since(info.ModTime()) < lockStaleAfter {
			return nil, ErrLocked
		}
		// Removed and taken again rather than taken over in place, so that two
		// refreshes breaking the same stale lock at once cannot both win: the
		// second Mkdir fails exactly as an ordinary contended one does.
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, ErrLocked
		}
		if err := os.Mkdir(path, 0o755); err != nil {
			return nil, ErrLocked
		}
	}
	return func() { _ = os.Remove(path) }, nil
}

// Locked reports whether a refresh is running now, so a reader does not start
// a second one only for it to find the lock taken.
func Locked(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, lockDir))
	return err == nil && time.Since(info.ModTime()) < lockStaleAfter
}
