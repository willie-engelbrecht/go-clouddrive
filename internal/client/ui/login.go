package ui

import (
	"context"
	"errors"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/widget"
)

func layoutSpacer() fyne.CanvasObject { return layout.NewSpacer() }

// showLogin shows the sign-in window.
func (a *App) showLogin() {
	if w, ok := a.windows["login"]; ok {
		w.Show()
		w.RequestFocus()
		return
	}
	w := a.window("login", "Sign in – Go-CloudDrive", fyne.NewSize(460, 420), func(w fyne.Window) {})
	cfg := a.c.Cfg

	server := widget.NewEntry()
	server.SetPlaceHolder("https://cloud.example.com:8443")
	server.SetText(cfg.ServerURL)
	user := widget.NewEntry()
	user.SetText(cfg.Username)
	token := widget.NewPasswordEntry()
	token.SetPlaceHolder("gcd_…  (from your administrator)")
	folder := widget.NewEntry()
	folder.SetText(cfg.SyncDir)
	browse := widget.NewButton("Browse…", func() {
		d := dialog.NewFolderOpen(func(u fyne.ListableURI, err error) {
			if u != nil {
				folder.SetText(u.Path())
			}
		}, w)
		d.Show()
	})
	errLabel := widget.NewLabel("")
	errLabel.Wrapping = fyne.TextWrapWord
	errLabel.Importance = widget.DangerImportance
	progress := widget.NewProgressBarInfinite()
	progress.Hide()

	logo := canvas.NewImageFromResource(iconResource("app"))
	logo.SetMinSize(fyne.NewSize(56, 56))
	logo.FillMode = canvas.ImageFillContain
	title := widget.NewLabelWithStyle("Sign in to Go-CloudDrive", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	sub := widget.NewLabel("Use the username and token your\nadministrator created for you.")

	var signIn *widget.Button
	signIn = widget.NewButton("Sign in", func() {
		errLabel.SetText("")
		if strings.TrimSpace(server.Text) == "" || strings.TrimSpace(user.Text) == "" || strings.TrimSpace(token.Text) == "" {
			errLabel.SetText("Please fill in server, username and token.")
			return
		}
		cfg.SyncDir = strings.TrimSpace(folder.Text)
		signIn.Disable()
		progress.Show()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			err := a.c.Login(ctx, server.Text, user.Text, token.Text, &guiPrompter{a: a, parent: w})
			fyne.Do(func() {
				signIn.Enable()
				progress.Hide()
				if err != nil {
					errLabel.SetText(err.Error())
					return
				}
				token.SetText("")
				w.Hide()
				a.notify("Signed in", "Go-CloudDrive is syncing "+cfg.SyncDir)
				if cfg.MustChangePassphrase {
					a.showChangePassphrase("You signed in with your recovery key. Choose a new passphrase.", false)
				}
			})
			if err == nil {
				a.startSync()
			}
		}()
	})
	signIn.Importance = widget.HighImportance

	form := widget.NewForm(
		widget.NewFormItem("Server", server),
		widget.NewFormItem("Username", user),
		widget.NewFormItem("Token", token),
		widget.NewFormItem("Sync folder", container.NewBorder(nil, nil, nil, action(browse), folder)),
	)
	w.SetContent(container.NewPadded(container.NewVBox(
		container.NewHBox(logo, container.NewVBox(title, sub)),
		widget.NewSeparator(),
		form,
		progress,
		errLabel,
		action(container.NewHBox(layoutSpacer(), signIn)),
	)))
	fitHeight(w, 460)
	w.Canvas().Focus(server)
}

// guiPrompter answers core.Prompter questions with dialogs. Its methods run
// on the login goroutine and block until the user answers.
type guiPrompter struct {
	a      *App
	parent fyne.Window
}

var errCancelled = errors.New("cancelled")

func (p *guiPrompter) TrustCertificate(fp string, changed bool) bool {
	ch := make(chan bool, 1)
	fyne.Do(func() {
		d := dialog.NewCustomConfirm("Trust this server?", "Trust", "Cancel",
			trustContent(fp, changed), func(ok bool) { ch <- ok }, p.parent)
		d.Resize(fyne.NewSize(440, 320))
		d.Show()
	})
	return <-ch
}

