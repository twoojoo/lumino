// SPDX-License-Identifier: Unlicense OR MIT

//go:build ((linux && !android) || freebsd) && !nowayland && !noopengl

package app

import (
	"errors"

	"gioui.org/internal/gl"
)

// cornerMask cuts the corners of rendered frames (lumino patch, see
// wayland_frame.go).
type cornerMask struct {
	f      *gl.Functions
	prog   gl.Program
	vao    gl.VertexArray
	corner gl.Uniform
	gamma  gl.Uniform
	// srgb tells that the window's framebuffer blends linear colors.
	srgb bool
}

const (
	glSrcColor        = 0x0300
	glSrcAlpha        = 0x0302
	glAlphaBits       = 0x0D55
	glDrawFramebuffer = 0x8CA9

	// A triangle that covers the viewport.
	cornerVertSrc = `#version 300 es
void main() {
	gl_Position = vec4(float((gl_VertexID & 1) << 2) - 1.0, float((gl_VertexID & 2) << 1) - 1.0, 0.0, 1.0);
}`
	cornerFragSrc = `#version 300 es
precision highp float;
uniform vec3 corner; // center and radius
uniform float gamma;
out vec4 color;
void main() {
	float cov = clamp(corner.z - distance(gl_FragCoord.xy, corner.xy) + 0.5, 0.0, 1.0);
	color = vec4(vec3(pow(cov, gamma)), cov);
}`
)

// newCornerMask needs the window's context to be current.
func newCornerMask() (*cornerMask, error) {
	f, err := gl.NewFunctions(nil, false)
	if err != nil {
		return nil, err
	}
	ver, gles, err := gl.ParseGLVersion(f.GetString(gl.VERSION))
	if err != nil {
		return nil, err
	}
	if !gles || ver[0] < 3 {
		return nil, errors.New("rounded corners need OpenGL ES 3")
	}
	m := &cornerMask{f: f}
	draw := gl.Framebuffer(f.GetBinding(gl.FRAMEBUFFER_BINDING))
	f.BindFramebuffer(glDrawFramebuffer, gl.Framebuffer{})
	alpha := f.GetInteger(glAlphaBits)
	m.srgb = f.GetFramebufferAttachmentParameteri(gl.FRAMEBUFFER, gl.BACK, gl.FRAMEBUFFER_ATTACHMENT_COLOR_ENCODING) != gl.LINEAR
	f.BindFramebuffer(glDrawFramebuffer, draw)
	if alpha == 0 {
		return nil, errors.New("rounded corners need a framebuffer with alpha")
	}
	m.prog, err = gl.CreateProgram(f, cornerVertSrc, cornerFragSrc, nil)
	if err != nil {
		return nil, err
	}
	m.corner = f.GetUniformLocation(m.prog, "corner")
	m.gamma = f.GetUniformLocation(m.prog, "gamma")
	m.vao = f.CreateVertexArray()
	return m, nil
}

// apply multiplies color and opacity of the pixels in the corners by their
// coverage. The renderer caches the OpenGL state: leave it as it was.
func (m *cornerMask) apply(width, height, radius int) {
	f := m.f
	draw := gl.Framebuffer(f.GetBinding(gl.FRAMEBUFFER_BINDING))
	prog := gl.Program(f.GetBinding(gl.CURRENT_PROGRAM))
	vao := gl.VertexArray(f.GetBinding(gl.VERTEX_ARRAY_BINDING))
	view := f.GetInteger4(gl.VIEWPORT)
	blend := f.IsEnabled(gl.BLEND)
	srcRGB, dstRGB := gl.Enum(f.GetInteger(gl.BLEND_SRC_RGB)), gl.Enum(f.GetInteger(gl.BLEND_DST_RGB))
	srcA, dstA := gl.Enum(f.GetInteger(gl.BLEND_SRC_ALPHA)), gl.Enum(f.GetInteger(gl.BLEND_DST_ALPHA))

	f.BindFramebuffer(glDrawFramebuffer, gl.Framebuffer{})
	f.UseProgram(m.prog)
	f.BindVertexArray(m.vao)
	f.Enable(gl.BLEND)
	f.BlendFuncSeparate(gl.ZERO, glSrcColor, gl.ZERO, glSrcAlpha)
	// Compositors expect encoded colors multiplied by alpha.
	gamma := float32(1)
	if m.srgb {
		gamma = 2.2
	}
	f.Uniform1f(m.gamma, gamma)
	r := float32(radius)
	for _, x := range [...]int{0, width - radius} {
		for _, y := range [...]int{0, height - radius} {
			cx, cy := r, r
			if x > 0 {
				cx = float32(x)
			}
			if y > 0 {
				cy = float32(y)
			}
			f.Viewport(x, y, radius, radius)
			f.Uniform3f(m.corner, cx, cy, r)
			f.DrawArrays(gl.TRIANGLES, 0, 3)
		}
	}

	f.BlendFuncSeparate(srcRGB, dstRGB, srcA, dstA)
	if !blend {
		f.Disable(gl.BLEND)
	}
	f.Viewport(view[0], view[1], view[2], view[3])
	f.BindVertexArray(vao)
	f.UseProgram(prog)
	f.BindFramebuffer(glDrawFramebuffer, draw)
}
