// Package ui is the Go-CloudDrive tray application (Fyne).
package ui

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/widget"

	"go-clouddrive/internal/client/cloudfiles"
	"go-clouddrive/internal/client/core"
	"go-clouddrive/internal/client/platform"
	"go-clouddrive/internal/client/syncengine"
	"go-clouddrive/internal/client/update"
	"go-clouddrive/internal/shared/season"
	"go-clouddrive/internal/shared/version"
)

type App struct {
	fyne   fyne.App
	desk   desktop.App
	c      *core.Client
	log    *slog.Logger
	cfgDir string

	trayIcons map[string]fyne.Resource
	menu      *fyne.Menu
	itStatus  *fyne.MenuItem
	itOpen    *fyne.MenuItem
	itStart   *fyne.MenuItem
	itStop    *fyne.MenuItem
	itPause   *fyne.MenuItem
	itSyncNow *fyne.MenuItem
	itShared  *fyne.MenuItem
	itRestore *fyne.MenuItem
	itVaults  *fyne.MenuItem
	itLock    *fyne.MenuItem // lock all vaults
	itAccount *fyne.MenuItem
	itPhone   *fyne.MenuItem
	itUpdate  *fyne.MenuItem // Linux: "Update available", once one is

	// Used on the UI thread only.
	refreshVaults func()    // redraws the vaults window
	vaultOpenedAt time.Time // when a vault was last unlocked
	shareID       int64     // what the sharing window selects first

	mu       sync.Mutex
	folder   string // the sync folder while syncing
	windows  map[string]fyne.Window
	visible  map[string]bool
	lastIcon string
}

// Run starts the tray application and blocks until it quits.
// show optionally names a window to open at start (login, history, perf,
// settings); vault, if not 0, a vault to open.
func Run(cfgDir string, log *slog.Logger, show string, vault int64) error {
	fa := app.NewWithID("com.go-clouddrive.client")
	fa.Settings().SetTheme(blueTheme{})
	fa.SetIcon(logoResource())

	c, err := core.Open(cfgDir, log)
	if err != nil {
		showFatal(fa, "Go-CloudDrive could not start", err.Error()+
			"\n\nIf Go-CloudDrive is already running, use its icon in the system tray.")
		return err
	}
	desk, ok := fa.(desktop.App)
	if !ok {
		return fmt.Errorf("no system tray on this platform")
	}
	a := &App{fyne: fa, desk: desk, c: c, log: log, cfgDir: cfgDir, windows: map[string]fyne.Window{}, visible: map[string]bool{},
		trayIcons: map[string]fyne.Resource{}}
	for _, n := range []string{"synced", "syncing", "paused", "error", "offline"} {
		a.trayIcons[n] = iconResource("tray-" + n)
		a.trayIcons[n+"-xmas"] = iconResource("tray-" + n + "-xmas")
	}
	a.buildMenu()
	c.OnStatus = func(s core.Status) { fyne.Do(func() { a.updateStatus(s) }) }
	c.OnUntrustedCert = func(fp string, changed bool) { fyne.Do(func() { a.showTrust(fp, changed) }) }

	// First run: start at login by default.
	if c.Cfg.AutoStart && !platform.AutoStartEnabled() {
		if err := platform.SetAutoStart(true); err != nil {
			log.Warn("autostart", "err", err)
		}
	}
	fa.Lifecycle().SetOnStarted(func() {
		// Tell an updating predecessor that this version is up (see package update).
		os.WriteFile(filepath.Join(cfgDir, update.Marker), []byte(version.Version), 0o600)
		go a.updateLoop()
		go a.keysLoop()
		go a.vaultLoop()
		go a.listen()
		a.updateStatus(c.Status())
		if c.LoggedIn() {
			go func() {
				a.startSync()
				if vault != 0 {
					fyne.Do(func() { a.openVault(vault) })
				}
			}()
		} else {
			a.showLogin()
		}
		switch show {
		case "login":
			a.showLogin()
		case "history":
			a.showHistory()
		case "perf":
			a.showPerformance()
		case "settings":
			a.showSettings()
		}
	})
	// SIGTERM quits like the tray's Quit: the Linux install script stops the
	// running version so before it starts the new one.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	go func() { <-sig; fyne.Do(fa.Quit) }()
	fa.Run()

	a.quitting(c)
	c.Close()
	return nil
}

// quitting uploads what changed in open vaults, for a moment, and locks them.
func (a *App) quitting(c *core.Client) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := c.LockVaults(ctx); err != nil {
		a.log.Error("lock vaults", "err", err)
	}
	c.Stop()
}

