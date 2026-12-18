package ui

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"go-clouddrive/internal/client/platform"
)

const autoLetter = "Automatic"

// showSettings edits the sync folder, drive letter, parallel transfers and
// start at login.
func (a *App) showSettings() {
	if w, ok := a.windows["settings"]; ok {
		a.visible["settings"] = true
		w.Show()
		w.RequestFocus()
		return
	}
	a.window("settings", "Settings – Go-CloudDrive", fyne.NewSize(560, 420), func(w fyne.Window) {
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

	letterSel := widget.NewSelect(nil, nil)
	refreshLetters := func() {
		opts := []string{autoLetter}
		if cur := a.currentDrive(); len(cur) == 2 {
			opts = append(opts, cur) // in use by us, so not "free"
		}
		for _, l := range platform.FreeDriveLetters() {
			if l != a.currentDrive() {
				opts = append(opts, l)
			}
		}
		letterSel.Options = opts
		if cfg.PreferredLetter == "" {
			letterSel.SetSelected(autoLetter)
		} else {
			letterSel.SetSelected(strings.ToUpper(cfg.PreferredLetter))
		}
	}
	refreshLetters()

	counts := []string{"1", "2", "3", "4", "6", "8", "12", "16"}
	upSel := widget.NewSelect(counts, nil)
	upSel.SetSelected(strconv.Itoa(cfg.UploadWorkers))
	downSel := widget.NewSelect(counts, nil)
	downSel.SetSelected(strconv.Itoa(cfg.DownloadWorkers))
	autostart := widget.NewCheck("Start Go-CloudDrive when I sign in to this computer", nil)
	autostart.SetChecked(platform.AutoStartEnabled())

	msg := widget.NewLabel("")
	msg.Wrapping = fyne.TextWrapWord

	items := []*widget.FormItem{
		widget.NewFormItem("Sync folder", container.NewBorder(nil, nil, nil, browse, folder)),
	}
	if platform.SupportsDriveLetters {
		items = append(items, widget.NewFormItem("Drive letter", letterSel))
	} else {
		items[0].HintText = "This folder is your Go-CloudDrive mount point."
	}
	items = append(items,
		widget.NewFormItem("Parallel uploads", upSel),
		widget.NewFormItem("Parallel downloads", downSel),
		widget.NewFormItem("", autostart),
	)
	form := widget.NewForm(items...)

	save := widget.NewButton("Save", func() {
		newDir, err := filepath.Abs(strings.TrimSpace(folder.Text))
		if err != nil || strings.TrimSpace(folder.Text) == "" {
			msg.SetText("Please choose a sync folder.")
			return
		}
		up, _ := strconv.Atoi(upSel.Selected)
		down, _ := strconv.Atoi(downSel.Selected)
		letter := ""
		if letterSel.Selected != autoLetter {
			letter = letterSel.Selected
		}
		restart := newDir != cfg.SyncDir || up != cfg.UploadWorkers || down != cfg.DownloadWorkers
		remap := restart || !strings.EqualFold(letter, cfg.PreferredLetter)
		cfg.SyncDir, cfg.UploadWorkers, cfg.DownloadWorkers, cfg.PreferredLetter = newDir, up, down, letter
		cfg.AutoStart = autostart.Checked
		if err := cfg.Save(); err != nil {
			msg.SetText("Could not save: " + err.Error())
			return
		}
		if err := platform.SetAutoStart(autostart.Checked); err != nil {
			msg.SetText("Could not change start at login: " + err.Error())
		}
		go func() {
			started := a.c.Status().Started
			if restart && started {
				a.c.Stop()
			}
			if remap {
				a.unmapDrive()
			}
			if started {
				a.startSync()
			} else if remap && a.c.LoggedIn() {
				a.mapDrive()
			}
			fyne.Do(func() {
				refreshLetters()
				msg.SetText(fmt.Sprintf("Saved. Your files are at %s.", a.driveLabel()))
				a.updateStatus(a.c.Status())
			})
		}()
	})
	save.Importance = widget.HighImportance
	note := widget.NewLabel("Changing the sync folder starts a fresh sync into the new folder; the old folder is left as it is.")
	note.Wrapping = fyne.TextWrapWord
	w.SetContent(container.NewPadded(container.NewVBox(form, note, msg,
		container.NewHBox(layoutSpacer(), widget.NewButton("Close", func() { a.visible["settings"] = false; w.Hide() }), save))))
}
