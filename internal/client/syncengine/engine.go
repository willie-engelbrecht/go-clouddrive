// Package syncengine keeps a local folder and a server space in sync.
//
// Local changes are found by a file watcher (plus periodic full scans) and
// reconciled against a local index of the last synced state. Remote changes
// are fetched from the server's change feed when the WebSocket announces
// them (plus periodic polls). Work is queued and run by parallel upload and
// download workers.
package syncengine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go-clouddrive/internal/client/apiclient"
	"go-clouddrive/internal/client/cloudfiles"
	"go-clouddrive/internal/client/state"
	"go-clouddrive/internal/client/stats"
	"go-clouddrive/internal/shared/gcrypto"
)

type State int

const (
	Synced State = iota
	Syncing
	Paused
	Offline
	Error
)

func (s State) String() string {
	return [...]string{"Up to date", "Syncing", "Paused", "Offline", "Error"}[s]
}

type Status struct {
	State     State
	Queued    int      // waiting transfers and checks
	Running   int      // in progress
	Active    []string // paths in progress
	LastError string
	Online    bool
	// Reencrypting is set while files move to a new encryption key.
	Reencrypting bool
}

// SpaceConfig is a space to sync and its unwrapped keys.
type SpaceConfig struct {
	ID         int64
	Name       string
	Kind       string
	Keys       map[int64][]byte // space key by version
	KeyVersion int64            // the version new uploads use
	ReadOnly   bool
	Vault      bool // locked while Keys is empty: its files are then removed from this device
}

type Options struct {
	Root            string // local sync folder
	API             *apiclient.Client
	State           *state.DB
	Stats           *stats.Stats
	Spaces          []SpaceConfig
	Excluded        []string // top-level folders of the personal space not synced here
	UploadWorkers   int
	DownloadWorkers int
	DeviceName      string
	Paused          bool
	Logger          *slog.Logger
	OnStatus        func(Status) // called (throttled) when the status changes
	OnUnauthorized  func()       // the server rejected the session (revoked)
	OnSpaces        func()       // the user's list of spaces may have changed

	// WriteShortcut, if set, writes a file at path (an extension is added)
	// that asks for the vault's password when opened; it returns its name.
	WriteShortcut func(path string, vault int64) (string, error)
}

type Engine struct {
	api    *apiclient.Client
	st     *state.DB
	stats  *stats.Stats
	device string
	log    *slog.Logger
	spaces []*space
	// shortcuts are the files standing in for locked vaults.
	shortcuts []string
	q         *queue
	locks     *keyLocks
	opts      Options
	cf        *cloudfiles.Provider // Explorer status icons; nil when unavailable
	ran       atomic.Int64         // operations run so far; statusLoop marks the tree after new ones

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu           sync.Mutex
	paused       bool
	online       bool
	reencrypting bool
	lastErr      string
	lastErrAt    time.Time
	dirty        map[*space]map[string]bool
	dirtyKick    chan struct{}
	statusKick   chan struct{}
}

