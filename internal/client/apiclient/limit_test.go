package apiclient

import (
	"bytes"
	"io"
	"testing"
	"time"
)

func TestRateLimit(t *testing.T) {
	var l rateLimit
	l.set(200 << 10) // 200 KiB/s
	start := time.Now()
	n, _ := io.Copy(io.Discard, &countReader{r: bytes.NewReader(make([]byte, 100<<10)), lim: &l})
	if d := time.Since(start); n != 100<<10 || d < 400*time.Millisecond || d > 900*time.Millisecond {
		t.Fatalf("100 KiB at 200 KiB/s took %s", d)
	}
	l.set(0)
	start = time.Now()
	io.Copy(io.Discard, &countReader{r: bytes.NewReader(make([]byte, 10<<20)), lim: &l})
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("unlimited copy took %s", d)
	}
}
