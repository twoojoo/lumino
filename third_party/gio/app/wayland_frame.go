// SPDX-License-Identifier: Unlicense OR MIT

//go:build ((linux && !android) || freebsd) && !nowayland

package app

// lumino patch: windows with rounded corners and a shadow, for desktops that
// leave both to applications (see CornerRadius).
//
// The shadow is made of four strips around the window, subsurfaces placed
// below it: the window's own surface, and so the coordinates of its content
// and events, is the same with and without them. The corners are cut from
// the rendered frame by the graphics context (egl_wayland_corners.go).

import (
	"fmt"
	"image"
	"os"
	"unsafe"

	"gioui.org/f32"
)

/*
#include <wayland-client.h>
#include "wayland_xdg_shell.h"
*/
import "C"

// resizeGrip is how far outside the window its edges can be dragged.
const resizeGrip = 10

// waylandFrame is what surrounds the content of a window.
type waylandFrame struct {
	state  frameState
	strips [4]shadowStrip
	shadow *windowShadow
	// of the cached shadow
	shadowRadius, shadowScale int
	shadowActive              bool
}

// frameState is everything the frame depends on.
type frameState struct {
	size   image.Point
	scale  int
	radius int
	active bool
}

type shadowStrip struct {
	surf *C.struct_wl_surface
	sub  *C.struct_wl_subsurface
	buf  *C.struct_wl_buffer
	// origin is the position relative to the window.
	origin image.Point
}

// cornerRadius returns the radius of the corners in surface-local
// coordinates, 0 when they are square: not asked for, not possible, or the
// window touches the edges of the screen or of other windows.
func (w *window) cornerRadius() int {
	r := w.config.wantRadius
	if r <= 0 || w.squareOnly || w.attached || w.config.Decorated || w.disp.subcompositor == nil ||
		w.size.X < 2*r || w.size.Y < 2*r {
		return 0
	}
	return r
}

// updateFrame brings shadow, opaque region and geometry up to date. They are
// applied along with the next frame of the window.
func (w *window) updateFrame() {
	st := frameState{size: w.size, scale: w.scale, radius: w.cornerRadius(), active: w.activated}
	prev := w.frame.state
	if st == prev || (st.radius == 0 && prev == (frameState{})) {
		return
	}
	w.frame.state = st
	w.updateOpaqueRegion()
	// Without it, the geometry would include the shadow.
	C.xdg_surface_set_window_geometry(w.wmSurf, 0, 0, C.int32_t(st.size.X), C.int32_t(st.size.Y))
	if st.radius == 0 {
		w.hideShadow()
	} else if err := w.showShadow(st); err != nil {
		fmt.Fprintln(os.Stderr, "gio: window shadow:", err)
		w.hideShadow()
	}
	if px := st.radius * st.scale; px != w.config.CornerRadius {
		w.config.CornerRadius = px
		w.ProcessEvent(ConfigEvent{Config: w.config})
	}
}

func (w *window) showShadow(st frameState) error {
	f := &w.frame
	if f.shadow == nil || f.shadowRadius != st.radius || f.shadowScale != st.scale || f.shadowActive != st.active {
		layers := shadowUnfocused
		if st.active {
			layers = shadowFocused
		}
		f.shadow = newWindowShadow(layers, st.radius, st.scale)
		f.shadowRadius, f.shadowScale, f.shadowActive = st.radius, st.scale, st.active
	}
	// The strips above and below reach under the window as far as its
	// corners do.
	const m = shadowMargin
	sz, r := st.size, st.radius
	rects := [...]image.Rectangle{
		image.Rect(-m, -m, sz.X+m, r),
		image.Rect(-m, sz.Y-r, sz.X+m, sz.Y+m),
		image.Rect(-m, r, 0, sz.Y-r),
		image.Rect(sz.X, r, sz.X+m, sz.Y-r),
	}
	grip := image.Rectangle{Max: sz}.Inset(-resizeGrip)
	for i, rect := range rects {
		s := &f.strips[i]
		if s.surf == nil {
			if err := w.createStrip(s); err != nil {
				return err
			}
		}
		if rect.Empty() {
			s.clear()
			continue
		}
		px := image.Rectangle{Min: rect.Min.Mul(st.scale), Max: rect.Max.Mul(st.scale)}
		pix := make([]uint32, px.Dx()*px.Dy())
		f.shadow.draw(pix, px, sz.Mul(st.scale))
		buf, err := w.disp.newBuffer(px.Size(), pix)
		if err != nil {
			return err
		}
		s.origin = rect.Min
		C.wl_subsurface_set_position(s.sub, C.int32_t(rect.Min.X), C.int32_t(rect.Min.Y))
		C.wl_surface_set_buffer_scale(s.surf, C.int32_t(st.scale))
		in := grip.Intersect(rect).Sub(rect.Min)
		reg := C.wl_compositor_create_region(w.disp.compositor)
		C.wl_region_add(reg, C.int32_t(in.Min.X), C.int32_t(in.Min.Y), C.int32_t(in.Dx()), C.int32_t(in.Dy()))
		C.wl_surface_set_input_region(s.surf, reg)
		C.wl_region_destroy(reg)
		s.attach(buf)
		C.wl_surface_damage(s.surf, 0, 0, C.int32_t(rect.Dx()), C.int32_t(rect.Dy()))
		C.wl_surface_commit(s.surf)
	}
	return nil
}

