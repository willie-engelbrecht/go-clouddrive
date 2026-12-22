package ui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"go-clouddrive/internal/client/core"
	"go-clouddrive/internal/client/platform"
	"go-clouddrive/internal/shared/proto"
)

// showVaults lists the vaults to unlock, lock and share, and creates new
// ones.
func (a *App) showVaults() {
	a.freshWindow("vaults", "Vaults – Go-CloudDrive", fyne.NewSize(600, 420), a.buildVaults)
}

func (a *App) buildVaults(w fyne.Window) {
	msg := widget.NewLabel("")
	msg.Wrapping = fyne.TextWrapWord
	list := container.NewVBox()
	a.refreshVaults = func() {
		list.RemoveAll()
		vaults := a.c.Vaults()
		for _, v := range vaults {
			list.Add(a.vaultRow(v))
		}
		if len(vaults) == 0 {
			list.Add(widget.NewLabel("You have no vaults yet."))
		}
	}

	name := widget.NewEntry()
	name.SetPlaceHolder("name of a new vault")
	pass, repeat := widget.NewPasswordEntry(), widget.NewPasswordEntry()
	pass.SetPlaceHolder("password (at least 8 characters)")
	repeat.SetPlaceHolder("repeat the password")
	var create *widget.Button
	create = widget.NewButton("Create vault", func() {
		switch {
		case strings.TrimSpace(name.Text) == "":
			msg.SetText("Enter a name for the vault.")
			return
		case pass.Text != repeat.Text:
			msg.SetText("The passwords differ.")
			return
		}
		msg.SetText("Creating…")
		create.Disable()
		n, pw := name.Text, pass.Text
		a.call(func(ctx context.Context) error { _, err := a.c.CreateVault(ctx, n, pw); return err }, func(err error) {
			create.Enable()
			if err != nil {
				msg.SetText(err.Error())
				return
			}
			name.SetText("")
			pass.SetText("")
			repeat.SetText("")
			msg.SetText("Created. Unlock the vault to put files in it.")
			a.refreshVaults()
		})
	})
	create.Importance = widget.HighImportance

	intro := widget.NewLabel("A vault is a folder with its own password. Its files are on this computer\nonly while it is unlocked. Your recovery key opens it too.")
	w.SetContent(container.NewPadded(container.NewBorder(
		container.NewVBox(intro, widget.NewSeparator()),
		container.NewVBox(widget.NewSeparator(), name, container.NewGridWithColumns(2, pass, repeat),
			action(container.NewHBox(layoutSpacer(), create)), msg), nil, nil,
		container.NewVScroll(list))))
	a.refreshVaults()
}

// vaultRow shows a vault and what can be done with it.
func (a *App) vaultRow(v core.Vault) fyne.CanvasObject {
	icon, state := theme.LoginIcon(), "locked"
	if v.Unlocked {
		icon, state = theme.FolderOpenIcon(), "unlocked"
	}
	if v.Role != "owner" {
		state += ", shared with you"
	}
	label := widget.NewLabel(v.Name + "  (" + state + ")")
	label.Truncation = fyne.TextTruncateEllipsis
	buttons := container.NewHBox()
	if v.Unlocked {
		buttons.Add(widget.NewButton("Open", func() { a.openVault(v.ID) }))
		buttons.Add(widget.NewButton("Lock", func() { a.lockVaults(v.ID) }))
	} else {
		unlock := widget.NewButton("Unlock…", func() { a.openVault(v.ID) })
		unlock.Importance = widget.HighImportance
		buttons.Add(unlock)
	}
	if v.Role == "owner" {
		buttons.Add(widget.NewButton("Password…", func() { a.showVaultPassword(v, "") }))
		buttons.Add(widget.NewButton("Share…", func() { a.showSharingOf(v.ID) }))
	} else {
		buttons.Add(widget.NewButton("Members…", func() { a.showSharingOf(v.ID) }))
	}
	return container.NewBorder(nil, nil, widget.NewIcon(icon), action(buttons), label)
}

// vaultsChanged updates what shows the vaults' state.
func (a *App) vaultsChanged() {
	if a.windows["vaults"] != nil {
		a.refreshVaults()
	}
	a.updateStatus(a.c.Status())
}