// New prepares an engine; Start runs it.
func New(o Options) (*Engine, error) {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.UploadWorkers < 1 {
		o.UploadWorkers = 4
	}
	if o.DownloadWorkers < 1 {
		o.DownloadWorkers = 4
	}
	root, err := filepath.Abs(o.Root)
	if err != nil {
		return nil, err
	}
	e := &Engine{api: o.API, st: o.State, stats: o.Stats, device: o.DeviceName, log: o.Logger, locks: newKeyLocks(),
		opts: o, paused: o.Paused, dirty: map[*space]map[string]bool{},
		dirtyKick: make(chan struct{}, 1), statusKick: make(chan struct{}, 1)}
	e.q = newQueue(e.kickStatus, e.queued)
	e.q.paused = o.Paused

	// The index belongs to one sync folder; if the folder changed, start over.
	if prev := e.st.GetMeta("root"); prev != "" && prev != root {
		e.log.Warn("sync folder changed, rebuilding index", "old", prev, "new", root)
		for id, rel := range mountsOf(e.st) {
			if isVaultMount(rel) { // never leave readable copies behind
				e.clearVault(id, filepath.Join(prev, filepath.FromSlash(rel)))
			}
		}
		if err := e.st.Reset(); err != nil {
			return nil, err
		}
	}
	var personal *space
	var shared, locked []*space
	listed := map[int64]bool{}
	for _, sc := range o.Spaces {
		listed[sc.ID] = true
		kv := kvOf(sc.KeyVersion)
		if sc.Vault && len(sc.Keys[kv]) != gcrypto.KeySize {
			locked = append(locked, &space{id: sc.ID, name: sc.Name, vault: true})
			continue
		}
		if len(sc.Keys[kv]) != gcrypto.KeySize {
			if sc.Kind != "personal" {
				// A shared folder whose key has not reached us yet.
				e.log.Warn("no key yet for shared folder", "name", sc.Name)
				continue
			}
			return nil, fmt.Errorf("no encryption key for space %q", sc.Name)
		}
		sp := &space{id: sc.ID, name: sc.Name, root: root, keys: sc.Keys, kv: kv,
			readOnly: sc.ReadOnly, vault: sc.Vault, trigger: make(chan struct{}, 1)}
		if sc.Kind == "personal" {
			personal = sp
		} else {
			shared = append(shared, sp)
		}
	}
	if personal == nil {
		return nil, errors.New("no space to sync")
	}
	if err := e.prepareRoot(root, personal); err != nil {
		return nil, err
	}
	e.arrangeSpaces(root, personal, shared, locked, listed, o.Excluded)
	e.spaces = append([]*space{personal}, shared...)
	for _, sp := range e.spaces {
		e.loadRules(sp)
	}
	return e, e.st.SetMeta("root", root)
}

// prepareRoot creates the sync folder on first use. If the index says files
// were synced but the folder is gone (e.g. an unplugged drive), it refuses
// to start rather than deleting everything on the server.
func (e *Engine) prepareRoot(root string, personal *space) error {
	fi, err := os.Stat(root)
	if err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("sync folder %s is not a folder", root)
		}
		os.RemoveAll(filepath.Join(root, TmpDirName))
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if f, d := e.st.Count(personal.id); f+d > 0 {
		return fmt.Errorf("sync folder %s is missing; reconnect it, or sign out and in again to start fresh", root)
	}
	return os.MkdirAll(root, 0o755)
}

// Root returns the local sync folder.
func (e *Engine) Root() string { return e.spaces[0].root }

// Start runs the engine until Stop is called.
func (e *Engine) Start() {
	e.ctx, e.cancel = context.WithCancel(context.Background())
	if cloudfiles.Supported {
		// Works once the UI registered the folder as a sync root.
		if cf, err := cloudfiles.Connect(e.Root()); err != nil {
			e.log.Info("no sync status in Explorer", "err", err)
		} else {
			e.cf = cf
		}
	}
	for i := 0; i < e.opts.UploadWorkers; i++ {
		e.goLoop(func() { e.worker(opPush) })
	}
	for i := 0; i < e.opts.DownloadWorkers; i++ {
		e.goLoop(func() { e.worker(opPull) })
	}
	firstPull := make(chan struct{})
	var once sync.Once
	for _, sp := range e.spaces {
		e.goLoop(func() { e.pullLoop(sp, func() { once.Do(func() { close(firstPull) }) }) })
		e.requestPull(sp)
	}
	e.goLoop(e.eventsLoop)
	e.goLoop(e.pingLoop)
	e.goLoop(e.statusLoop)
	e.goLoop(e.reencryptLoop)
	e.goLoop(e.compressLoop)
	e.goLoop(func() {
		// Scan the local folder once the server's state is known, so
		// files that exist on both sides are matched, not conflicted.
		select {
		case <-firstPull:
		case <-time.After(30 * time.Second):
		case <-e.ctx.Done():
			return
		}
		e.watchLoop()
	})
	e.kickStatus()
}

func (e *Engine) goLoop(f func()) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		f()
	}()
}

// Stop ends all activity and waits for running transfers to finish or
// abort.
func (e *Engine) Stop() {
	if e.cancel == nil {
		return
	}
	e.cancel()
	e.q.close()
	e.wg.Wait()
	e.cancel = nil
	if e.cf != nil {
		e.cf.Close()
		e.cf = nil
	}
}

