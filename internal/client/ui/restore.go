package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/storage"
	"fyne.io/fyne/v2/widget"

	"go-clouddrive/internal/shared/proto"
)

// showRestore brings back deleted files and earlier versions.
func (a *App) showRestore() {
	a.freshWindow("restore", "Restore files – Go-CloudDrive", fyne.NewSize(680, 480), a.buildRestore)
}

func (a *App) buildRestore(w fyne.Window) {
	msg := widget.NewLabel("")
	msg.Wrapping = fyne.TextWrapWord

	// Deleted files, per space.
	var ids []int64
	var names []string
	var owned []bool
	locked := map[int64]bool{} // their file names cannot be read
	for _, v := range a.c.Vaults() {
		locked[v.ID] = !v.Unlocked
	}
	for _, sp := range a.c.Spaces() {
		if locked[sp.ID] {
			continue
		}
		n := "My files"
		if sp.Kind != "personal" {
			n = fmt.Sprintf("%d. %s", len(ids), sp.Name)
		}
		ids, names, owned = append(ids, sp.ID), append(names, n), append(owned, sp.Role == "owner")
	}
	where := widget.NewSelect(names, nil)
	search := widget.NewEntry()
	search.SetPlaceHolder("Search by name")
	var loadTrash func()
	trash := a.versionList(msg, func() int64 { return ids[where.SelectedIndex()] }, func() { loadTrash() },
		func(v proto.FileVersion) string {
			return fmt.Sprintf("%s   (%s, deleted %s)", v.Path, humanBytes(v.Size), when(v.ReplacedAt))
		})
	trash.forever = func() bool { i := where.SelectedIndex(); return i >= 0 && owned[i] }
	loadTrash = func() {
		i, q := where.SelectedIndex(), search.Text
		if i < 0 {
			return
		}
		var vs []proto.FileVersion
		a.call(func(ctx context.Context) (err error) { vs, err = a.c.API().Trash(ctx, ids[i], q); return }, func(err error) {
			if where.SelectedIndex() != i || search.Text != q {
				return // a newer search is under way
			}
			if err != nil {
				msg.SetText(err.Error())
				return
			}
			trash.set(vs, "No deleted files found.")
		})
	}
	where.OnChanged = func(string) { loadTrash() }
	search.OnChanged = func(string) { loadTrash() }

	// Earlier versions of one file.
	var space int64
	var rel string
	file := widget.NewLabel("Choose a file in your sync folder to see its earlier versions.")
	file.Truncation = fyne.TextTruncateEllipsis
	var loadVersions func()
	versions := a.versionList(msg, func() int64 { return space }, func() { loadVersions() }, func(v proto.FileVersion) string {
		s := fmt.Sprintf("%s   (changed again %s)", humanBytes(v.Size), when(v.ReplacedAt))
		if v.Device != "" {
			s = "From " + v.Device + ", " + s
		}
		return time.UnixMilli(v.MTime).Local().Format("2006-01-02 15:04") + "   " + s
	})
	loadVersions = func() {
		sp, p := space, rel
		var vs []proto.FileVersion
		a.call(func(ctx context.Context) (err error) { vs, err = a.c.API().Versions(ctx, sp, p); return }, func(err error) {
			if sp != space || p != rel {
				return
			}
			if err != nil {
				msg.SetText(err.Error())
				return
			}
			versions.set(vs, "No earlier versions are kept of this file.")
		})
	}
	choose := widget.NewButton("Choose file…", func() {
		d := dialog.NewFileOpen(func(r fyne.URIReadCloser, err error) {
			if r == nil {
				return
			}
			r.Close()
			sp, p, err := a.c.Locate(r.URI().Path())
			if err != nil {
				msg.SetText(err.Error())
				return
			}
			msg.SetText("")
			space, rel = sp, p
			file.SetText(p)
			loadVersions()
		}, w)
		if l, err := storage.ListerForURI(storage.NewFileURI(a.c.Cfg.SyncDir)); err == nil {
			d.SetLocation(l)
		}
		d.Show()
	})

	tabs := container.NewAppTabs(
		container.NewTabItem("Deleted files", container.NewBorder(
			container.NewBorder(nil, nil, where, nil, search), nil, nil, nil, trash.view)),
		container.NewTabItem("Earlier versions", container.NewBorder(
			container.NewBorder(nil, nil, nil, action(choose), file), nil, nil, nil, versions.view)),
	)
	w.SetContent(container.NewPadded(container.NewBorder(nil, msg, nil, nil, tabs)))
	if len(names) > 0 {
		where.SetSelectedIndex(0)
	} else {
		msg.SetText("Sign in to restore files.")
		return
	}
	for _, l := range locked {
		if l {
			msg.SetText("Unlock a vault to see its files here.")
		}
	}
}

// versionList is a list of versions with a Restore button each.
type versionList struct {
	rows  []proto.FileVersion
	list  *widget.List
	empty *widget.Label
	view  fyne.CanvasObject

	// forever, if set, says whether files can be deleted for good.
	forever func() bool
}

func (l *versionList) set(rows []proto.FileVersion, none string) {
	l.rows = rows
	l.empty.SetText("")
	if len(rows) == 0 {
		l.empty.SetText(none)
	}
	l.list.Refresh()
}

func (a *App) versionList(msg *widget.Label, space func() int64, reload func(), text func(proto.FileVersion) string) *versionList {
	l := &versionList{empty: widget.NewLabel("")}
	l.list = widget.NewList(func() int { return len(l.rows) },
		func() fyne.CanvasObject {
			lb := widget.NewLabel("")
			lb.Truncation = fyne.TextTruncateEllipsis
			return container.NewBorder(nil, nil, nil, action(container.NewHBox(widget.NewButton("Restore", nil), widget.NewButton("Delete forever", nil))), lb)
		},
		func(i widget.ListItemID, o fyne.CanvasObject) {
			v := l.rows[i]
			c := o.(*fyne.Container)
			c.Objects[0].(*widget.Label).SetText(text(v))
			buttons := c.Objects[1].(*container.ThemeOverride).Content.(*fyne.Container)
			del := buttons.Objects[1].(*widget.Button)
			del.Hidden = l.forever == nil || !l.forever()
			del.OnTapped = func() {
				sid := space()
				a.confirm("Delete forever", fmt.Sprintf("Delete %q and its earlier versions from the server for good?\n"+
					"Copies in the server's own backups are not affected.", v.Path), func() {
					a.call(func(ctx context.Context) error { return a.c.API().DeleteForever(ctx, sid, v.ID) }, func(err error) {
						if err != nil {
							msg.SetText("Could not delete: " + err.Error())
							return
						}
						msg.SetText("Deleted for good.")
						reload()
					})
				})
			}
			buttons.Refresh()
			buttons.Objects[0].(*widget.Button).OnTapped = func() {
				sid := space()
				msg.SetText("Restoring…")
				a.call(func(ctx context.Context) error { _, err := a.c.API().Restore(ctx, sid, v.ID, ""); return err }, func(err error) {
					if err != nil {
						msg.SetText("Could not restore: " + err.Error())
						return
					}
					msg.SetText(strings.TrimSpace(v.Path) + " was restored; it syncs to your computers now.")
					reload()
				})
			}
		})
	l.view = container.NewStack(l.list, l.empty)
	return l
}

func when(ms int64) string { return time.UnixMilli(ms).Local().Format("2006-01-02 15:04") }