// openVault opens a vault's folder, asking for its password if it is locked.
func (a *App) openVault(id int64) {
	var v core.Vault
	for _, x := range a.c.Vaults() {
		if x.ID == id {
			v = x
		}
	}
	if v.ID == 0 {
		a.notify("Vault", "This vault is not available. Check that you are signed in and that syncing is started.")
		return
	}
	if v.Unlocked {
		if err := platform.OpenFolder(v.Folder); err != nil {
			a.notify("Cannot open folder", err.Error())
		}
		return
	}
	a.openVaultWindow(v)
}

func (a *App) openVaultWindow(v core.Vault) {
	a.freshWindow("unlock-"+strconv.FormatInt(v.ID, 10), "Unlock vault – Go-CloudDrive", fyne.NewSize(420, 200), func(w fyne.Window) {
		a.buildUnlock(w, v)
	})
}

func (a *App) buildUnlock(w fyne.Window, v core.Vault) {
	closeWin := func() { delete(a.windows, "unlock-"+strconv.FormatInt(v.ID, 10)); w.Close() }
	title := widget.NewLabelWithStyle("Password of the vault \""+v.Name+"\"", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	title.Truncation = fyne.TextTruncateEllipsis
	pass := widget.NewPasswordEntry()
	pass.SetPlaceHolder("password, or your recovery key")
	msg := widget.NewLabel("")
	msg.Wrapping = fyne.TextWrapWord
	var unlock *widget.Button
	submit := func() {
		if unlock.Disabled() || pass.Text == "" {
			return
		}
		unlock.Disable()
		msg.SetText("Unlocking…")
		pw := pass.Text
		p := &windowPrompter{a: a, text: "Enter your encryption passphrase once to open vaults on this computer."}
		var viaRecovery bool
		a.call(func(ctx context.Context) (err error) {
			defer p.close()
			viaRecovery, err = a.c.UnlockVault(ctx, p, v.ID, pw)
			return
		}, func(err error) {
			unlock.Enable()
			if err != nil {
				msg.SetText(err.Error())
				w.Canvas().Focus(pass)
				return
			}
			a.vaultOpenedAt = time.Now()
			closeWin()
			a.vaultsChanged()
			if viaRecovery && v.Role == "owner" {
				a.showVaultPassword(v, pw)
				return
			}
			a.openVault(v.ID)
		})
	}
	unlock = widget.NewButton("Unlock", submit)
	unlock.Importance = widget.HighImportance
	pass.OnSubmitted = func(string) { submit() }
	w.SetContent(container.NewPadded(container.NewVBox(title, pass, msg,
		action(container.NewHBox(layoutSpacer(), widget.NewButton("Cancel", closeWin), unlock)))))
	fitHeight(w, 420)
	w.Canvas().Focus(pass)
}

// showVaultPassword changes a vault's password. recovery is the recovery
// key if the user just opened the vault with it.
func (a *App) showVaultPassword(v core.Vault, recovery string) {
	a.freshWindow("vault-password", "Vault password – Go-CloudDrive", fyne.NewSize(460, 280), func(w fyne.Window) {
		closeWin := func() { delete(a.windows, "vault-password"); w.Close() }
		text := "Choose a new password for the vault \"" + v.Name + "\". Everyone you share it with needs the new one."
		current, pass, repeat := widget.NewPasswordEntry(), widget.NewPasswordEntry(), widget.NewPasswordEntry()
		current.SetPlaceHolder("or your recovery key")
		form := widget.NewForm()
		if recovery != "" {
			text = "You opened the vault with your recovery key. " + text
			current.SetText(recovery)
		} else {
			form.Append("Current password", current)
		}
		form.Append("New password", pass)
		form.Append("Repeat", repeat)
		info := widget.NewLabel(text)
		info.Wrapping = fyne.TextWrapWord
		msg := widget.NewLabel("")
		msg.Wrapping = fyne.TextWrapWord
		var save *widget.Button
		save = widget.NewButton("Change password", func() {
			if pass.Text != repeat.Text {
				msg.SetText("The passwords differ.")
				return
			}
			save.Disable()
			msg.SetText("Changing…")
			cur, pw := current.Text, pass.Text
			p := &windowPrompter{a: a, text: "Enter your encryption passphrase once to change the vault's password."}
			a.call(func(ctx context.Context) error {
				defer p.close()
				return a.c.ChangeVaultPassword(ctx, p, v.ID, cur, pw)
			}, func(err error) {
				save.Enable()
				if err != nil {
					msg.SetText(err.Error())
					return
				}
				closeWin()
				a.notify("Vault password changed", "Use the new password for \""+v.Name+"\" on all your computers.")
			})
		})
		save.Importance = widget.HighImportance
		w.SetContent(container.NewPadded(container.NewVBox(info, form, msg,
			action(container.NewHBox(layoutSpacer(), widget.NewButton("Cancel", closeWin), save)))))
		fitHeight(w, 460)
	})
}

// lockVaults locks the given vaults (all if none are given) in the
// background and says if files had to stay.
func (a *App) lockVaults(ids ...int64) {
	go func() {
		a.lockVaultsNow(core.VaultLockTimeout, ids...)
		fyne.Do(a.vaultsChanged)
	}()
}

func (a *App) lockVaultsNow(timeout time.Duration, ids ...int64) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	left, err := a.c.LockVaults(ctx, ids...)
	switch {
	case err != nil:
		a.log.Error("lock vaults", "err", err)
		fyne.Do(func() { a.notify("Vault", "The vault was not locked properly: "+err.Error()) })
	case left > 0:
		fyne.Do(func() {
			a.notify("Vault locked, but files remain", fmt.Sprintf("%d file%s could not be removed, because of changes that are not uploaded "+
				"or because a program has them open. Unlock the vault again to sync them.", left, plural(left)))
		})
	}
}

