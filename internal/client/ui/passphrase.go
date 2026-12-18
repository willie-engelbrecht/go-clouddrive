package ui

import (
	"context"
	"errors"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
)

// showChangePassphrase lets the user choose a new encryption passphrase,
// optionally re-encrypting every file with new keys. reason, if set, says
// why it was opened (an administrator's request).
func (a *App) showChangePassphrase(reason string, reencrypt bool) {
	if w, ok := a.windows["passphrase"]; ok {
		w.Show()
		w.RequestFocus()
		return
	}
	w := a.fyne.NewWindow("Change encryption passphrase – Go-CloudDrive")
	w.SetIcon(iconResource("app"))
	w.Resize(fyne.NewSize(500, 380))
	a.windows["passphrase"] = w
	closeWin := func() {
		delete(a.windows, "passphrase")
		w.Close()
	}
	w.SetCloseIntercept(closeWin)

	text := "Choose a new passphrase. You do not need the old one: this computer already holds your keys. " +
		"Your other computers will ask for the new passphrase when they need it."
	if reason != "" {
		text = reason + "\n\n" + text
	}
	info := widget.NewLabel(text)
	info.Wrapping = fyne.TextWrapWord
	pass, repeat := widget.NewPasswordEntry(), widget.NewPasswordEntry()
	reenc := widget.NewCheck("Also re-encrypt all my files with new keys", nil)
	reenc.SetChecked(reencrypt)
	hint := widget.NewLabel("Every file is downloaded and uploaded once, in the background. " +
		"Your other computers must enter the new passphrase to read the re-encrypted files.")
	hint.Wrapping = fyne.TextWrapWord
	hint.Importance = widget.LowImportance
	msg := widget.NewLabel("")
	msg.Wrapping = fyne.TextWrapWord
	msg.Importance = widget.DangerImportance
	progress := widget.NewProgressBarInfinite()
	progress.Hide()

	var change *widget.Button
	change = widget.NewButton("Change passphrase", func() {
		switch {
		case len(pass.Text) < 8:
			msg.SetText("The passphrase needs at least 8 characters.")
			return
		case pass.Text != repeat.Text:
			msg.SetText("The passphrases differ.")
			return
		}
		msg.SetText("")
		change.Disable()
		progress.Show()
		newPass, re := pass.Text, reenc.Checked
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			err := a.c.ChangePassphrase(ctx, newPass, re)
			fyne.Do(func() {
				change.Enable()
				progress.Hide()
				if err != nil {
					msg.SetText(err.Error())
					return
				}
				closeWin()
				done := "Use the new passphrase on your other computers."
				if re {
					done = "Your files are being re-encrypted in the background. " + done
				}
				a.notify("Encryption passphrase changed", done)
			})
		}()
	})
	change.Importance = widget.HighImportance
	form := widget.NewForm(
		widget.NewFormItem("New passphrase", pass),
		widget.NewFormItem("Repeat", repeat),
	)
	w.SetContent(container.NewPadded(container.NewVBox(info, form, reenc, hint, progress, msg,
		container.NewHBox(layoutSpacer(), widget.NewButton("Cancel", closeWin), change))))
	fitHeight(w, 500)
	w.CenterOnScreen()
	w.Show()
	w.Canvas().Focus(pass)
}

// keysLoop notices key changes made on other devices (and asks for the new
// passphrase when this device needs it) and administrator requests for a
// new passphrase.
func (a *App) keysLoop() {
	// After the user cancels the unlock prompt, or was shown the
	// administrator's request, they are left alone for an hour.
	var cancelledAt, requestedAt time.Time
	for {
		time.Sleep(30 * time.Second)
		if !a.c.LoggedIn() || time.Since(cancelledAt) < time.Hour {
			continue
		}
		p := &windowPrompter{a: a}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		req, err := a.c.CheckKeys(ctx, p)
		cancel()
		p.close()
		if err != nil {
			if errors.Is(err, errCancelled) {
				cancelledAt = time.Now()
				a.log.Info("new passphrase not entered; asking again in an hour")
			} else if p.asked {
				fyne.Do(func() { a.notify("Encryption keys", err.Error()) })
			}
			continue
		}
		if req != "" && time.Since(requestedAt) > time.Hour {
			requestedAt = time.Now()
			fyne.Do(func() {
				a.showChangePassphrase("Your administrator asked you to choose a new encryption passphrase.", req == "reencrypt")
			})
		}
	}
}

// windowPrompter asks for the passphrase in a window of its own, opened on
// first use (the tray app has no window to attach a dialog to).
type windowPrompter struct {
	a     *App
	w     fyne.Window
	asked bool
}

func (p *windowPrompter) TrustCertificate(string) bool   { return false }
func (p *windowPrompter) NewPassphrase() (string, error) { return "", errCancelled }

func (p *windowPrompter) Passphrase(retry bool) (string, error) {
	p.asked = true
	if p.w == nil {
		ch := make(chan fyne.Window, 1)
		fyne.Do(func() {
			w := p.a.fyne.NewWindow("Unlock – Go-CloudDrive")
			w.SetIcon(iconResource("app"))
			w.Resize(fyne.NewSize(480, 260))
			l := widget.NewLabel("Your encryption passphrase was changed on another computer.\nEnter the new one to keep syncing.")
			w.SetContent(container.NewPadded(l))
			w.CenterOnScreen()
			w.Show()
			ch <- w
		})
		p.w = <-ch
	}
	return (&guiPrompter{a: p.a, parent: p.w}).Passphrase(retry)
}

func (p *windowPrompter) close() {
	if w := p.w; w != nil {
		fyne.Do(w.Close)
	}
}
