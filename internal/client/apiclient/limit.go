package apiclient

import (
	"sync"
	"time"
)

// rateLimit spaces out reads so transfers in one direction stay under a
// number of bytes per second, shared by all transfers of a client.
type rateLimit struct {
	mu   sync.Mutex
	rate int64     // bytes per second; 0 means no limit
	next time.Time // when the bytes reserved so far have been sent
}

func (l *rateLimit) set(bytesPerSec int64) {
	l.mu.Lock()
	l.rate = max(bytesPerSec, 0)
	l.mu.Unlock()
}

// chunk caps a read so one wait stays short (about 100 ms).
func (l *rateLimit) chunk(n int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rate == 0 {
		return n
	}
	return int(min(int64(n), max(l.rate/10, 1024)))
}

// wait blocks until n more bytes fit the rate.
func (l *rateLimit) wait(n int) {
	l.mu.Lock()
	if l.rate == 0 {
		l.mu.Unlock()
		return
	}
	now := time.Now()
	if l.next.Before(now) {
		l.next = now
	}
	l.next = l.next.Add(time.Duration(int64(n) * int64(time.Second) / l.rate))
	d := l.next.Sub(now)
	l.mu.Unlock()
	time.Sleep(d)
}

// SetLimits caps upload and download speed in KB/s; 0 means no limit.
func (c *Client) SetLimits(upKBps, downKBps int) {
	c.upLimit.set(int64(upKBps) * 1024)
	c.downLimit.set(int64(downKBps) * 1024)
}
