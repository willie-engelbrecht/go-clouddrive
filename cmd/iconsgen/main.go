// Command iconsgen renders the Go-CloudDrive icons (app icon, tray state
// icons, web favicon) from SVG sources into PNG and ICO files.
//
// Run from the repository root: go run ./cmd/iconsgen
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/png"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/srwiley/oksvg"
	"github.com/srwiley/rasterx"
)

const (
	trayDir = "internal/client/ui/icons"
	webDir  = "web/static"
)

// trayCloud is the cloud silhouette used by all tray icons (in 64x64
// coordinates; traySVG crops them).
const trayCloud = `<g fill="%s">
  <circle cx="20" cy="36" r="12"/>
  <circle cx="34" cy="27" r="16"/>
  <circle cx="48" cy="38" r="10"/>
  <rect x="20" y="36" width="28" height="12"/>
</g>`

// Tray state glyphs drawn on top of the cloud (white unless stated).
var trayStates = map[string]struct{ cloud, glyph string }{
	"synced": {"#1E6FD9", `<path d="M 24 37 L 31 44 L 43 30" fill="none" stroke="#FFFFFF" stroke-width="5" stroke-linecap="round" stroke-linejoin="round"/>`},
	"syncing": {"#1E6FD9", `<g fill="none" stroke="#FFFFFF" stroke-width="3" stroke-linecap="round">
  <path d="M 26.6 36.7 A 7.5 7.5 0 0 1 40.5 34.25"/><path d="M 41.4 39.3 A 7.5 7.5 0 0 1 27.5 41.75"/></g>
  <path d="M 42.25 37.3 L 43.3 32.05 L 37.2 35.55 Z" fill="#FFFFFF"/><path d="M 25.75 38.7 L 24.7 43.95 L 30.8 40.45 Z" fill="#FFFFFF"/>`},
	"paused":  {"#5C7FAE", `<g fill="#FFFFFF"><rect x="27" y="30" width="5" height="15" rx="1"/><rect x="36" y="30" width="5" height="15" rx="1"/></g>`},
	"error":   {"#1E6FD9", `<circle cx="48" cy="44" r="11" fill="#D32F2F"/><rect x="46" y="37" width="4" height="9" rx="1" fill="#FFFFFF"/><rect x="46" y="48" width="4" height="4" rx="1" fill="#FFFFFF"/>`},
	"offline": {"#9AA5B1", `<path d="M 22 28 L 46 50" stroke="#FFFFFF" stroke-width="5" stroke-linecap="round"/>`},
}

// trayHat is the Christmas hat on the tray cloud (64x64 coordinates), as in
// assets/logo-xmas.svg.
const trayHat = `<defs><linearGradient id="red" x1="0" y1="0" x2="1" y2="1">
  <stop offset="0" stop-color="#EF5350"/><stop offset="1" stop-color="#B71C1C"/></linearGradient></defs>
<g transform="translate(34 19) rotate(15) scale(0.18)">
  <path d="M -44 0 C -40 -40 -10 -78 34 -86 C 30 -60 40 -30 44 0 Z" fill="url(#red)"/>
  <rect x="-50" y="-12" width="100" height="24" rx="12" fill="#FFFFFF" stroke="#C9D3E0" stroke-width="3"/>
  <circle cx="34" cy="-86" r="13" fill="#FFFFFF" stroke="#C9D3E0" stroke-width="3"/>
</g>`

func traySVG(cloud, glyph string) string {
	// The viewBox is cropped to the cloud (x 8-58), so that it fills as
	// much of the small tray square as it can.
	return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="7 3 52 52" width="64" height="64">` +
		fmt.Sprintf(trayCloud, cloud) + glyph + `</svg>`
}

func render(svg string, size int) image.Image {
	icon, err := oksvg.ReadIconStream(strings.NewReader(svg))
	if err != nil {
		log.Fatalf("parse svg: %v", err)
	}
	icon.SetTarget(0, 0, float64(size), float64(size))
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	sc := rasterx.NewScannerGV(size, size, img, img.Bounds())
	icon.Draw(rasterx.NewDasher(size, size, sc), 1)
	return img
}

func pngBytes(img image.Image) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		log.Fatal(err)
	}
	return b.Bytes()
}

func writeFile(path string, data []byte) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		log.Fatal(err)
	}
	fmt.Println("wrote", path)
}

// ico builds a Windows .ico containing PNG-encoded images.
func ico(svg string, sizes ...int) []byte {
	var hdr, body bytes.Buffer
	binary.Write(&hdr, binary.LittleEndian, []uint16{0, 1, uint16(len(sizes))})
	offset := 6 + 16*len(sizes)
	for _, s := range sizes {
		p := pngBytes(render(svg, s))
		dim := byte(s)
		if s >= 256 {
			dim = 0
		}
		hdr.Write([]byte{dim, dim, 0, 0})
		binary.Write(&hdr, binary.LittleEndian, []uint16{1, 32})
		binary.Write(&hdr, binary.LittleEndian, []uint32{uint32(len(p)), uint32(offset)})
		offset += len(p)
		body.Write(p)
	}
	return append(hdr.Bytes(), body.Bytes()...)
}

func main() {
	appSVG, err := os.ReadFile("assets/icon.svg")
	if err != nil {
		log.Fatalf("run from repo root: %v", err)
	}
	app := string(appSVG)

	writeFile("assets/icon.png", pngBytes(render(app, 512)))
	writeFile("assets/icon.ico", ico(app, 16, 24, 32, 48, 64, 128, 256))
	writeFile(filepath.Join(trayDir, "app.png"), pngBytes(render(app, 256)))
	writeFile(filepath.Join(trayDir, "app.ico"), ico(app, 16, 24, 32, 48, 64, 256))
	writeFile(filepath.Join(webDir, "favicon.svg"), appSVG)
	writeFile(filepath.Join(webDir, "favicon.ico"), ico(app, 16, 32, 48))
	writeFile(filepath.Join(webDir, "icon-192.png"), pngBytes(render(app, 192)))

	// The logo from 10 to 31 December (not the favicon or window icons).
	xmasSVG, err := os.ReadFile("assets/logo-xmas.svg")
	if err != nil {
		log.Fatal(err)
	}
	writeFile(filepath.Join(trayDir, "logo-xmas.png"), pngBytes(render(string(xmasSVG), 256)))
	writeFile(filepath.Join(webDir, "logo-xmas.svg"), xmasSVG)

	for name, st := range trayStates {
		svg := traySVG(st.cloud, st.glyph)
		writeFile(filepath.Join(trayDir, "tray-"+name+".png"), pngBytes(render(svg, 64)))
		writeFile(filepath.Join("assets", "tray-"+name+".svg"), []byte(svg))
		// From 10 to 31 December, with a Christmas hat.
		writeFile(filepath.Join(trayDir, "tray-"+name+"-xmas.png"), pngBytes(render(traySVG(st.cloud, st.glyph+trayHat), 64)))
	}
}