func (w *window) hideShadow() {
	for i := range w.frame.strips {
		if s := &w.frame.strips[i]; s.surf != nil {
			s.clear()
		}
	}
}

func (w *window) destroyShadow() {
	for i := range w.frame.strips {
		s := &w.frame.strips[i]
		if s.sub != nil {
			C.wl_subsurface_destroy(s.sub)
		}
		if s.surf != nil {
			callbackDelete(unsafe.Pointer(s.surf))
			C.wl_surface_destroy(s.surf)
		}
		if s.buf != nil {
			C.wl_buffer_destroy(s.buf)
		}
		*s = shadowStrip{}
	}
}

func (w *window) createStrip(s *shadowStrip) error {
	surf := C.wl_compositor_create_surface(w.disp.compositor)
	if surf == nil {
		return fmt.Errorf("wl_compositor_create_surface failed")
	}
	sub := C.wl_subcompositor_get_subsurface(w.disp.subcompositor, surf, w.surf)
	if sub == nil {
		C.wl_surface_destroy(surf)
		return fmt.Errorf("wl_subcompositor_get_subsurface failed")
	}
	// Subsurfaces are synchronized by default: their changes are applied
	// with the next frame of the window.
	C.wl_subsurface_place_below(sub, w.surf)
	s.surf, s.sub = surf, sub
	// Pointer events over the strips belong to the window.
	callbackStore(unsafe.Pointer(surf), w)
	return nil
}

func (s *shadowStrip) clear() {
	s.attach(nil)
	C.wl_surface_commit(s.surf)
}

// attach replaces the buffer. The previous one can be destroyed before the
// compositor releases it, because its storage is never written again.
func (s *shadowStrip) attach(buf *C.struct_wl_buffer) {
	C.wl_surface_attach(s.surf, buf, 0, 0)
	if s.buf != nil {
		C.wl_buffer_destroy(s.buf)
	}
	s.buf = buf
}

// newBuffer returns a buffer with the premultiplied ARGB pixels pix.
func (d *wlDisplay) newBuffer(size image.Point, pix []uint32) (*C.struct_wl_buffer, error) {
	f, err := os.CreateTemp(os.Getenv("XDG_RUNTIME_DIR"), "gio-shadow-")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	os.Remove(f.Name())
	data := unsafe.Slice((*byte)(unsafe.Pointer(&pix[0])), len(pix)*4)
	if _, err := f.Write(data); err != nil {
		return nil, err
	}
	pool := C.wl_shm_create_pool(d.shm, C.int32_t(f.Fd()), C.int32_t(len(data)))
	if pool == nil {
		return nil, fmt.Errorf("wl_shm_create_pool failed")
	}
	defer C.wl_shm_pool_destroy(pool)
	buf := C.wl_shm_pool_create_buffer(pool, 0, C.int32_t(size.X), C.int32_t(size.Y), C.int32_t(size.X*4), C.WL_SHM_FORMAT_ARGB8888)
	if buf == nil {
		return nil, fmt.Errorf("wl_shm_pool_create_buffer failed")
	}
	return buf, nil
}

// surfacePos converts a position on surf, the window or a strip of its
// shadow, to pixels from the window's origin.
func (w *window) surfacePos(surf *C.struct_wl_surface, x, y C.wl_fixed_t) f32.Point {
	p := f32.Pt(fromFixed(x), fromFixed(y))
	for i := range w.frame.strips {
		if s := &w.frame.strips[i]; s.surf != nil && s.surf == surf {
			p = p.Add(f32.Pt(float32(s.origin.X), float32(s.origin.Y)))
		}
	}
	return p.Mul(float32(w.scale))
}
