package ui

import (
	"embed"
	"image/color"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/theme"

	"go-clouddrive/internal/shared/season"
)

//go:embed icons/*.png icons/*.ico
var iconFS embed.FS

func iconResource(name string) fyne.Resource {
	b, err := iconFS.ReadFile("icons/" + name + ".png")
	if err != nil {
		panic(err)
	}
	return fyne.NewStaticResource(name+".png", b)
}

// now is the clock that picks the seasonal icons; tests set it.
var now = time.Now

// logoResource is the logo, in windows and as their icon: with a Christmas
// hat from 10 to 31 December, by this computer's date.
func logoResource() fyne.Resource {
	if season.Christmas(now()) {
		return iconResource("logo-xmas")
	}
	return iconResource("app")
}

// Brand colours (blue), shared with the web UI.
var (
	brand600 = color.NRGBA{0x1e, 0x6f, 0xd9, 0xff}
	brand500 = color.NRGBA{0x3d, 0x8b, 0xf2, 0xff}
	// Chart series: validated categorical slots 1 and 2 (light / dark).
	seriesUp   = [2]color.NRGBA{{0x25, 0x7d, 0xe0, 0xff}, {0x33, 0x8c, 0xed, 0xff}}
	seriesDown = [2]color.NRGBA{{0xf4, 0x72, 0x30, 0xff}, {0xe7, 0x66, 0x24, 0xff}}
	statusGood = color.NRGBA{0x1b, 0x87, 0x3f, 0xff}
	statusBad  = color.NRGBA{0xc6, 0x28, 0x28, 0xff}
	// Success text on a light background: darker than Fyne's default green
	// (contrast 6.6:1 on white).
	successLight = color.NRGBA{0x14, 0x6c, 0x31, 0xff}
	// Performance tiles: dark blue cards with light text, in both variants.
	tileBg      = color.NRGBA{0x0d, 0x47, 0xa1, 0xff}
	tileText    = color.NRGBA{0xff, 0xff, 0xff, 0xff}
	tileCaption = color.NRGBA{0xc9, 0xdc, 0xfa, 0xff}
)

// blueTheme is Fyne's default theme with the Go-CloudDrive blue accents.
type blueTheme struct{}

func (blueTheme) Color(n fyne.ThemeColorName, v fyne.ThemeVariant) color.Color {
	switch n {
	case theme.ColorNamePrimary, theme.ColorNameHyperlink:
		if v == theme.VariantDark {
			return brand500
		}
		return brand600
	case theme.ColorNameFocus:
		return color.NRGBA{0x1e, 0x6f, 0xd9, 0x66}
	case theme.ColorNameSelection:
		return color.NRGBA{0x1e, 0x6f, 0xd9, 0x40}
	case theme.ColorNameSuccess:
		if v != theme.VariantDark {
			return successLight
		}
	}
	return theme.DefaultTheme().Color(n, v)
}

func (blueTheme) Font(s fyne.TextStyle) fyne.Resource     { return theme.DefaultTheme().Font(s) }
func (blueTheme) Icon(n fyne.ThemeIconName) fyne.Resource { return theme.DefaultTheme().Icon(n) }
func (blueTheme) Size(n fyne.ThemeSizeName) float32       { return theme.DefaultTheme().Size(n) }

// smallText is blueTheme with smaller text, for dense windows.
type smallText struct{ blueTheme }

func (t smallText) Size(n fyne.ThemeSizeName) float32 {
	if n == theme.SizeNameText {
		return 11 // default 14
	}
	return t.blueTheme.Size(n)
}

// tableText is smallText without padding around the text of table cells.
type tableText struct{ smallText }

func (t tableText) Size(n fyne.ThemeSizeName) float32 {
	if n == theme.SizeNameInnerPadding {
		return 0
	}
	return t.smallText.Size(n)
}

// fitHeight makes a window exactly as tall as its content at the given
// width, and fixed, so no empty space shows below the buttons. It lays the
// content out at that width first, so wrapped labels count their lines.
func fitHeight(w fyne.Window, width float32) {
	w.Resize(fyne.NewSize(width, w.Content().MinSize().Height))
	w.Resize(fyne.NewSize(width, w.Content().MinSize().Height))
	w.SetFixedSize(true)
}

// variantIndex is 1 in dark mode, for picking series colours.
func variantIndex() int {
	if fyne.CurrentApp().Settings().ThemeVariant() == theme.VariantDark {
		return 1
	}
	return 0
}

// actionButton gives buttons the brand blue background and white text, so
// all buttons look the same. It turns all text white, so it wraps only
// buttons or rows of buttons. Theme is the theme around them.
type actionButton struct{ fyne.Theme }

func (t actionButton) Color(n fyne.ThemeColorName, v fyne.ThemeVariant) color.Color {
	switch n {
	case theme.ColorNameButton, theme.ColorNamePrimary:
		if v == theme.VariantDark {
			return brand500
		}
		return brand600
	case theme.ColorNameForeground, theme.ColorNameForegroundOnPrimary:
		return color.NRGBA{0xff, 0xff, 0xff, 0xff}
	}
	return t.Theme.Color(n, v)
}

// action shows a button, or a row of only buttons, in the blue button style.
func action(o fyne.CanvasObject) fyne.CanvasObject {
	return container.NewThemeOverride(o, actionButton{blueTheme{}})
}
