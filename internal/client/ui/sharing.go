package ui

import (
	"context"
	"errors"
	"fmt"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"

	"go-clouddrive/internal/client/core"
	"go-clouddrive/internal/shared/proto"
)

// freshWindow opens a window built anew each time, or shows it if it is
// open already.
func (a *App) freshWindow(name, title string, size fyne.Size, build func(w fyne.Window)) {
	a.window(name, title, size, func(w fyne.Window) {
		w.SetCloseIntercept(func() {
			delete(a.windows, name)
			w.Close()
		})
		build(w)
	})
}

// call runs a server request in the background, then done on the UI thread.
func (a *App) call(f func(ctx context.Context) error, done func(error)) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		err := core.ErrNotLoggedIn
		if a.c.API() != nil {
			err = f(ctx)
		}
		fyne.Do(func() { done(err) })
	}()
}

var roleNames = map[string]string{"owner": "owner", "editor": "can edit", "viewer": "can view"}

// showSharing manages shared folders and who has access to them.
func (a *App) showSharing() {
	a.freshWindow("sharing", "Shared folders – Go-CloudDrive", fyne.NewSize(560, 520), a.buildSharing)
}

func (a *App) buildSharing(w fyne.Window) {
	msg := widget.NewLabel("")
	msg.Wrapping = fyne.TextWrapWord
	members := container.NewVBox()
	folderSel := widget.NewSelect(nil, nil)
	folderSel.PlaceHolder = "(no shared folders yet)"
	user := widget.NewEntry()
	user.SetPlaceHolder("username")
	role := widget.NewSelect([]string{"can edit", "can view"}, nil)
	role.SetSelected("can edit")
	var shares []proto.Space
	var refresh func(selectID int64)
	var showMembers func()

	current := func() *proto.Space {
		if i := folderSel.SelectedIndex(); i >= 0 && i < len(shares) {
			return &shares[i]
		}
		return nil
	}
	report := func(ok string) func(error) {
		return func(err error) {
			switch {
			case errors.Is(err, errCancelled):
				msg.SetText("")
			case err != nil:
				msg.SetText(err.Error())
			default:
				msg.SetText(ok)
				showMembers()
			}
		}
	}

	invite := widget.NewButton("Invite", func() {
		sp, name, r := current(), user.Text, "editor"
		if sp == nil {
			return
		}
		if role.Selected == "can view" {
			r = "viewer"
		}
		msg.SetText("Inviting…")
		done := "Done. The folder appears on their computers shortly."
		if sp.Vault {
			done = "Done. They also need the vault's password: tell them yourself, not through Go-CloudDrive."
		}
		a.call(func(ctx context.Context) error { return a.c.Invite(ctx, sp.ID, name, r) }, report(done))
	})
	invite.Importance = widget.HighImportance
	inviteRow := container.NewBorder(nil, nil, nil, container.NewHBox(role, action(invite)), user)
	leave := widget.NewButton("Leave or delete…", nil)
	leaveBox := action(leave)

	showMembers = func() {
		members.RemoveAll()
		sp := current()
		if sp == nil {
			inviteRow.Hide()
			leaveBox.Hide()
			return
		}
		owner := sp.Role == "owner"
		leaveBox.Show()
		if owner {
			inviteRow.Show()
		} else {
			inviteRow.Hide()
		}
		var ms []proto.Member
		a.call(func(ctx context.Context) (err error) { ms, err = a.c.API().Members(ctx, sp.ID); return }, func(err error) {
			if cur := current(); cur == nil || cur.ID != sp.ID {
				return
			}
			if err != nil {
				msg.SetText(err.Error())
				return
			}
			members.RemoveAll()
			for _, m := range ms {
				row := container.NewHBox(widget.NewLabel(m.Username), layoutSpacer(), widget.NewLabel(roleNames[m.Role]))
				if owner && m.Role != "owner" {
					row.Add(action(widget.NewButton("Remove", func() {
						a.confirm("Remove", fmt.Sprintf("Stop sharing %q with %s?\nThey keep the files already on their computers.", sp.Name, m.Username), func() {
							a.call(func(ctx context.Context) error { return a.c.API().RemoveMember(ctx, sp.ID, m.UserID) }, report(m.Username+" was removed."))
						})
					})))
				}
				members.Add(row)
			}
		})
	}
	folderSel.OnChanged = func(string) { msg.SetText(""); showMembers() }
	leave.OnTapped = func() {
		sp := current()
		if sp == nil {
			return
		}
		title, text := "Leave folder", fmt.Sprintf("Leave %q? Your local copy moves out of the sync folder.", sp.Name)
		if sp.Vault {
			text = fmt.Sprintf("Leave the vault %q? Its files are removed from this computer.", sp.Name)
		}
		if sp.Role == "owner" {
			title, text = "Delete folder", fmt.Sprintf("Delete the shared folder %q for everyone, with its deleted files and earlier versions?\nIt must have no files left.", sp.Name)
		}
		a.confirm(title, text, func() {
			a.call(func(ctx context.Context) error { return a.c.LeaveShare(ctx, *sp) }, func(err error) {
				if err != nil {
					msg.SetText(err.Error())
					return
				}
				refresh(0)
			})
		})
	}
	refresh = func(selectID int64) {
		shares = nil
		var names []string
		sel := 0
		for _, sp := range a.c.Spaces() {
			if sp.Kind != "shared" {
				continue
			}
			if sp.ID == selectID {
				sel = len(shares)
			}
			shares = append(shares, sp)
			// The number keeps the choices distinct if names repeat.
			names = append(names, fmt.Sprintf("%d. %s", len(shares), shareName(sp)))
		}
		folderSel.SetOptions(names)
		folderSel.ClearSelected()
		if len(shares) > 0 {
			folderSel.SetSelectedIndex(sel)
		} else {
			showMembers()
		}
	}

	name := widget.NewEntry()
	name.SetPlaceHolder("name of a new shared folder")
	create := widget.NewButton("Create", func() {
		if name.Text == "" {
			msg.SetText("Enter a name for the folder.")
			return
		}
		msg.SetText("Creating…")
		p := &windowPrompter{a: a, text: "Enter your encryption passphrase to create a shared folder."}
		var sp *proto.Space
		a.call(func(ctx context.Context) (err error) {
			defer p.close()
			sp, err = a.c.CreateShare(ctx, p, name.Text)
			return
		}, func(err error) {
			if err != nil {
				report("")(err)
				return
			}
			name.SetText("")
			refresh(sp.ID)
			msg.SetText("Created. It is in the folder \"Shared\" of your sync folder.")
		})
	})

	intro := widget.NewLabel("Shared folders are encrypted too: only the people you invite can read them.\nThey use the owner's storage quota.")
	w.SetContent(container.NewPadded(container.NewBorder(
		container.NewVBox(intro, container.NewBorder(nil, nil, nil, action(create), name), widget.NewSeparator(),
			container.NewBorder(nil, nil, widget.NewLabel("Folder"), leaveBox, folderSel)),
		container.NewVBox(inviteRow, msg), nil, nil,
		container.NewVScroll(members))))
	refresh(a.shareID)
	a.shareID = 0
}