func (e *Engine) SetPaused(p bool) {
	e.mu.Lock()
	e.paused = p
	e.mu.Unlock()
	e.q.setPaused(p)
	if !p {
		for _, sp := range e.spaces {
			e.requestPull(sp)
		}
	}
}

// RescanNow schedules a full local scan and a remote check.
func (e *Engine) RescanNow() {
	for _, sp := range e.spaces {
		e.markDirty(sp, "")
		e.requestPull(sp)
	}
}

func (e *Engine) requestPull(sp *space) {
	select {
	case sp.trigger <- struct{}{}:
	default:
	}
}

// ---- workers ----

func (e *Engine) worker(kind opKind) {
	for {
		o := e.q.next(kind)
		if o == nil {
			return
		}
		e.run(o)
		e.q.finished(o)
	}
}

func (e *Engine) run(o *op) {
	defer e.ran.Add(1)
	name := o.sp.show(o.path)
	unlock := e.locks.lock(o.sp.lockKey(o.path))
	var err error
	if o.kind == opPush {
		err = e.push(o)
	} else {
		err = e.pull(o)
	}
	if err == nil {
		e.settled(o.sp, o.path)
	}
	unlock()

	var local errLocal
	switch {
	case err == nil:
		o.finish(true)
	case e.ctx.Err() != nil:
		o.finish(false)
	case errors.Is(err, errBusy):
		o.attempts++
		if o.attempts > 1800 { // ~30 minutes of a file staying busy
			e.setError(fmt.Errorf("%s stays in use, skipped", name))
			o.finish(true)
			return
		}
		e.q.retry(o, time.Second)
	case errors.As(err, &local):
		e.log.Warn("skipped", "path", name, "err", o.sp.hide(err))
		e.setError(fmt.Errorf("%s: %v", name, o.sp.hide(local.error)))
		o.finish(true) // retrying will not help; do not block the cursor
	case apiclient.IsTransient(err) && o.attempts < 6:
		o.attempts++
		delay := time.Duration(1<<o.attempts) * time.Second
		e.log.Info("retrying", "path", name, "err", o.sp.hide(err), "in", delay)
		e.q.retry(o, delay)
	default:
		e.log.Error("sync failed", "path", name, "err", o.sp.hide(err))
		e.setError(fmt.Errorf("%s: %v", name, o.sp.hide(err)))
		o.finish(false)
	}
}

// ---- remote changes ----

func (e *Engine) pullLoop(sp *space, firstDone func()) {
	poll := time.NewTicker(60 * time.Second)
	defer poll.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-sp.trigger:
		case <-poll.C:
		}
		e.pullOnce(sp)
		firstDone()
	}
}

// pullOnce applies all server changes after the stored cursor. The cursor
// only advances once every change of a page was applied.
func (e *Engine) pullOnce(sp *space) {
	for e.ctx.Err() == nil {
		if !e.ensureRoot(sp) {
			e.setError(fmt.Errorf("sync folder %s is missing", sp.root))
			return
		}
		if sp.rewind.Swap(false) {
			e.st.SetCursor(sp.id, 0)
		}
		cursor := e.st.Cursor(sp.id)
		resp, err := e.api.Changes(e.ctx, sp.id, cursor)
		if err != nil {
			if e.ctx.Err() == nil {
				e.log.Warn("fetch changes", "err", err)
				e.setOnline(false)
				if apiclient.StatusOf(err) == http.StatusUnauthorized && e.opts.OnUnauthorized != nil {
					go e.opts.OnUnauthorized()
				}
				if apiclient.StatusOf(err) == http.StatusNotFound {
					e.spacesChanged() // no longer a member
				}
			}
			return
		}
		e.setOnline(true)
		var wg sync.WaitGroup
		var mu sync.Mutex
		failed := false
		for _, en := range resp.Entries {
			wg.Add(1)
			size := en.Size
			if en.Deleted || en.IsDir {
				size = -1 // metadata first
			}
			e.q.add(&op{kind: opPull, sp: sp, path: en.Path, entry: en, size: size, done: []func(bool){func(ok bool) {
				if !ok {
					mu.Lock()
					failed = true
					mu.Unlock()
				}
				wg.Done()
			}}})
		}
		wg.Wait()
		if failed || e.ctx.Err() != nil {
			return // retried on the next trigger or poll
		}
		if resp.Seq != cursor {
			e.st.SetCursor(sp.id, resp.Seq)
		}
		if !resp.HasMore {
			return
		}
	}
}

