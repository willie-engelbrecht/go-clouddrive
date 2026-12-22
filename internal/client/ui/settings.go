package ui

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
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
	a.window("settings", "Settings – Go-CloudDrive", fyne.NewSize(600, 500), func(w fyne.Window) {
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
	upLimit, downLimit := limitEntry(cfg.UploadLimitKBps), limitEntry(cfg.DownloadLimitKBps)
	autostart := widget.NewCheck("Start Go-CloudDrive when I sign in to this computer", nil)
	autostart.SetChecked(platform.AutoStartEnabled())
	lockTimes := []int{5, 15, 30, 60, 0}
	lockSel := widget.NewSelect([]string{"5 minutes", "15 minutes", "30 minutes", "1 hour", "Never"}, nil)
	lockSel.SetSelectedIndex(max(slices.Index(lockTimes, cfg.VaultLockMinutes), 0))
	lockItem := widget.NewFormItem("Lock vaults after", lockSel)
	lockItem.HintText = "Counted from unlocking the vault."
	if runtime.GOOS == "windows" {
		lockItem.HintText = "When the computer is not used. Vaults also lock with the screen."
	}
	updates := widget.NewCheck("Tell me when a new version is available", nil)
	if runtime.GOOS == "windows" {
		updates.Text = "Install new versions automatically"
	}
	updates.SetChecked(cfg.AutoUpdate)

	msg := widget.NewLabel("")
	msg.Wrapping = fyne.TextWrapWord

	folderItem := widget.NewFormItem("Sync folder", container.NewBorder(nil, nil, nil, action(browse), folder))
	foldersBtn := widget.NewButton("Choose folders…", a.showChooseFolders)
	folderItem.HintText = "This folder is your Go-CloudDrive mount point."
	if cloudfiles.Supported {
		folderItem.HintText = "Shown as Go-CloudDrive in Explorer, with sync status icons."
	}
	form := widget.NewForm(
		folderItem,
		widget.NewFormItem("Synced folders", container.NewHBox(action(foldersBtn))),
		widget.NewFormItem("Parallel uploads", upSel),
		widget.NewFormItem("Parallel downloads", downSel),
		widget.NewFormItem("Upload limit (KB/s)", upLimit),
		widget.NewFormItem("Download limit (KB/s)", downLimit),
		lockItem,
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
		upKB, err1 := parseLimit(upLimit.Text)
		downKB, err2 := parseLimit(downLimit.Text)
		if err1 != nil || err2 != nil {
			msg.SetText("Speed limits must be whole numbers of KB/s; leave empty or 0 for no limit.")
			return
		}
		cfg.UploadLimitKBps, cfg.DownloadLimitKBps = upKB, downKB
		restart := newDir != cfg.SyncDir || up != cfg.UploadWorkers || down != cfg.DownloadWorkers
		cfg.SyncDir, cfg.UploadWorkers, cfg.DownloadWorkers = newDir, up, down
		cfg.AutoStart = autostart.Checked
		cfg.VaultLockMinutes = lockTimes[lockSel.SelectedIndex()]
		cfg.AutoUpdate = updates.Checked
		if err := cfg.Save(); err != nil {
			msg.SetText("Could not save: " + err.Error())
			return
		}
		a.c.ApplyLimits()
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
	passBtn := widget.NewButton("Change passphrase…", func() { a.showChangePassphrase("", false) })
	recoveryBtn := widget.NewButton("New recovery key…", func() {
		a.confirm("New recovery key", "Create a new recovery key? The previous one stops working.", a.createRecoveryKey)
	})
	note := widget.NewLabel("Changing the sync folder starts a fresh sync into the new folder; the old folder is left as it is.")
	note.Wrapping = fyne.TextWrapWord
	w.SetContent(container.NewPadded(container.NewVBox(form, note, msg,
		action(container.NewHBox(passBtn, recoveryBtn, layoutSpacer(), widget.NewButton("Close", func() { a.visible["settings"] = false; w.Hide() }), save)))))
	fitHeight(w, 600)
}

// limitEntry edits a speed limit in KB/s; empty means none.
func limitEntry(kbps int) *widget.Entry {
	e := widget.NewEntry()
	e.SetPlaceHolder("no limit")
	if kbps > 0 {
		e.SetText(strconv.Itoa(kbps))
	}
	return e
}

func parseLimit(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("bad limit %q", s)
	}
	return n, nil
}
