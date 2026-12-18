//go:build !windows

package syncengine

import (
	"os"
	"path/filepath"

	"github.com/fsnotify/fsnotify"
)

// fsnWatcher wraps fsnotify, adding a watch for every directory (inotify
// and kqueue are not recursive).
type fsnWatcher struct {
	w      *fsnotify.Watcher
	events chan string
	done   chan struct{}
}

func newWatcher(roots []string) (fsWatcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	fw := &fsnWatcher{w: w, events: make(chan string, 4096), done: make(chan struct{})}
	for _, r := range roots {
		fw.addTree(r)
	}
	go fw.loop()
	return fw, nil
}

func (f *fsnWatcher) addTree(dir string) {
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if d.Name() == TmpDirName {
			return filepath.SkipDir
		}
		f.w.Add(p)
		return nil
	})
}

func (f *fsnWatcher) loop() {
	defer close(f.events)
	for {
		select {
		case <-f.done:
			return
		case ev, ok := <-f.w.Events:
			if !ok {
				return
			}
			if ev.Has(fsnotify.Create) {
				if fi, err := os.Lstat(ev.Name); err == nil && fi.IsDir() {
					f.addTree(ev.Name)
				}
			}
			select {
			case f.events <- ev.Name:
			default: // full: the periodic rescan catches up
			}
		}
	}
}

func (f *fsnWatcher) Events() <-chan string { return f.events }
func (f *fsnWatcher) Errors() <-chan error  { return f.w.Errors }

func (f *fsnWatcher) Close() error {
	close(f.done)
	return f.w.Close()
}
