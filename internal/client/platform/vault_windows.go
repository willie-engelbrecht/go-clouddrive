package platform

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32           = windows.NewLazySystemDLL("user32.dll")
	procLastInput    = user32.NewProc("GetLastInputInfo")
	kernel32         = windows.NewLazySystemDLL("kernel32.dll")
	procTickCount    = kernel32.NewProc("GetTickCount")
	wtsapi32         = windows.NewLazySystemDLL("wtsapi32.dll")
	procQuerySession = wtsapi32.NewProc("WTSQuerySessionInformationW")
	procFreeMemory   = wtsapi32.NewProc("WTSFreeMemory")
	ole32            = windows.NewLazySystemDLL("ole32.dll")
	procCoCreate     = ole32.NewProc("CoCreateInstance")
	clsidShellLink   = windows.GUID{Data1: 0x00021401, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidShellLinkW    = windows.GUID{Data1: 0x000214F9, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidPersistFile   = windows.GUID{Data1: 0x0000010B, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
)

// IdleTime returns how long ago the keyboard or mouse was last used; ok is
// false where that cannot be told.
func IdleTime() (idle time.Duration, ok bool) {
	in := struct{ size, tick uint32 }{size: 8}
	if r, _, _ := procLastInput.Call(uintptr(unsafe.Pointer(&in))); r == 0 {
		return 0, false
	}
	now, _, _ := procTickCount.Call()
	return time.Duration(uint32(now)-in.tick) * time.Millisecond, true // wraps correctly
}

// ScreenLocked reports whether the user's Windows session is locked.
func ScreenLocked() bool {
	const currentSession, sessionInfoEx = 0xFFFFFFFF, 25
	var p unsafe.Pointer
	var n uint32
	if r, _, _ := procQuerySession.Call(0, currentSession, sessionInfoEx, uintptr(unsafe.Pointer(&p)), uintptr(unsafe.Pointer(&n))); r == 0 || p == nil {
		return false
	}
	defer procFreeMemory.Call(uintptr(p))
	// WTSINFOEXW: the level, then (8-aligned) the session's ID, state and flags.
	if n < 20 || *(*uint32)(p) != 1 {
		return false
	}
	return *(*int32)(unsafe.Add(p, 16)) == 0 // WTS_SESSIONSTATE_LOCK
}

// AllowForeground lets the running client bring its window to the front when
// this process, which the user just started, hands it a request.
func AllowForeground() {
	const anyProcess = 0xFFFFFFFF
	user32.NewProc("AllowSetForegroundWindow").Call(anyProcess)
}

// comObject is any COM interface pointer.
type comObject struct{ vtbl *[32]uintptr }

func (o *comObject) call(method int, args ...uintptr) error {
	r, _, _ := syscall.SyscallN(o.vtbl[method], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	if int32(r) < 0 {
		return windows.Errno(r)
	}
	return nil
}

// WriteVaultShortcut writes path.lnk, which opens the password window of a
// vault, and returns its name.
func WriteVaultShortcut(path, cfgDir string, vault int64) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err == nil || err == windows.Errno(1) { // S_FALSE: it was already
		defer windows.CoUninitialize()
	}
	var link, file *comObject
	const inProc = 1
	if r, _, _ := procCoCreate.Call(uintptr(unsafe.Pointer(&clsidShellLink)), 0, inProc,
		uintptr(unsafe.Pointer(&iidShellLinkW)), uintptr(unsafe.Pointer(&link))); int32(r) < 0 {
		return "", windows.Errno(r)
	}
	defer link.call(2) // Release
	set := func(method int, s string, more ...uintptr) {
		p, e := windows.UTF16PtrFromString(s)
		if err == nil {
			err = e
		}
		if err == nil {
			err = link.call(method, append([]uintptr{uintptr(unsafe.Pointer(p))}, more...)...)
			runtime.KeepAlive(p)
		}
	}
	set(20, exe)                                                           // SetPath
	set(11, fmt.Sprintf(`--config-dir "%s" open-vault %d`, cfgDir, vault)) // SetArguments
	set(7, "Asks for the password of this Go-CloudDrive vault")            // SetDescription
	set(17, os.Getenv("SystemRoot")+`\System32\imageres.dll`, 54)          // SetIconLocation: a padlock
	if err != nil {
		return "", err
	}
	if err := link.call(0, uintptr(unsafe.Pointer(&iidPersistFile)), uintptr(unsafe.Pointer(&file))); err != nil { // QueryInterface
		return "", err
	}
	defer file.call(2) // Release
	name := path + ".lnk"
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return "", err
	}
	err = file.call(6, uintptr(unsafe.Pointer(p)), 0) // IPersistFile.Save
	runtime.KeepAlive(p)
	return name, err
}