// vaultLoop locks the vaults when the screen is locked or the computer was
// not used for the chosen time.
func (a *App) vaultLoop() {
	for range time.Tick(5 * time.Second) {
		if !a.c.AnyUnlocked() {
			continue
		}
		lock := platform.ScreenLocked()
		if m := a.c.Cfg.VaultLockMinutes; m > 0 && !lock {
			idle, ok := platform.IdleTime()
			if !ok { // cannot tell here: count from unlocking
				fyne.DoAndWait(func() { idle = time.Since(a.vaultOpenedAt) })
			}
			lock = idle >= time.Duration(m)*time.Minute
		}
		if lock {
			a.log.Info("locking vaults: the computer is not in use")
			a.lockVaultsNow(core.VaultLockTimeout)
			fyne.Do(a.vaultsChanged)
		}
	}
}

// ---- opening a vault from its shortcut ----

// The shortcut runs a second gocd process, which hands the request to the
// running one over a local socket in the user's configuration folder.
func socketPath(cfgDir string) string { return filepath.Join(cfgDir, "ui.sock") }

// SendOpenVault asks the running client to open a vault; it fails if none
// is running.
func SendOpenVault(cfgDir string, id int64) error {
	conn, err := net.DialTimeout("unix", socketPath(cfgDir), 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	platform.AllowForeground()
	_, err = fmt.Fprintf(conn, "open-vault %d\n", id)
	return err
}

// listen serves SendOpenVault. Only one client runs per configuration
// folder, so a socket that exists is left over.
func (a *App) listen() {
	p := socketPath(a.cfgDir)
	os.Remove(p)
	l, err := net.Listen("unix", p)
	if err != nil {
		a.log.Warn("vault shortcuts do not work", "err", err)
		return
	}
	for {
		conn, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(time.Second)
			continue
		}
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		line, _ := bufio.NewReader(conn).ReadString('\n')
		conn.Close()
		if id, ok := strings.CutPrefix(strings.TrimSpace(line), "open-vault "); ok {
			if n, err := strconv.ParseInt(id, 10, 64); err == nil {
				fyne.Do(func() { a.openVault(n) })
			}
		}
	}
}

// showSharingOf opens the sharing window for one folder or vault.
func (a *App) showSharingOf(id int64) {
	if w := a.windows["sharing"]; w != nil {
		delete(a.windows, "sharing")
		w.Close()
	}
	a.shareID = id
	a.showSharing()
}

// shareName is how the sharing window lists a folder.
func shareName(sp proto.Space) string {
	if sp.Vault {
		return sp.Name + "  (vault, " + roleNames[sp.Role] + ")"
	}
	return sp.Name + "  (" + roleNames[sp.Role] + ")"
}
