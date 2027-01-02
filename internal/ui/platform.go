package ui

import (
	"image"
	"os"
	"runtime"
	"slices"
	"strings"

	"gioui.org/op/clip"
	"gioui.org/op/paint"
)

// AppName is the product name shown to users (binary, packages and
// directories stay lowercase "lumino").
const AppName = "Lumino"

// nativeWindowControls is true where the OS draws the window buttons over
// our titlebar (macOS traffic lights, see third_party/_gio-patches).
var nativeWindowControls = runtime.GOOS == "darwin"

// trafficLightsWidth is the titlebar space left free for the macOS buttons.
const trafficLightsWidth = 78

// shortcutLabel names a key.ModShortcut combination as the platform does.
func shortcutLabel(k string) string {
	if runtime.GOOS == "darwin" {
		return "Cmd " + k
	}
	return "Ctrl " + k
}

// gnomeCornerRadius is the radius of windows in GNOME (libadwaita's
// --window-radius).
const gnomeCornerRadius = 15

// desktopCornerRadius returns the radius of the corners the window has to
// round by itself to look like the others of the desktop. Only GNOME leaves
// that to applications and has one look for them all.
func desktopCornerRadius() int {
	if runtime.GOOS == "linux" && slices.Contains(strings.Split(os.Getenv("XDG_CURRENT_DESKTOP"), ":"), "GNOME") {
		return gnomeCornerRadius
	}
	return 0
}

// layoutWindowOutline draws the thin light line GNOME windows have inside
// their edge, which tells dark windows from what is below them.
func (a *App) layoutWindowOutline(gtx C) {
	if a.cornerRadius > 0 {
		// GNOME's white at 7%, weaker because Gio blends linear colors
		a.strokeWindow(gtx, colorNRGBA{R: 0xff, G: 0xff, B: 0xff, A: 0x03}, max(1, a.cornerRadius/gnomeCornerRadius))
	}
}

// strokeWindow draws a line of the given width along the edge of a window
// with rounded corners.
func (a *App) strokeWindow(gtx C, c colorNRGBA, width int) {
	edge := clip.UniformRRect(image.Rectangle{Max: gtx.Constraints.Max}, a.cornerRadius)
	// half of the stroke falls outside the window
	paint.FillShape(gtx.Ops, c, clip.Stroke{Path: edge.Path(gtx.Ops), Width: float32(2 * width)}.Op())
}
