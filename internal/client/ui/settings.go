package ui

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"go-clouddrive/internal/client/cloudfiles"
	"go-clouddrive/internal/client/platform"
)

// showSettings edits the sync folder, parallel transfers and start at login.
func (a *App) showSettings() {
	if w, ok := a.windows["settings"]; ok {
		a.visible["settings"] = true
		w.Show()
		w.RequestFocus()
		return
	}
	a.window("settings", "Settings – Go-CloudDrive", fyne.NewSize(560, 460), func(w fyne.Window) {
		a.buildSettings(w)
	})
}

func (a *App) buildSettings(w fyne.Window) {
	cfg := a.c.Cfg
	folder := widget.NewEntry()
	folder.SetText(cfg.SyncDir)
	browse := widget.NewButton("Browse…", func() {
		dialog.NewFolderOpen(func(u fyne.ListableURI, err error) {
			if u != nil {
				folder.SetText(u.Path())
			}
		}, w).Show()
	})

	counts := []string{"1", "2", "3", "4", "6", "8", "12", "16"}
	upSel := widget.NewSelect(counts, nil)
	upSel.SetSelected(strconv.Itoa(cfg.UploadWorkers))
	downSel := widget.NewSelect(counts, nil)
	downSel.SetSelected(strconv.Itoa(cfg.DownloadWorkers))
	autostart := widget.NewCheck("Start Go-CloudDrive when I sign in to this computer", nil)
	autostart.SetChecked(platform.AutoStartEnabled())
	updates := widget.NewCheck("Tell me when a new version is available", nil)
	if runtime.GOOS == "windows" {
		updates.Text = "Install new versions automatically"
	}
	updates.SetChecked(cfg.AutoUpdate)

	msg := widget.NewLabel("")
	msg.Wrapping = fyne.TextWrapWord

	folderItem := widget.NewFormItem("Sync folder", container.NewBorder(nil, nil, nil, browse, folder))
	folderItem.HintText = "This folder is your Go-CloudDrive mount point."
	if cloudfiles.Supported {
		folderItem.HintText = "Shown as Go-CloudDrive in Explorer, with sync status icons."
	}
	form := widget.NewForm(
		folderItem,
		widget.NewFormItem("Parallel uploads", upSel),
		widget.NewFormItem("Parallel downloads", downSel),
		widget.NewFormItem("", autostart),
		widget.NewFormItem("", updates),
	)

	save := widget.NewButton("Save", func() {
		newDir, err := filepath.Abs(strings.TrimSpace(folder.Text))
		if err != nil || strings.TrimSpace(folder.Text) == "" {
			msg.SetText("Please choose a sync folder.")
			return
		}
		up, _ := strconv.Atoi(upSel.Selected)
		down, _ := strconv.Atoi(downSel.Selected)
		restart := newDir != cfg.SyncDir || up != cfg.UploadWorkers || down != cfg.DownloadWorkers
		cfg.SyncDir, cfg.UploadWorkers, cfg.DownloadWorkers = newDir, up, down
		cfg.AutoStart = autostart.Checked
		cfg.AutoUpdate = updates.Checked
		if err := cfg.Save(); err != nil {
			msg.SetText("Could not save: " + err.Error())
			return
		}
		if err := platform.SetAutoStart(autostart.Checked); err != nil {
			msg.SetText("Could not change start at login: " + err.Error())
		}
		go func() {
			if restart && a.c.Status().Started {
				a.c.Stop()
				a.startSync()
			}
			fyne.Do(func() {
				msg.SetText(fmt.Sprintf("Saved. Your files are at %s.", shortenPath(cfg.SyncDir)))
				a.updateStatus(a.c.Status())
			})
		}()
	})
	save.Importance = widget.HighImportance
	passBtn := widget.NewButton("Change encryption passphrase…", func() { a.showChangePassphrase("", false) })
	note := widget.NewLabel("Changing the sync folder starts a fresh sync into the new folder; the old folder is left as it is.")
	note.Wrapping = fyne.TextWrapWord
	w.SetContent(container.NewPadded(container.NewVBox(form, note, msg,
		container.NewHBox(passBtn, layoutSpacer(), widget.NewButton("Close", func() { a.visible["settings"] = false; w.Hide() }), save))))
	fitHeight(w, 560)
}
