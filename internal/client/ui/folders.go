package ui

import (
	"slices"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
)

// showChooseFolders picks the top-level folders synced to this device.
func (a *App) showChooseFolders() {
	a.freshWindow("folders", "Choose folders – Go-CloudDrive", fyne.NewSize(480, 400), a.buildChooseFolders)
}

func (a *App) buildChooseFolders(w fyne.Window) {
	closeWin := func() { delete(a.windows, "folders"); w.Close() }
	folders := a.c.TopFolders()
	checks := make([]*widget.Check, len(folders))
	list := container.NewVBox()
	for i, f := range folders {
		checks[i] = widget.NewCheck(f, nil)
		checks[i].SetChecked(!slices.Contains(a.c.Cfg.Excluded, f))
		list.Add(checks[i])
	}
	if len(folders) == 0 {
		list.Add(widget.NewLabel("There are no folders at the top of your Go-CloudDrive yet."))
	}
	intro := widget.NewLabel("Choose the folders to keep on this computer. Unticked folders stay on the server " +
		"and on your other devices; their copies here are removed, except files with changes not yet synced.")
	intro.Wrapping = fyne.TextWrapWord
	msg := widget.NewLabel("")
	save := widget.NewButton("Save", func() {
		var excluded []string
		for i, c := range checks {
			if !c.Checked {
				excluded = append(excluded, folders[i])
			}
		}
		msg.SetText("Applying…")
		go func() {
			err := a.c.SetExcluded(excluded)
			fyne.Do(func() {
				if err != nil {
					msg.SetText("Could not apply: " + err.Error())
					return
				}
				closeWin()
			})
		}()
	})
	save.Importance = widget.HighImportance
	scroll := container.NewVScroll(list)
	scroll.SetMinSize(fyne.NewSize(0, min(list.MinSize().Height, 300)))
	w.SetContent(container.NewPadded(container.NewVBox(intro, scroll, msg,
		action(container.NewHBox(layoutSpacer(), widget.NewButton("Cancel", closeWin), save)))))
	fitHeight(w, 480)
}
