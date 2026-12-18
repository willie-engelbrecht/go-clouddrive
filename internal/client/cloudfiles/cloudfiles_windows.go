// Package cloudfiles shows sync status in Windows Explorer (a green tick for
// synced items, blue arrows for pending ones) through the Windows Cloud
// Files API, the mechanism OneDrive and Dropbox use.
//
// The sync folder is registered once as a "sync root" (which also adds a
// Go-CloudDrive entry to Explorer's navigation pane). While the client runs
// it connects as the folder's provider and marks each item in sync or not.
// Files always stay fully on disk: there are no online-only files, so the
// provider never has to serve file contents on demand.
//
// Explorer shows the status only through the folder's real path, not
// through a subst drive letter.
package cloudfiles

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Supported reports whether this platform has Explorer status integration.
const Supported = true

var (
	cldapi             = windows.NewLazySystemDLL("cldapi.dll")
	procConnect        = cldapi.NewProc("CfConnectSyncRoot")
	procDisconnect     = cldapi.NewProc("CfDisconnectSyncRoot")
	procConvert        = cldapi.NewProc("CfConvertToPlaceholder")
	procSetInSyncState = cldapi.NewProc("CfSetInSyncState")
	procSetPinState    = cldapi.NewProc("CfSetPinState")
	procGetInfo        = cldapi.NewProc("CfGetPlaceholderInfo")
)

