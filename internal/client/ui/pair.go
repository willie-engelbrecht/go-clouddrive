package ui

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"net/url"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
	"github.com/skip2/go-qrcode"

	"go-clouddrive/internal/shared/proto"
)

// showPair shows a QR code that signs the Cloud Drive Android app in as
// this user: the server, the username, a one-time code and the pinned
// certificate. The encryption passphrase is typed on the phone.
func (a *App) showPair() {
	a.freshWindow("pair", "Connect a phone – Go-CloudDrive", fyne.NewSize(420, 560), a.buildPair)
}

// pairURL is what the QR code holds.
func pairURL(server, user, code, fingerprint string) string {
	q := url.Values{"s": {server}, "u": {user}, "c": {code}}
	if fingerprint != "" {
		q.Set("fp", fingerprint)
	}
	return "gocd://pair?" + q.Encode()
}

func qrImage(s string) (image.Image, error) {
	png, err := qrcode.Encode(s, qrcode.Medium, 512)
	if err != nil {
		return nil, err
	}
	img, _, err := image.Decode(bytes.NewReader(png))
	return img, err
}

func (a *App) buildPair(w fyne.Window) {
	intro := widget.NewLabel("Open Cloud Drive on your Android phone, choose Scan QR code and point the camera here. " +
		"Then type your encryption passphrase on the phone.")
	intro.Wrapping = fyne.TextWrapWord
	msg := widget.NewLabel("")
	msg.Wrapping = fyne.TextWrapWord
	img := canvas.NewImageFromImage(nil)
	img.FillMode = canvas.ImageFillContain
	img.SetMinSize(fyne.NewSize(300, 300))
	var expires time.Time
	var gen int // the newest code; older timers stop
	var newCode *widget.Button
	var get func()

	var tick func(g int)
	tick = func(g int) {
		if g != gen || a.windows["pair"] != w { // a newer code, or the window closed
			return
		}
		left := time.Until(expires).Round(time.Second)
		if left <= 0 { // expired: show a new code
			img.Image = nil
			img.Refresh()
			get()
			return
		}
		msg.SetText(fmt.Sprintf("Code expires in %d:%02d", int(left.Minutes()), int(left.Seconds())%60))
		time.AfterFunc(time.Second, func() { fyne.Do(func() { tick(g) }) })
	}
	get = func() {
		newCode.Disable()
		msg.SetText("Getting a code…")
		var p *proto.Pairing
		a.call(func(ctx context.Context) error {
			var err error
			p, err = a.c.API().Pairing(ctx)
			return err
		}, func(err error) {
			newCode.Enable()
			if err != nil {
				msg.SetText(err.Error())
				return
			}
			qr, err := qrImage(pairURL(a.c.Cfg.ServerURL, a.c.Cfg.Username, p.Code, a.c.Cfg.PinnedCertSHA256))
			if err != nil {
				msg.SetText(err.Error())
				return
			}
			img.Image = qr
			img.Refresh()
			expires = time.UnixMilli(p.Expires)
			gen++
			tick(gen)
		})
	}
	newCode = widget.NewButton("Generate New Code", get)
	w.SetContent(container.NewPadded(container.NewBorder(intro,
		container.NewVBox(msg, container.NewHBox(action(newCode))), nil, nil, img)))
	get()
}
