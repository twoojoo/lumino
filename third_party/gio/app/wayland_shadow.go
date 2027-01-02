// SPDX-License-Identifier: Unlicense OR MIT

//go:build ((linux && !android) || freebsd) && !nowayland

package app

// lumino patch: shadow of windows with rounded corners. This file computes
// the pixels, wayland_frame.go puts them on screen.

import (
	"image"
	"math"
)

// shadowLayer is a CSS box-shadow without horizontal offset.
type shadowLayer struct {
	dy, blur, spread int
	alpha            float64
}

// The shadows of libadwaita's "window.csd", focused and not.
var (
	shadowFocused = []shadowLayer{
		{dy: 2, blur: 8, spread: 2, alpha: 0.13},
		{dy: 3, blur: 20, spread: 10, alpha: 0.09},
		{dy: 6, blur: 32, spread: 16, alpha: 0.04},
		{spread: 1, alpha: 0.005},
	}
	shadowUnfocused = []shadowLayer{
		{dy: 1, blur: 3, spread: 3, alpha: 0.09},
		{dy: 2, blur: 14, spread: 5, alpha: 0.05},
		{dy: 4, blur: 28, spread: 12, alpha: 0.03},
		{spread: 1, alpha: 0.02},
	}
)

// shadowMargin is how far shadows reach outside the window.
const shadowMargin = 32 + 16 + 6

// shadowField is a blurred corner of a layer. Values depend only on the
// distance from the two nearest edges of the shape, and no more on it from
// core inwards.
type shadowField struct {
	dy, spread, blur, core int
	stride                 int
	alpha                  []float32
}

func newShadowField(l shadowLayer, radius, scale int) *shadowField {
	f := &shadowField{dy: l.dy * scale, spread: l.spread * scale, blur: l.blur * scale}
	r := radius*scale + f.spread
	f.core = r + f.blur
	f.stride = f.blur + f.core + 1
	// a gaussian whose deviation is half the blur radius, as CSS says
	kernel := make([]float64, 2*f.blur+1)
	sum := 0.0
	for i := range kernel {
		d := float64(i - f.blur)
		kernel[i] = 1
		if f.blur > 0 {
			s := float64(f.blur) / 2
			kernel[i] = math.Exp(-d * d / (2 * s * s))
		}
		sum += kernel[i]
	}
	// shape(x, y) is the coverage of the corner before blurring
	shape := func(x, y int) float64 {
		if x >= r || y >= r {
			return 1
		}
		d := math.Hypot(float64(r)-float64(x)-0.5, float64(r)-float64(y)-0.5)
		return min(1, max(0, float64(r)-d+0.5))
	}
	rows := make([]float64, (r+1)*f.stride)
	for y := 0; y <= r; y++ {
		for i := 0; i < f.stride; i++ {
			v := 0.0
			for k, g := range kernel {
				if x := i - f.blur + k - f.blur; x >= 0 {
					v += g * shape(x, y)
				}
			}
			rows[y*f.stride+i] = v / sum
		}
	}
	f.alpha = make([]float32, f.stride*f.stride)
	for j := 0; j < f.stride; j++ {
		for i := 0; i < f.stride; i++ {
			v := 0.0
			for k, g := range kernel {
				if y := j - f.blur + k - f.blur; y >= 0 {
					v += g * rows[min(y, r)*f.stride+i]
				}
			}
			f.alpha[j*f.stride+i] = float32(v / sum * l.alpha)
		}
	}
	return f
}

// at returns the opacity at the distances u and v from the edges.
func (f *shadowField) at(u, v int) float32 {
	if u < -f.blur || v < -f.blur {
		return 0
	}
	return f.alpha[(min(v, f.core)+f.blur)*f.stride+min(u, f.core)+f.blur]
}

// windowShadow is the whole shadow of windows with a given radius.
type windowShadow struct {
	fields []*shadowField
	// core is the distance from the edges of the window where the shadow
	// stops changing along them.
	core int
}

func newWindowShadow(layers []shadowLayer, radius, scale int) *windowShadow {
	s := new(windowShadow)
	for _, l := range layers {
		f := newShadowField(l, radius, scale)
		s.fields = append(s.fields, f)
		s.core = max(s.core, f.core+f.dy)
	}
	return s
}

// draw fills dst, premultiplied ARGB, with the part r of the shadow of a
// window of the given size. Coordinates are pixels from the window's origin.
func (s *windowShadow) draw(dst []uint32, r image.Rectangle, win image.Point) {
	w := r.Dx()
	steady := func(y int) bool { return y > s.core && y < win.Y-1-s.core }
	for y := r.Min.Y; y < r.Max.Y; y++ {
		row := dst[(y-r.Min.Y)*w:][:w]
		if y > r.Min.Y && steady(y-1) && steady(y) {
			copy(row, dst[(y-1-r.Min.Y)*w:][:w])
			continue
		}
		var mid uint32
		haveMid := false
		for i := range row {
			x := r.Min.X + i
			u := min(x, win.X-1-x)
			if u > s.core && haveMid {
				row[i] = mid
				continue
			}
			row[i] = s.pixel(u, y, win.Y-1-y)
			if u > s.core {
				mid, haveMid = row[i], true
			}
		}
	}
}

// pixel composes the layers at the distances side, top and bottom from the
// edges of the window.
func (s *windowShadow) pixel(side, top, bottom int) uint32 {
	through := float32(1)
	for _, f := range s.fields {
		v := min(top-f.dy, bottom+f.dy)
		through *= 1 - f.at(side+f.spread, v+f.spread)
	}
	return uint32((1-through)*255+0.5) << 24
}