const syncRootKey = `SOFTWARE\Microsoft\Windows\CurrentVersion\Explorer\SyncRootManager\`

// syncRootID is the registration's ID: provider!user SID!account.
func syncRootID(account string) (string, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	return "GoCloudDrive!" + u.User.Sid.String() + "!" + account, nil
}

// registeredPath returns the folder registered under account, or "".
func registeredPath(id string) string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, syncRootKey+id+`\UserSyncRoots`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	sid := id[strings.Index(id, "!")+1 : strings.LastIndex(id, "!")]
	p, _, _ := k.GetStringValue(sid)
	return p
}

// Registered reports whether root is registered under account.
func Registered(account, root string) bool {
	id, err := syncRootID(account)
	return err == nil && strings.EqualFold(filepath.Clean(registeredPath(id)), filepath.Clean(root))
}

// Register makes root a sync root named displayName, with the icon at
// iconPath, replacing any earlier registration of the same account. It does
// nothing if root is already registered. No admin rights are needed.
func Register(account, displayName, root, iconPath string) error {
	if Registered(account, root) {
		return nil
	}
	return runRegistration(account, displayName, root, iconPath)
}

// Unregister removes the account's sync root registration, if any. The
// files stay where they are.
func Unregister(account string) error {
	id, err := syncRootID(account)
	if err != nil {
		return err
	}
	if registeredPath(id) == "" {
		return nil
	}
	return runRegistration(account, "", "", "")
}

// The registration API (StorageProviderSyncRootManager) is WinRT, which
// Windows PowerShell can call directly; it needs no package identity.
const registerScript = `
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Runtime.WindowsRuntime
$null = [Windows.Storage.StorageFolder, Windows.Storage, ContentType = WindowsRuntime]
$null = [Windows.Storage.Provider.StorageProviderSyncRootManager, Windows.Storage, ContentType = WindowsRuntime]
$null = [Windows.Storage.Provider.StorageProviderSyncRootInfo, Windows.Storage, ContentType = WindowsRuntime]
$id = $env:GOCD_SYNCROOT_ID
try { [Windows.Storage.Provider.StorageProviderSyncRootManager]::Unregister($id) } catch {}
if (-not $env:GOCD_SYNCROOT_PATH) { return }
$asTask = [System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {
    $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and
    $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation` + "`" + `1' } | Select-Object -First 1
$task = $asTask.MakeGenericMethod([Windows.Storage.StorageFolder]).Invoke($null,
    @([Windows.Storage.StorageFolder]::GetFolderFromPathAsync($env:GOCD_SYNCROOT_PATH)))
$task.Wait()
$p = [Windows.Storage.Provider.StorageProviderInSyncPolicy]
$info = [Windows.Storage.Provider.StorageProviderSyncRootInfo]::new()
$info.Id = $id
$info.Path = $task.Result
$info.DisplayNameResource = $env:GOCD_SYNCROOT_NAME
$icon = $env:GOCD_SYNCROOT_ICON
if (-not $icon) { $icon = "$env:SystemRoot\System32\imageres.dll" } # Register crashes without one
$info.IconResource = $icon + ',0'
$info.HydrationPolicy = [Windows.Storage.Provider.StorageProviderHydrationPolicy]::Full
$info.PopulationPolicy = [Windows.Storage.Provider.StorageProviderPopulationPolicy]::AlwaysFull
$info.InSyncPolicy = $p::FileLastWriteTime -bor $p::DirectoryLastWriteTime
$info.HardlinkPolicy = [Windows.Storage.Provider.StorageProviderHardlinkPolicy]::None
$info.AllowPinning = $false
$info.Version = '1'
$info.Context = [System.Runtime.InteropServices.WindowsRuntime.WindowsRuntimeBufferExtensions]::AsBuffer(
    [Text.Encoding]::UTF8.GetBytes($id))
[Windows.Storage.Provider.StorageProviderSyncRootManager]::Register($info)
`

// runRegistration unregisters the account's sync root and, if root is not
// empty, registers root.
func runRegistration(account, displayName, root, iconPath string) error {
	id, err := syncRootID(account)
	if err != nil {
		return err
	}
	ps := filepath.Join(os.Getenv("SystemRoot"), `System32\WindowsPowerShell\v1.0\powershell.exe`)
	// -EncodedCommand takes the script as base64 of UTF-16LE.
	u := utf16.Encode([]rune(registerScript))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	cmd := exec.Command(ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-EncodedCommand", base64.StdEncoding.EncodeToString(b))
	cmd.Env = append(os.Environ(), "GOCD_SYNCROOT_ID="+id, "GOCD_SYNCROOT_PATH="+root,
		"GOCD_SYNCROOT_NAME="+displayName, "GOCD_SYNCROOT_ICON="+iconPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("sync root registration: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if root != "" && !Registered(account, root) {
		return fmt.Errorf("sync root registration had no effect: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// Provider is the connection to a registered sync root. Only the process
// holding the connection may change the items' status, and Explorer shows
// the status only while it is connected.
type Provider struct{ key int64 }

type callbackRegistration struct {
	typ      uint32
	callback uintptr
}

// hresult turns a failed HRESULT into an error; Win32 errors (0x8007xxxx)
// become their syscall.Errno.
func hresult(r uintptr) error {
	switch hr := uint32(r); {
	case int32(hr) >= 0:
		return nil
	case hr>>16 == 0x8007:
		return syscall.Errno(hr & 0xffff)
	default:
		return fmt.Errorf("HRESULT 0x%08X", hr)
	}
}

// Connect connects to the sync root at root. It fails if root is not a
// registered sync root.
func Connect(root string) (*Provider, error) {
	if err := procConnect.Find(); err != nil {
		return nil, err
	}
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return nil, err
	}
	// No callbacks: files are never online-only, so nothing is fetched on
	// demand.
	table := []callbackRegistration{{typ: 0xffffffff}} // CF_CALLBACK_REGISTRATION_END
	var key int64
	r, _, _ := procConnect.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&table[0])), 0, 0, uintptr(unsafe.Pointer(&key)))
	if err := hresult(r); err != nil {
		return nil, fmt.Errorf("connect sync root %s: %w", root, err)
	}
	return &Provider{key: key}, nil
}

// Close disconnects; Explorer then stops showing the status.
func (p *Provider) Close() {
	procDisconnect.Call(uintptr(p.key))
}

const (
	errNotACloudFile = syscall.Errno(376) // ERROR_NOT_A_CLOUD_FILE
	pinStatePinned   = 1                  // CF_PIN_STATE_PINNED
	convertInSync    = 1                  // CF_CONVERT_FLAG_MARK_IN_SYNC
)

// Status is an item's Cloud Files state.
type Status struct {
	Placeholder bool
	InSync      bool
	Pinned      bool
}

func open(path string) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	// WRITE_DAC is what the Cf* calls need for changing state; unlike
	// write access it works on read-only files and never conflicts with
	// other programs' sharing modes.
	return windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES|windows.WRITE_DAC,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
}

func status(h windows.Handle) (Status, error) {
	// CF_PLACEHOLDER_BASIC_INFO: PinState, InSyncState, FileId, SyncRootFileId,
	// FileIdentityLength, FileIdentity[].
	var buf [64]byte
	var n uint32
	r, _, _ := procGetInfo.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&n)))
	if err := hresult(r); err != nil && err != windows.ERROR_MORE_DATA {
		if err == errNotACloudFile {
			return Status{}, nil
		}
		return Status{}, err
	}
	return Status{
		Placeholder: true,
		Pinned:      *(*uint32)(unsafe.Pointer(&buf[0])) == pinStatePinned,
		InSync:      *(*uint32)(unsafe.Pointer(&buf[4])) == 1,
	}, nil
}

// StatusOf returns the state of a file or folder.
func StatusOf(path string) (Status, error) {
	h, err := open(path)
	if err != nil {
		return Status{}, err
	}
	defer windows.CloseHandle(h)
	return status(h)
}

// identity is stored with each placeholder. It would tell the provider
// which file to fetch on demand, which never happens here.
var identity = []byte("gocd")

// Mark shows path as synced (inSync) or pending in Explorer. A plain file
// or folder is turned into a placeholder first. Items are pinned ("always
// keep on this device") so Windows never makes them online-only. Nothing
// is changed when the item already has the wanted state.
func (p *Provider) Mark(path string, inSync bool) error {
	h, err := open(path)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	st, err := status(h)
	if err != nil {
		return err
	}
	if !st.Placeholder {
		flags := uintptr(0)
		if inSync {
			flags = convertInSync
		}
		r, _, _ := procConvert.Call(uintptr(h), uintptr(unsafe.Pointer(&identity[0])), uintptr(len(identity)), flags, 0, 0)
		if err := hresult(r); err != nil {
			return fmt.Errorf("convert %s: %w", path, err)
		}
		st = Status{Placeholder: true, InSync: inSync}
	}
	if !st.Pinned {
		r, _, _ := procSetPinState.Call(uintptr(h), pinStatePinned, 0, 0)
		if err := hresult(r); err != nil {
			return fmt.Errorf("pin %s: %w", path, err)
		}
	}
	if st.InSync != inSync {
		state := uintptr(0)
		if inSync {
			state = 1
		}
		r, _, _ := procSetInSyncState.Call(uintptr(h), state, 0, 0)
		if err := hresult(r); err != nil {
			return fmt.Errorf("set sync state %s: %w", path, err)
		}
	}
	return nil
}
