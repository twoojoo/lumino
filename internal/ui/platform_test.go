package ui

import (
	"runtime"
	"testing"
)

func TestDesktopCornerRadius(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux desktops leave corners to applications")
	}
	for desktop, want := range map[string]int{
		"GNOME":         gnomeCornerRadius,
		"ubuntu:GNOME":  gnomeCornerRadius,
		"KDE":           0,
		"sway":          0,
		"X-Cinnamon":    0,
		"":              0,
		"GNOME-Classic": 0,
	} {
		t.Setenv("XDG_CURRENT_DESKTOP", desktop)
		if got := desktopCornerRadius(); got != want {
			t.Errorf("XDG_CURRENT_DESKTOP=%q: radius %d, want %d", desktop, got, want)
		}
	}
}