// eventsLoop keeps the WebSocket connected and turns events into pulls.
func (e *Engine) eventsLoop() {
	backoff := time.Second
	for e.ctx.Err() == nil {
		ch, err := e.api.Events(e.ctx)
		if err != nil {
			if e.ctx.Err() != nil {
				return
			}
			e.log.Warn("events connect", "err", err)
			e.setOnline(false)
			select {
			case <-e.ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 60*time.Second)
			continue
		}
		backoff = time.Second
		e.setOnline(true)
		for _, sp := range e.spaces {
			e.requestPull(sp) // catch up on anything missed while offline
		}
		e.spacesChanged()
		for ev := range ch {
			if ev.Type == "spaces" {
				e.spacesChanged()
			}
			for _, sp := range e.spaces {
				if sp.id == ev.SpaceID {
					e.requestPull(sp)
				}
			}
		}
		if e.ctx.Err() == nil {
			e.log.Info("events connection closed; reconnecting")
			e.setOnline(false)
		}
	}
}

func (e *Engine) spacesChanged() {
	if e.opts.OnSpaces != nil {
		go e.opts.OnSpaces() // may restart this engine
	}
}

// Locate finds the space and path of a local file.
func (e *Engine) Locate(abs string) (space int64, rel string, ok bool) {
	for _, sp := range e.spaces {
		if rel, ok := sp.rel(abs); ok && rel != "" && !sp.skip(rel) {
			return sp.id, rel, true
		}
	}
	return 0, "", false
}