// showTrust asks, in a window of its own, whether to trust the server's
// certificate that syncing found untrusted (core.Client.OnUntrustedCert).
// Closing the window leaves the certificate untrusted until the next start.
func (a *App) showTrust(fp string, changed bool) {
	w := a.fyne.NewWindow("Trust this server?")
	w.SetIcon(iconResource("app"))
	trust := widget.NewButton("Trust", func() {
		w.Close()
		go func() {
			if err := a.c.TrustCertificate(fp); err != nil {
				fyne.Do(func() { a.notify("Go-CloudDrive", "Could not trust the certificate: "+err.Error()) })
			}
		}()
	})
	trust.Importance = widget.HighImportance
	w.SetContent(container.NewPadded(container.NewVBox(trustContent(fp, changed),
		action(container.NewHBox(layoutSpacer(), widget.NewButton("Cancel", w.Close), trust)))))
	fitHeight(w, 460)
	w.CenterOnScreen()
	w.Show()
	w.RequestFocus()
}

// trustContent explains a certificate to trust and shows its fingerprint.
func trustContent(fp string, changed bool) fyne.CanvasObject {
	pretty := strings.ToUpper(fp)
	var groups []string
	for i := 0; i < len(pretty); i += 16 {
		groups = append(groups, pretty[i:min(i+16, len(pretty))])
	}
	text := "The server uses a certificate that is not signed by a known authority " +
		"(for example a self-signed certificate).\n\nOnly continue if this fingerprint matches the one " +
		"your administrator gave you:"
	if changed {
		text = "The server's certificate has changed since this computer last connected. That is expected " +
			"after the server was reinstalled or got a new certificate; otherwise someone may be " +
			"intercepting the connection.\n\nOnly continue if this fingerprint matches the one on the " +
			"server's Install clients page, or the one your administrator gave you:"
	}
	msg := widget.NewLabel(text)
	msg.Wrapping = fyne.TextWrapWord
	fpLabel := widget.NewLabelWithStyle(strings.Join(groups, "\n"), fyne.TextAlignLeading, fyne.TextStyle{Monospace: true})
	return container.NewVBox(msg, fpLabel)
}

func (p *guiPrompter) NewPassphrase() (string, error) {
	type result struct {
		s  string
		ok bool
	}
	ch := make(chan result, 1)
	fyne.Do(func() {
		a, b := widget.NewPasswordEntry(), widget.NewPasswordEntry()
		info := widget.NewLabel("Your files are encrypted on this computer before they are uploaded. " +
			"Choose a passphrase: every computer you sign in on will ask for it.\n\n" +
			"Nobody, not even the administrator, can recover your files without it.")
		info.Wrapping = fyne.TextWrapWord
		var d *dialog.FormDialog
		d = dialog.NewForm("Choose an encryption passphrase", "Save", "Cancel", []*widget.FormItem{
			widget.NewFormItem("", info),
			widget.NewFormItem("Passphrase", a),
			widget.NewFormItem("Repeat", b),
		}, func(ok bool) { ch <- result{a.Text, ok} }, p.parent)
		a.Validator = func(s string) error {
			if len(s) < 8 {
				return errors.New("at least 8 characters")
			}
			return nil
		}
		b.Validator = func(s string) error {
			if s != a.Text {
				return errors.New("does not match")
			}
			return nil
		}
		d.Resize(fyne.NewSize(460, 360))
		d.Show()
	})
	r := <-ch
	if !r.ok {
		return "", errCancelled
	}
	return r.s, nil
}

func (p *guiPrompter) Passphrase(retry bool) (string, error) {
	type result struct {
		s  string
		ok bool
	}
	ch := make(chan result, 1)
	fyne.Do(func() {
		e := widget.NewPasswordEntry()
		msg := "Enter your encryption passphrase. If it was changed on another computer, enter the new one."
		if retry {
			msg = "That passphrase is not correct. Please try again."
		}
		info := widget.NewLabel(msg)
		info.Wrapping = fyne.TextWrapWord
		d := dialog.NewForm("Encryption passphrase", "Unlock", "Cancel", []*widget.FormItem{
			widget.NewFormItem("", info),
			widget.NewFormItem("Passphrase", e),
		}, func(ok bool) { ch <- result{e.Text, ok} }, p.parent)
		d.Resize(fyne.NewSize(440, 220))
		d.Show()
	})
	r := <-ch
	if !r.ok {
		return "", errCancelled
	}
	return r.s, nil
}

// ShowRecoveryKey shows the new account's recovery key and waits until the
// user closed it.
func (p *guiPrompter) ShowRecoveryKey(key string) {
	done := make(chan struct{})
	fyne.Do(func() {
		p.a.showRecoveryKeyThen(key, "Your encryption is set up.", func() { close(done) })
	})
	<-done
}
