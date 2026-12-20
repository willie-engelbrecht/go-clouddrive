package syncengine

import (
	"errors"
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// winWatcher watches a whole tree with one recursive ReadDirectoryChangesW
// handle on the root. Watching every directory separately (as fsnotify
// does) keeps a handle open in each one, and Windows then refuses to rename
// any folder that contains a watched subfolder.
type winWatcher struct {
	events chan string
	errs   chan error
	stop   []windows.Handle // events, closed by Close
	wg     sync.WaitGroup
}

var errOverflow = errors.New("too many changes at once")

func newWatcher(roots []string) (fsWatcher, error) {
	w := &winWatcher{events: make(chan string, 4096), errs: make(chan error, 8)}
	for _, root := range roots {
		if err := w.watch(root); err != nil {
			w.Close()
			return nil, err
		}
	}
	return w, nil
}

func (w *winWatcher) watch(root string) error {
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return err
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(h)
		return err
	}
	// Set once to stop. Cancelling the read from Close instead would be
	// missed between two reads, and Close would wait for the next change.
	stop, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(ev)
		windows.CloseHandle(h)
		return err
	}
	ov := &windows.Overlapped{HEvent: ev}
	w.stop = append(w.stop, stop)
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		defer windows.CloseHandle(ev)
		defer windows.CloseHandle(h)
		buf := make([]byte, 256*1024)
		const filter = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME |
			windows.FILE_NOTIFY_CHANGE_SIZE | windows.FILE_NOTIFY_CHANGE_LAST_WRITE
		for {
			if err := windows.ReadDirectoryChanges(h, &buf[0], uint32(len(buf)), true, filter, nil, ov, 0); err != nil {
				w.errs <- err
				return
			}
			var n uint32
			if s, _ := windows.WaitForMultipleObjects([]windows.Handle{stop, ev}, false, windows.INFINITE); s == windows.WAIT_OBJECT_0 {
				windows.CancelIoEx(h, ov)
				windows.GetOverlappedResult(h, ov, &n, true) // buf is in use until then
				return
			}
			if err := windows.GetOverlappedResult(h, ov, &n, true); err != nil {
				w.errs <- err
				return
			}
			if n == 0 { // the buffer overflowed: changes were lost
				select {
				case w.errs <- errOverflow:
				default:
				}
				continue
			}
			for off := uint32(0); ; {
				info := (*windows.FileNotifyInformation)(unsafe.Pointer(&buf[off]))
				name := windows.UTF16ToString(unsafe.Slice(&info.FileName, info.FileNameLength/2))
				select {
				case w.events <- filepath.Join(root, name):
				default:
					select {
					case w.errs <- errOverflow:
					default:
					}
				}
				if info.NextEntryOffset == 0 {
					break
				}
				off += info.NextEntryOffset
			}
		}
	}()
	return nil
}

func (w *winWatcher) Events() <-chan string { return w.events }
func (w *winWatcher) Errors() <-chan error  { return w.errs }

func (w *winWatcher) Close() error {
	for _, s := range w.stop {
		windows.SetEvent(s)
	}
	w.wg.Wait()
	for _, s := range w.stop {
		windows.CloseHandle(s)
	}
	w.stop = nil
	return nil
}
