package syncengine

import (
	"container/heap"
	"fmt"
	"sort"
	"sync"
	"time"

	"go-clouddrive/internal/shared/proto"
)

type opKind int

const (
	opPush opKind = iota // make the server match the local path
	opPull               // make the local path match a server entry
)

// op is one unit of work. Pushes and pulls carry no decision: the worker
// re-reads local and index state when it runs, so stale ops are harmless.
type op struct {
	kind     opKind
	sp       *space
	path     string
	entry    proto.FileEntry // opPull
	size     int64           // for priority: small files first
	order    uint64          // FIFO among equal sizes
	attempts int
	done     []func(ok bool)
	index    int
}

func (o *op) key() string { return fmt.Sprintf("%d|%d|%s", o.kind, o.sp.id, o.path) }

func (o *op) finish(ok bool) {
	for _, f := range o.done {
		f(ok)
	}
	o.done = nil
}

type opHeap []*op

func (h opHeap) Len() int { return len(h) }
func (h opHeap) Less(i, j int) bool {
	if h[i].size != h[j].size {
		return h[i].size < h[j].size
	}
	return h[i].order < h[j].order
}
func (h opHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i]; h[i].index = i; h[j].index = j }
func (h *opHeap) Push(x any)   { o := x.(*op); o.index = len(*h); *h = append(*h, o) }
func (h *opHeap) Pop() any {
	old := *h
	o := old[len(old)-1]
	*h = old[:len(old)-1]
	o.index = -1
	return o
}

// queue holds pending uploads (pushes) and downloads (pulls) in two
// priority queues served by separate worker pools.
type queue struct {
	mu       sync.Mutex
	cond     *sync.Cond
	up, down opHeap
	pending  map[string]*op // queued, not yet started
	delayed  int            // ops waiting to be retried
	active   map[*op]bool
	paused   bool
	closed   bool
	order    uint64
	changed  func()
	added    func(*op) // called for each newly queued op
}

func newQueue(changed func(), added func(*op)) *queue {
	q := &queue{pending: map[string]*op{}, active: map[*op]bool{}, changed: changed, added: added}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// add queues o, merging it with an identical pending op.
func (q *queue) add(o *op) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		o.finish(false)
		return
	}
	if p, ok := q.pending[o.key()]; ok {
		if o.kind == opPull && o.entry.Version >= p.entry.Version {
			p.entry = o.entry
		}
		p.done = append(p.done, o.done...)
		q.mu.Unlock()
		return
	}
	q.order++
	o.order = q.order
	q.pending[o.key()] = o
	if o.kind == opPush {
		heap.Push(&q.up, o)
	} else {
		heap.Push(&q.down, o)
	}
	q.cond.Broadcast()
	q.mu.Unlock()
	if q.added != nil {
		q.added(o)
	}
	q.changed()
}

// retry re-adds o after a delay.
func (q *queue) retry(o *op, after time.Duration) {
	q.mu.Lock()
	q.delayed++
	q.mu.Unlock()
	time.AfterFunc(after, func() {
		q.mu.Lock()
		q.delayed--
		q.mu.Unlock()
		q.add(o)
	})
}

// next blocks until an op of the given kind is available. It returns nil
// when the queue is closed.
func (q *queue) next(kind opKind) *op {
	q.mu.Lock()
	defer q.mu.Unlock()
	h := &q.up
	if kind == opPull {
		h = &q.down
	}
	for !q.closed && (q.paused || h.Len() == 0) {
		q.cond.Wait()
	}
	if q.closed {
		return nil
	}
	o := heap.Pop(h).(*op)
	delete(q.pending, o.key())
	q.active[o] = true
	return o
}

func (q *queue) finished(o *op) {
	q.mu.Lock()
	delete(q.active, o)
	q.mu.Unlock()
	q.changed()
}

func (q *queue) setPaused(p bool) {
	q.mu.Lock()
	q.paused = p
	q.cond.Broadcast()
	q.mu.Unlock()
	q.changed()
}

// close stops the workers; queued ops are finished as failed.
func (q *queue) close() {
	q.mu.Lock()
	q.closed = true
	ops := append(append([]*op{}, q.up...), q.down...)
	q.up, q.down = nil, nil
	q.pending = map[string]*op{}
	q.cond.Broadcast()
	q.mu.Unlock()
	for _, o := range ops {
		o.finish(false)
	}
}

// counts returns queued (incl. delayed) and running ops, plus the paths of
// running ops.
func (q *queue) counts() (queued, running int, paths []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for o := range q.active {
		paths = append(paths, o.sp.show(o.path))
	}
	sort.Strings(paths)
	return q.up.Len() + q.down.Len() + q.delayed, len(q.active), paths
}

// keyLocks serialises work on the same path.
type keyLocks struct {
	mu    sync.Mutex
	locks map[string]*keyLock
}

type keyLock struct {
	mu   sync.Mutex
	refs int
}

func newKeyLocks() *keyLocks { return &keyLocks{locks: map[string]*keyLock{}} }

// lock locks all keys (in sorted order, so concurrent callers cannot
// deadlock) and returns the unlock function.
func (k *keyLocks) lock(keys ...string) func() {
	keys = append([]string(nil), keys...)
	sort.Strings(keys)
	var held []string
	for i, key := range keys {
		if i > 0 && key == keys[i-1] {
			continue
		}
		k.mu.Lock()
		l, ok := k.locks[key]
		if !ok {
			l = &keyLock{}
			k.locks[key] = l
		}
		l.refs++
		k.mu.Unlock()
		l.mu.Lock()
		held = append(held, key)
	}
	return func() {
		for _, key := range held {
			k.mu.Lock()
			l := k.locks[key]
			l.refs--
			if l.refs == 0 {
				delete(k.locks, key)
			}
			k.mu.Unlock()
			l.mu.Unlock()
		}
	}
}
