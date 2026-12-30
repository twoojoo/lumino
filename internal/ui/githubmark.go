package ui

import (
	"image"
	"strconv"
	"strings"
	"sync"

	"gioui.org/f32"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
)

// repoURL is the page opened by the GitHub button of the title bar.
const repoURL = "https://github.com/twoojoo/lumino"

// githubMark is the GitHub mark on a 16×16 grid (Octicons, © GitHub Inc.,
// MIT license), as in the website's header with the arc as a curve.
const githubMark = "M8 0C3.58 0 0 3.58 0 8c0 3.54 2.29 6.53 5.47 7.59.4.07.55-.17.55-.38 0-.19-.01-.82-.01-1.49-2.01.37-2.53-.49-2.69-.94-.09-.23-.48-.94-.82-1.13-.28-.15-.68-.52-.01-.53.63-.01 1.08.58 1.23.82.72 1.21 1.87.87 2.33.66.07-.52.28-.87.51-1.07-1.78-.2-3.64-.89-3.64-3.95 0-.87.31-1.59.82-2.15-.08-.2-.36-1.02.08-2.12 0 0 .67-.21 2.2.82.64-.18 1.32-.27 2-.27s1.36.09 2 .27c1.53-1.04 2.2-.82 2.2-.82.44 1.1.16 1.92.08 2.12.51.56.82 1.27.82 2.15 0 3.07-1.87 3.75-3.65 3.95.29.25.54.73.54 1.48 0 1.07-.01 1.93-.01 2.2 0 .21.15.46.55.38C13.81 14.49 16.00 11.44 16 8c0-4.42-3.58-8-8-8z"

// curve is a cubic segment, or a move when only its end is set.
type curve struct {
	move        bool
	c1, c2, end f32.Point
}

var githubCurves = sync.OnceValue(func() []curve { return parseCurves(githubMark) })

// parseCurves reads SVG path data made of M, C, S and Z commands.
func parseCurves(d string) []curve {
	var out []curve
	var pen, start, ctrl f32.Point
	cmd := byte(0)
	num := func() float32 {
		d = strings.TrimLeft(d, " ,")
		n, dot := 0, false
		for n < len(d) && (d[n] >= '0' && d[n] <= '9' || n == 0 && d[n] == '-' || d[n] == '.' && !dot) {
			dot = dot || d[n] == '.'
			n++
		}
		v, _ := strconv.ParseFloat(d[:n], 32)
		d = d[n:]
		return float32(v)
	}
	for {
		d = strings.TrimLeft(d, " ,")
		if d == "" {
			return out
		}
		if strings.IndexByte("MmCcSsZz", d[0]) >= 0 {
			cmd, d = d[0], d[1:]
		} else if !strings.ContainsRune("0123456789-.", rune(d[0])) {
			return out // not one of ours
		}
		base := f32.Point{}
		if cmd >= 'a' {
			base = pen
		}
		point := func() f32.Point { x := num(); return base.Add(f32.Pt(x, num())) }
		switch cmd {
		case 'M', 'm':
			pen = point()
			start, ctrl = pen, pen
			out = append(out, curve{move: true, end: pen})
		case 'Z', 'z':
			pen, ctrl = start, start
		case 'C', 'c', 'S', 's':
			c1 := pen.Mul(2).Sub(ctrl) // S: the mirrored control point
			if cmd == 'C' || cmd == 'c' {
				c1 = point()
			}
			c2 := point()
			end := point()
			out = append(out, curve{c1: c1, c2: c2, end: end})
			pen, ctrl = end, c2
		default:
			return out
		}
	}
}

// drawGithubMark draws the mark with a side of size.
func drawGithubMark(gtx C, c colorNRGBA, size unit.Dp) D {
	px := gtx.Dp(size)
	k := float32(px) / 16
	var p clip.Path
	p.Begin(gtx.Ops)
	for _, s := range githubCurves() {
		if s.move {
			p.MoveTo(s.end.Mul(k))
			continue
		}
		p.CubeTo(s.c1.Mul(k), s.c2.Mul(k), s.end.Mul(k))
	}
	p.Close()
	paint.FillShape(gtx.Ops, c, clip.Outline{Path: p.End()}.Op())
	return D{Size: image.Pt(px, px)}
}

// layoutGithub draws the repository button at the right end of the brand
// block (from x0, where the wordmark ends, to x1). It is left out when the
// sidebar is too narrow for both.
func (t *TitleBar) layoutGithub(gtx C, x0, x1, h int, dim bool) {
	if t.githubBtn.Clicked(gtx) {
		if err := openURL(repoURL); err != nil {
			t.app.flash("open browser: "+err.Error(), true)
		}
	}
	side := gtx.Dp(22) // the icon and its margins, like iconOnly
	x := x1 - gtx.Dp(8) - side
	if x < x0+gtx.Dp(8) {
		return
	}
	y := (h - side) / 2
	defer op.Offset(image.Pt(x, y)).Push(gtx.Ops).Pop()
	if dim {
		defer paint.PushOpacity(gtx.Ops, .55).Pop()
	}
	gtx.Constraints.Min = image.Point{}
	t.githubBtn.Layout(gtx, func(gtx C) D {
		c, b := pal.TextDim, colorNRGBA{}
		if t.githubBtn.Hovered() {
			c, b = pal.TextBright, pal.Hover
		}
		return rbg(gtx, b, 4, func(gtx C) D {
			return inset(3).Layout(gtx, func(gtx C) D { return drawGithubMark(gtx, c, 16) })
		})
	})
	t.app.hintRect(gtx, "title/github", image.Rect(0, 0, side, side), "Lumino on GitHub")
}