func showFatal(fa fyne.App, title, msg string) {
	w := fa.NewWindow(title)
	w.SetContent(container.NewPadded(container.NewVBox(
		widget.NewLabelWithStyle(title, fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
		widget.NewLabel(msg),
		action(widget.NewButton("Close", fa.Quit)))))
	w.ShowAndRun()
}

func (a *App) buildMenu() {
	a.itStatus = fyne.NewMenuItem("Starting…", nil)
	a.itStatus.Disabled = true
	a.itOpen = fyne.NewMenuItem("Open Go-CloudDrive folder", a.openFolder)
	a.itStart = fyne.NewMenuItem("Start syncing", func() { go a.startSync() })
	a.itStop = fyne.NewMenuItem("Stop syncing", func() { go a.c.Stop() })
	a.itPause = fyne.NewMenuItem("Pause syncing", func() {
		go a.c.SetPaused(!a.c.Cfg.Paused)
	})
	a.itSyncNow = fyne.NewMenuItem("Sync now", func() { go a.c.Rescan() })
	a.itShared = fyne.NewMenuItem("Shared folders…", a.showSharing)
	a.itRestore = fyne.NewMenuItem("Restore files…", a.showRestore)
	a.itVaults = fyne.NewMenuItem("Vaults…", a.showVaults)
	a.itLock = fyne.NewMenuItem("Lock vaults now", func() { a.lockVaults() })
	a.itAccount = fyne.NewMenuItem("Sign in…", a.accountAction)
	a.itPhone = fyne.NewMenuItem("Connect a phone…", a.showPair)
	a.menu = fyne.NewMenu("Go-CloudDrive",
		a.itStatus,
		fyne.NewMenuItemSeparator(),
		a.itOpen,
		fyne.NewMenuItemSeparator(),
		a.itStart, a.itPause, a.itStop, a.itSyncNow,
		fyne.NewMenuItemSeparator(),
		a.itShared, a.itVaults, a.itLock, a.itRestore,
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("Transfer history", a.showHistory),
		fyne.NewMenuItem("Performance", a.showPerformance),
		fyne.NewMenuItem("Settings", a.showSettings),
		fyne.NewMenuItemSeparator(),
		a.itPhone,
		a.itAccount,
		&fyne.MenuItem{Label: "Version " + version.Version, Disabled: true},
	)
	// Fyne adds "Quit" to the tray menu automatically.
	a.desk.SetSystemTrayMenu(a.menu)
	a.desk.SetSystemTrayIcon(a.trayIcon("offline"))
}

// trayIcon is the tray icon of a state: with a Christmas hat from 10 to 31
// December, by this computer's date.
func (a *App) trayIcon(state string) fyne.Resource {
	if season.Christmas(time.Now()) {
		return a.trayIcons[state+"-xmas"]
	}
	return a.trayIcons[state]
}

// updateStatus refreshes the tray icon and menu. Runs on the UI thread.
func (a *App) updateStatus(s core.Status) {
	icon, label := "offline", ""
	switch {
	case !s.LoggedIn:
		label = "Signed out"
	case !s.Started:
		label = "Sync stopped"
	default:
		switch s.State {
		case syncengine.Synced:
			icon, label = "synced", "Up to date"
			if s.Reencrypting {
				icon, label = "syncing", "Re-encrypting files…"
			}
		case syncengine.Syncing:
			icon = "syncing"
			n := s.Queued + s.Running
			label = fmt.Sprintf("Syncing %d item%s…", n, plural(n))
			if len(s.Active) == 1 {
				label = "Syncing " + filepath.Base(s.Active[0]) + "…"
			}
		case syncengine.Paused:
			icon, label = "paused", "Paused"
			if n := s.Queued + s.Running; n > 0 {
				label = fmt.Sprintf("Paused (%d waiting)", n)
			}
		case syncengine.Offline:
			icon, label = "offline", "Offline – reconnecting"
		case syncengine.Error:
			icon, label = "error", "Problem: "+shorten(s.LastError, 60)
		}
	}
	folder := a.currentFolder()
	if folder != "" && s.Started {
		label += "  ·  " + shortenPath(folder)
	}
	a.itStatus.Label = label
	a.itStart.Disabled = !s.LoggedIn || s.Started
	a.itStop.Disabled = !s.Started
	a.itPause.Disabled = !s.LoggedIn
	a.itSyncNow.Disabled = !s.Started
	a.itShared.Disabled = !s.LoggedIn
	a.itRestore.Disabled = !s.LoggedIn
	a.itVaults.Disabled = !s.LoggedIn
	a.itPhone.Disabled = !s.LoggedIn
	a.itLock.Disabled = !a.c.AnyUnlocked()
	if a.c.Cfg.Paused {
		a.itPause.Label = "Resume syncing"
	} else {
		a.itPause.Label = "Pause syncing"
	}
	if s.LoggedIn {
		a.itAccount.Label = "Sign out (" + a.c.Cfg.Username + ")"
	} else {
		a.itAccount.Label = "Sign in…"
	}
	a.menu.Refresh()
	if icon != a.lastIcon {
		a.desk.SetSystemTrayIcon(a.trayIcon(icon))
		a.lastIcon = icon
		a.log.Info("tray", "icon", icon, "status", label)
	}
}

func (a *App) currentFolder() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.folder
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func shorten(s string, n int) string {
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

func shortenPath(p string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

// syncRootAccount names this client's sync root registration in Explorer.
const syncRootAccount = "default"

// startSync starts the engine. On Windows the sync folder is registered
// with Explorer first, which shows it in the navigation pane with sync
// status icons.
func (a *App) startSync() {
	cfg := a.c.Cfg
	if cfg.DriveLetter != "" {
		platform.RemoveLegacyDrive(cfg.DriveLetter, cfg.SyncDir)
		cfg.DriveLetter = ""
		cfg.Save()
	}
	if err := a.c.Start(); err != nil {
		a.log.Error("start", "err", err)
		fyne.Do(func() { a.notify("Could not start syncing", err.Error()) })
		return
	}
	// The engine created the folder if needed; registering needs it to
	// exist. The engine connects to the registration as it starts, so it is
	// restarted after a new registration (first run, or a new folder).
	if cloudfiles.Supported && !cloudfiles.Registered(syncRootAccount, cfg.SyncDir) {
		if err := cloudfiles.Register(syncRootAccount, "Go-CloudDrive", cfg.SyncDir, a.writeIcon()); err != nil {
			a.log.Warn("explorer integration", "err", err)
		} else {
			a.c.Stop()
			if err := a.c.Start(); err != nil {
				a.log.Error("start", "err", err)
			}
		}
	}
	a.mu.Lock()
	a.folder = cfg.SyncDir
	a.mu.Unlock()
	fyne.Do(func() { a.updateStatus(a.c.Status()) })
}

// writeIcon stores the app icon as .ico for Explorer's navigation pane.
func (a *App) writeIcon() string {
	b, err := iconFS.ReadFile("icons/app.ico")
	if err != nil {
		return ""
	}
	p := filepath.Join(a.cfgDir, "app.ico")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		return ""
	}
	return p
}

func (a *App) openFolder() {
	if err := platform.OpenFolder(a.c.Cfg.SyncDir); err != nil {
		a.notify("Cannot open folder", err.Error())
	}
}

func (a *App) accountAction() {
	if !a.c.LoggedIn() {
		a.showLogin()
		return
	}
	a.confirm("Sign out", "Sign out of Go-CloudDrive on this computer?\nYour local files are kept, but stop syncing. Unlocked vaults are locked.", func() {
		go func() {
			a.c.Logout(context.Background())
			a.mu.Lock()
			a.folder = ""
			a.mu.Unlock()
			if err := cloudfiles.Unregister(syncRootAccount); err != nil {
				a.log.Warn("explorer integration", "err", err)
			}
			fyne.Do(func() {
				a.updateStatus(a.c.Status())
				a.showLogin()
			})
		}()
	})
}

func (a *App) notify(title, msg string) {
	a.fyne.SendNotification(fyne.NewNotification(title, msg))
}

// window returns a named window, creating it on first use. Closing a
// window only hides it, so the app keeps running in the tray.
func (a *App) window(name, title string, size fyne.Size, build func(w fyne.Window)) fyne.Window {
	if w, ok := a.windows[name]; ok {
		a.visible[name] = true
		w.Show()
		w.RequestFocus()
		return w
	}
	w := a.fyne.NewWindow(title)
	w.SetIcon(logoResource())
	w.Resize(size)
	w.SetCloseIntercept(func() {
		a.visible[name] = false
		w.Hide()
	})
	a.visible[name] = true
	a.windows[name] = w
	build(w)
	w.CenterOnScreen()
	w.Show()
	return w
}

// confirm shows a small yes/no window (tray apps have no main window to
// attach dialogs to).
func (a *App) confirm(title, msg string, yes func()) {
	w := a.fyne.NewWindow(title)
	w.SetIcon(logoResource())
	ok := widget.NewButton(title, func() { w.Close(); yes() })
	ok.Importance = widget.HighImportance
	w.SetContent(container.NewPadded(container.NewVBox(widget.NewLabel(msg),
		action(container.NewHBox(layoutSpacer(), widget.NewButton("Cancel", w.Close), ok)))))
	w.CenterOnScreen()
	w.Show()
}
