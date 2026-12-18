// Package ui is the Go-CloudDrive tray application (Fyne).
package ui

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/widget"

	"go-clouddrive/internal/client/core"
	"go-clouddrive/internal/client/platform"
	"go-clouddrive/internal/client/syncengine"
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
	itAccount *fyne.MenuItem

	mu       sync.Mutex
	drive    string // "Z:" on Windows, the folder elsewhere
	windows  map[string]fyne.Window
	visible  map[string]bool
	lastIcon string
}

// Run starts the tray application and blocks until it quits.
// show optionally names a window to open at start (login, history, perf,
// settings).
func Run(cfgDir string, log *slog.Logger, show string) error {
	fa := app.NewWithID("com.go-clouddrive.client")
	fa.Settings().SetTheme(blueTheme{})
	fa.SetIcon(iconResource("app"))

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
	}
	a.buildMenu()
	c.OnStatus = func(s core.Status) { fyne.Do(func() { a.updateStatus(s) }) }

	// First run: start at login by default.
	if c.Cfg.AutoStart && !platform.AutoStartEnabled() {
		if err := platform.SetAutoStart(true); err != nil {
			log.Warn("autostart", "err", err)
		}
	}
	fa.Lifecycle().SetOnStarted(func() {
		a.updateStatus(c.Status())
		if c.LoggedIn() {
			go a.startSync()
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
	fa.Run()

	c.Stop()
	a.unmapDrive()
	c.Close()
	return nil
}

func showFatal(fa fyne.App, title, msg string) {
	w := fa.NewWindow(title)
	w.SetContent(container.NewPadded(container.NewVBox(
		widget.NewLabelWithStyle(title, fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
		widget.NewLabel(msg),
		widget.NewButton("Close", fa.Quit))))
	w.ShowAndRun()
}

func (a *App) buildMenu() {
	a.itStatus = fyne.NewMenuItem("Starting…", nil)
	a.itStatus.Disabled = true
	a.itOpen = fyne.NewMenuItem("Open Go-CloudDrive", a.openDrive)
	a.itStart = fyne.NewMenuItem("Start syncing", func() { go a.startSync() })
	a.itStop = fyne.NewMenuItem("Stop syncing", func() { go a.c.Stop() })
	a.itPause = fyne.NewMenuItem("Pause syncing", func() {
		go a.c.SetPaused(!a.c.Cfg.Paused)
	})
	a.itSyncNow = fyne.NewMenuItem("Sync now", func() { go a.c.Rescan() })
	a.itAccount = fyne.NewMenuItem("Sign in…", a.accountAction)
	a.menu = fyne.NewMenu("Go-CloudDrive",
		a.itStatus,
		fyne.NewMenuItemSeparator(),
		a.itOpen,
		fyne.NewMenuItemSeparator(),
		a.itStart, a.itPause, a.itStop, a.itSyncNow,
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("Transfer history", a.showHistory),
		fyne.NewMenuItem("Performance", a.showPerformance),
		fyne.NewMenuItem("Settings", a.showSettings),
		fyne.NewMenuItemSeparator(),
		a.itAccount,
	)
	// Fyne adds "Quit" to the tray menu automatically.
	a.desk.SetSystemTrayMenu(a.menu)
	a.desk.SetSystemTrayIcon(a.trayIcons["offline"])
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
	drive := a.currentDrive()
	if drive != "" && s.Started {
		label += "  ·  " + a.driveLabel()
	}
	a.itStatus.Label = label
	a.itStart.Disabled = !s.LoggedIn || s.Started
	a.itStop.Disabled = !s.Started
	a.itPause.Disabled = !s.LoggedIn
	a.itSyncNow.Disabled = !s.Started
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
	if drive != "" {
		a.itOpen.Label = "Open Go-CloudDrive (" + a.driveLabel() + ")"
	} else {
		a.itOpen.Label = "Open Go-CloudDrive"
	}
	a.menu.Refresh()
	if icon != a.lastIcon {
		a.desk.SetSystemTrayIcon(a.trayIcons[icon])
		a.lastIcon = icon
		a.log.Info("tray", "icon", icon, "status", label)
	}
}

func (a *App) currentDrive() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.drive
}

func (a *App) driveLabel() string {
	d := a.currentDrive()
	if platform.SupportsDriveLetters && len(d) == 2 {
		return d
	}
	return shortenPath(d)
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

// startSync starts the engine and exposes the folder as a drive.
func (a *App) startSync() {
	if err := a.c.Start(); err != nil {
		a.log.Error("start", "err", err)
		fyne.Do(func() { a.notify("Could not start syncing", err.Error()) })
		return
	}
	a.mapDrive()
	fyne.Do(func() { a.updateStatus(a.c.Status()) })
}

func (a *App) mapDrive() {
	cfg := a.c.Cfg
	iconPath := a.writeDriveIcon()
	letter, err := platform.MapDrive(cfg.SyncDir, cfg.PreferredLetter, cfg.DriveLetter, iconPath)
	if err != nil {
		a.log.Warn("map drive", "err", err)
		fyne.Do(func() {
			a.notify("Drive letter not available", err.Error()+"\nThe folder is still synced: "+cfg.SyncDir)
		})
		letter = ""
	}
	a.mu.Lock()
	a.drive = letter
	if letter == "" {
		a.drive = cfg.SyncDir
	}
	a.mu.Unlock()
	if platform.SupportsDriveLetters && letter != "" && letter != cfg.DriveLetter {
		cfg.DriveLetter = letter
		cfg.Save()
	}
}

func (a *App) unmapDrive() {
	a.mu.Lock()
	d := a.drive
	a.drive = ""
	a.mu.Unlock()
	if platform.SupportsDriveLetters {
		platform.UnmapDrive(d)
	}
}

// writeDriveIcon stores the app icon as .ico for Explorer's drive icon.
func (a *App) writeDriveIcon() string {
	b, err := iconFS.ReadFile("icons/app.ico")
	if err != nil {
		return ""
	}
	p := filepath.Join(a.cfgDir, "drive.ico")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		return ""
	}
	return p
}

func (a *App) openDrive() {
	a.mu.Lock()
	d := a.drive
	a.mu.Unlock()
	if d == "" {
		d = a.c.Cfg.SyncDir
	}
	if platform.SupportsDriveLetters && len(d) == 2 {
		d += `\`
	}
	if err := platform.OpenFolder(d); err != nil {
		a.notify("Cannot open folder", err.Error())
	}
}

func (a *App) accountAction() {
	if !a.c.LoggedIn() {
		a.showLogin()
		return
	}
	a.confirm("Sign out", "Sign out of Go-CloudDrive on this computer?\nYour local files are kept, but stop syncing.", func() {
		go func() {
			a.c.Logout(context.Background())
			a.unmapDrive()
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
	w.SetIcon(iconResource("app"))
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
	w.SetIcon(iconResource("app"))
	ok := widget.NewButton(title, func() { w.Close(); yes() })
	ok.Importance = widget.HighImportance
	w.SetContent(container.NewPadded(container.NewVBox(widget.NewLabel(msg),
		container.NewHBox(layoutSpacer(), widget.NewButton("Cancel", w.Close), ok))))
	w.CenterOnScreen()
	w.Show()
}
