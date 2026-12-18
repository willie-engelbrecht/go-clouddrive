package update

import (
	"syscall"
	"unsafe"
)

var shChangeNotify = syscall.NewLazyDLL("shell32.dll").NewProc("SHChangeNotify")

// refreshIcon tells Explorer that exe changed. Windows caches icons by
// path, so without this a replaced program keeps showing its old icon
// (taskbar, Start menu) until the user signs out.
func refreshIcon(exe string) {
	const (
		shcneUpdateItem   = 0x00002000
		shcneAssocChanged = 0x08000000
		shcnfIDList       = 0x0000
		shcnfPathW        = 0x0005
	)
	p, err := syscall.UTF16PtrFromString(exe)
	if err != nil || shChangeNotify.Find() != nil {
		return
	}
	shChangeNotify.Call(shcneUpdateItem, shcnfPathW, uintptr(unsafe.Pointer(p)), 0)
	shChangeNotify.Call(shcneAssocChanged, shcnfIDList, 0, 0)
}
