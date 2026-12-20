package syncengine

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestWatcherClose closes watchers while changes come in: a close between
// two reads used to wait for the next change.
func TestWatcherClose(t *testing.T) {
	dir := t.TempDir()
	for i := range 300 {
		w, err := newWatcher([]string{dir})
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(dir, "f"), []byte{byte(i)}, 0o644)
		if i%2 == 0 {
			select { // there is none if the write came before the first read
			case <-w.Events():
			case <-time.After(20 * time.Millisecond):
			}
		}
		done := make(chan struct{})
		go func() { w.Close(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("close %d hangs", i)
		}
	}
}