func (e *Engine) pingLoop() {
	t := time.NewTicker(2 * time.Second) // frequent enough for a live latency chart
	defer t.Stop()
	failed := false
	for {
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		rtt, err := e.api.Ping(ctx)
		cancel()
		switch {
		case err != nil:
			failed = true
		case failed:
			// The first answer after the server was unreachable (e.g. it
			// restarted) is slow for reasons other than the connection:
			// leave it out of the latency chart.
			failed = false
		default:
			e.stats.Latency.Add(time.Now(), float64(rtt.Microseconds())/1000)
		}
		select {
		case <-e.ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ---- local changes ----

func (e *Engine) markDirty(sp *space, rel string) {
	e.mu.Lock()
	if e.dirty[sp] == nil {
		e.dirty[sp] = map[string]bool{}
	}
	e.dirty[sp][rel] = true
	e.mu.Unlock()
	select {
	case e.dirtyKick <- struct{}{}:
	default:
	}
}

// fsWatcher reports changed paths (absolute) below the sync roots.
type fsWatcher interface {
	Events() <-chan string
	Errors() <-chan error
	Close() error
}

// watchLoop watches the sync folders and reconciles changed paths after
// they settle (debounce), plus a full rescan every 5 minutes.
func (e *Engine) watchLoop() {
	var events <-chan string
	var errs <-chan error
	// Shared folders are inside the sync folder: one watch covers all.
	if w, err := newWatcher([]string{e.Root()}); err != nil {
		e.log.Error("file watcher unavailable, falling back to periodic scans", "err", err)
	} else {
		defer w.Close()
		events, errs = w.Events(), w.Errors()
	}
	for _, sp := range e.spaces {
		e.markDirty(sp, "")
	}
	rescan := time.NewTicker(5 * time.Minute)
	defer rescan.Stop()

	const quiet, maxWait = 1500 * time.Millisecond, 10 * time.Second
	var timer <-chan time.Time
	var firstDirty time.Time
	arm := func() {
		now := time.Now()
		if firstDirty.IsZero() {
			firstDirty = now
		}
		d := quiet
		if left := maxWait - now.Sub(firstDirty); left < d {
			d = max(left, 0)
		}
		timer = time.After(d)
	}
	for {
		select {
		case <-e.ctx.Done():
			return
		case name, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			e.onFSEvent(name)
		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			// Typically an event buffer overflow: rescan everything.
			e.log.Warn("file watcher", "err", err)
			for _, sp := range e.spaces {
				e.markDirty(sp, "")
			}
		case <-e.dirtyKick:
			arm()
		case <-rescan.C:
			for _, sp := range e.spaces {
				e.markDirty(sp, "")
			}
		case <-timer:
			timer, firstDirty = nil, time.Time{}
			e.flushDirty()
		}
	}
}

func (e *Engine) onFSEvent(name string) {
	for _, sp := range e.spaces {
		if rel, ok := sp.rel(name); ok && !sp.skip(rel) {
			e.markDirty(sp, rel)
			return
		}
	}
}

// flushDirty reconciles the changed paths collected since the last flush.
func (e *Engine) flushDirty() {
	e.mu.Lock()
	dirty := e.dirty
	e.dirty = map[*space]map[string]bool{}
	e.mu.Unlock()
	for sp, paths := range dirty {
		// A path's parent is included, so a rename (old name gone, new
		// name created) is seen as a whole and detected as a move.
		roots := map[string]bool{}
		if (paths[""] || paths[IgnoreFile]) && e.loadRules(sp) {
			paths = map[string]bool{"": true}
			e.requestPull(sp)
		}
		for p := range paths {
			if p == "" {
				roots = map[string]bool{"": true}
				break
			}
			roots[p] = true
		}
		e.reconcile(sp, topmost(roots))
	}
}

// ---- status ----

func (e *Engine) setOnline(on bool) {
	e.mu.Lock()
	changed := e.online != on
	e.online = on
	e.mu.Unlock()
	if changed {
		e.kickStatus()
	}
}

func (e *Engine) setError(err error) {
	e.mu.Lock()
	e.lastErr, e.lastErrAt = err.Error(), time.Now()
	e.mu.Unlock()
	e.kickStatus()
}

func (e *Engine) kickStatus() {
	select {
	case e.statusKick <- struct{}{}:
	default:
	}
}

// Status returns the current status.
func (e *Engine) Status() Status {
	queued, running, active := e.q.counts()
	e.mu.Lock()
	defer e.mu.Unlock()
	s := Status{Queued: queued, Running: running, Active: active, Online: e.online, LastError: e.lastErr, Reencrypting: e.reencrypting}
	switch {
	case e.paused:
		s.State = Paused
	case !e.online:
		s.State = Offline
	case queued+running > 0:
		s.State = Syncing
	case e.lastErr != "" && time.Since(e.lastErrAt) < 10*time.Minute:
		s.State = Error
	default:
		s.State = Synced
	}
	return s
}

func (e *Engine) statusLoop() {
	var last Status
	marked := int64(-1) // e.ran when the tree was last marked; -1 so the first idle moment marks it
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return
		case <-e.statusKick:
		case <-tick.C:
		}
		s := e.Status()
		if e.opts.OnStatus != nil && !sameStatus(s, last) {
			e.opts.OnStatus(s)
		}
		last = s
		// Mark the tree when idle after operations ran. Counting them (rather
		// than watching for busy -> idle) also catches work that started and
		// finished between two checks.
		if s.Queued+s.Running == 0 {
			if n := e.ran.Load(); n != marked {
				marked = n
				e.markAll()
			}
		}
		time.Sleep(250 * time.Millisecond) // throttle
	}
}

func sameStatus(a, b Status) bool {
	return a.State == b.State && a.Reencrypting == b.Reencrypting && a.Queued == b.Queued && a.Running == b.Running && a.LastError == b.LastError &&
		a.Online == b.Online && strings.Join(a.Active, "\x00") == strings.Join(b.Active, "\x00")
}

// ClearError forgets the last error (after the user saw it).
func (e *Engine) ClearError() {
	e.mu.Lock()
	e.lastErr = ""
	e.mu.Unlock()
	e.kickStatus()
}
