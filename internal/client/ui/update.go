package ui

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"

	"go-clouddrive/internal/client/update"
	"go-clouddrive/internal/shared/proto"
	"go-clouddrive/internal/shared/version"
)

// failedFile remembers a version that did not start, so it is not tried again.
const failedFile = "update-failed"

// updateLoop looks for a new client version a minute after start and then
// every hour (see package update).
func (a *App) updateLoop() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	update.Cleanup(exe)
	time.Sleep(time.Minute)
	for {
		a.checkUpdate(exe)
		time.Sleep(time.Hour)
	}
}

func (a *App) checkUpdate(exe string) {
	api := a.c.API()
	if api == nil || !a.c.Cfg.AutoUpdate {
		return
	}
	failed, _ := os.ReadFile(filepath.Join(a.cfgDir, failedFile))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	u, err := update.Check(ctx, api, strings.TrimSpace(string(failed)))
	if err != nil {
		a.log.Info("update check", "err", err)
		return
	}
	if u == nil {
		return
	}
	if runtime.GOOS != "windows" {
		fyne.Do(func() { a.offerUpdate(u) })
		return
	}
	if !update.IsInstalled(exe) {
		a.log.Info("update available, but this copy is not the installed one", "version", u.Version, "exe", exe)
		return
	}
	newFile := exe + ".new"
	if err := update.Download(ctx, api, u, newFile); err != nil {
		a.log.Warn("update download", "version", u.Version, "err", err)
		return
	}
	// Do not interrupt transfers.
	for s := a.c.Status(); s.Queued+s.Running > 0; s = a.c.Status() {
		time.Sleep(5 * time.Second)
	}
	a.log.Info("updating", "from", version.Version, "to", u.Version)
	fyne.DoAndWait(func() { a.itStatus.Label = "Updating to " + u.Version + "…"; a.menu.Refresh() })
	a.c.Close() // stop syncing and release the local database for the new version
	err = update.Replace(exe, newFile, os.Args[1:], filepath.Join(a.cfgDir, update.Marker), 30*time.Second)
	if err != nil {
		a.log.Error("update failed, kept the old version", "version", u.Version, "err", err)
		os.WriteFile(filepath.Join(a.cfgDir, failedFile), []byte(u.Version), 0o600)
	}
	// Either the new version or (after a failure) the old one runs now.
	os.Exit(0)
}

// offerUpdate shows a new version on Linux, where installing needs root.
func (a *App) offerUpdate(u *proto.ClientUpdate) {
	first := a.itUpdate == nil
	if first {
		a.itUpdate = fyne.NewMenuItem("", nil)
		a.menu.Items = append([]*fyne.MenuItem{a.menu.Items[0], a.itUpdate}, a.menu.Items[1:]...)
	}
	if !first && strings.Contains(a.itUpdate.Label, u.Version) {
		return
	}
	a.itUpdate.Label = "Update available: " + u.Version + "…"
	a.itUpdate.Action = func() { a.showUpdate(u) }
	a.menu.Refresh()
	a.notify("Go-CloudDrive "+u.Version+" is available", "Choose \"Update available\" in the tray menu to install it.")
}

func (a *App) showUpdate(u *proto.ClientUpdate) {
	name := "update-" + u.Version
	a.window(name, "Update Go-CloudDrive", fyne.NewSize(620, 260), func(w fyne.Window) {
		cmd := widget.NewEntry()
		cmd.SetText(u.Command)
		cmd.Wrapping = fyne.TextWrapBreak
		cmd.MultiLine = true
		msg := widget.NewLabel("Version " + u.Version + " is available (this is " + version.Version + "). " +
			"Run this command in a terminal to install it; it asks for your sudo password. " +
			"Then quit Go-CloudDrive from its tray icon and start it again.")
		msg.Wrapping = fyne.TextWrapWord
		copyBtn := widget.NewButton("Copy command", func() { a.fyne.Clipboard().SetContent(u.Command) })
		copyBtn.Importance = widget.HighImportance
		w.SetContent(container.NewPadded(container.NewVBox(msg, cmd,
			action(container.NewHBox(layoutSpacer(), widget.NewButton("Close", func() { a.visible[name] = false; w.Hide() }), copyBtn)))))
	})
}
