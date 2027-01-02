package ui

import (
	"image"

	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/text"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
)

const formPad = unit.Dp(24)

// railItem is a section of a dialog with a rail.
type railItem struct {
	ic     *widget.Icon
	label  string
	marked bool // something is set in the section
}

// layoutRail draws a dialog of a fixed size with its sections on the left:
// switching section moves nothing.
func (d *dialog) layoutRail(gtx C, th *material.Theme, size [2]unit.Dp, title string, items []railItem, btns []widget.Clickable, sel int, heading string, body, footer layout.Widget) D {
	w := min(gtx.Dp(size[0]), gtx.Constraints.Max.X-gtx.Dp(40))
	h := min(gtx.Dp(size[1]), gtx.Constraints.Max.Y-gtx.Dp(20))
	gtx.Constraints = layout.Exact(image.Pt(w, h))
	return rborder(gtx, pal.Border, pal.Panel, 12, func(gtx C) D {
		return inset(1).Layout(gtx, func(gtx C) D {
			if len(items) == 0 {
				return d.column(gtx, th, heading, body, footer)
			}
			return layout.Flex{}.Layout(gtx,
				layout.Rigid(func(gtx C) D {
					gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(188), gtx.Dp(188)
					sz, r := gtx.Constraints.Max, gtx.Dp(11)
					paint.FillShape(gtx.Ops, pal.Sidebar, clip.RRect{Rect: image.Rectangle{Max: sz}, NW: r, SW: r}.Op(gtx.Ops))
					layout.Inset{Left: 10, Right: 10, Top: 20}.Layout(gtx, func(gtx C) D {
						ch := []layout.FlexChild{layout.Rigid(func(gtx C) D {
							return layout.Inset{Left: 10, Bottom: 16}.Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontBold, 13, pal.TextBright, title) })
						})}
						for i, it := range items {
							ch = append(ch, layout.Rigid(func(gtx C) D { return railEntry(gtx, th, &btns[i], it, i == sel) }))
						}
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx, ch...)
					})
					return D{Size: sz}
				}),
				layout.Rigid(func(gtx C) D { return vline(gtx, pal.Border) }),
				layout.Flexed(1, func(gtx C) D { return d.column(gtx, th, heading, body, footer) }),
			)
		})
	})
}

func railEntry(gtx C, th *material.Theme, cl *widget.Clickable, it railItem, sel bool) D {
	return layout.Inset{Bottom: 2}.Layout(gtx, func(gtx C) D {
		return cl.Layout(gtx, func(gtx C) D {
			b, c, ic := colorNRGBA{}, pal.Text, pal.TextDim
			if cl.Hovered() {
				b = pal.Hover
			}
			if sel {
				b, c, ic = pal.Selected, pal.TextBright, pal.Accent
			}
			return rbg(gtx, b, 7, func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return insetHV(10, 8).Layout(gtx, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D { return mdi(gtx, it.ic, ic, 16) }),
						layout.Rigid(layout.Spacer{Width: 10}.Layout),
						layout.Flexed(1, func(gtx C) D { return lbl(gtx, th, fontSans, 13, c, it.label) }),
						layout.Rigid(func(gtx C) D {
							if !it.marked {
								return D{}
							}
							return dot(gtx, pal.Accent, 6)
						}),
					)
				})
			})
		})
	})
}

// column lays out heading, scrollable body, error and footer, which stays at
// the bottom.
func (d *dialog) column(gtx C, th *material.Theme, heading string, body, footer layout.Widget) D {
	d.list.Axis = layout.Vertical
	head := func(gtx C) D {
		return layout.Inset{Left: formPad, Right: 14, Top: 18, Bottom: 14}.Layout(gtx, func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, func(gtx C) D { return lbl(gtx, th, fontSans, 17, pal.TextBright, heading) }),
				layout.Rigid(func(gtx C) D { return iconOnly(gtx, &d.close, icClose, 16) }),
			)
		})
	}
	list := func(gtx C) D {
		return material.List(th, &d.list).Layout(gtx, 1, func(gtx C, _ int) D {
			return layout.Inset{Left: formPad, Right: formPad, Bottom: 12}.Layout(gtx, body)
		})
	}
	errLine := func(gtx C) D {
		if d.err == "" {
			return D{}
		}
		return layout.Inset{Left: formPad, Right: formPad, Top: 4, Bottom: 2}.Layout(gtx, func(gtx C) D {
			return layout.Flex{}.Layout(gtx,
				layout.Rigid(func(gtx C) D { return mdi(gtx, icError, pal.Err, 16) }),
				layout.Rigid(layout.Spacer{Width: 6}.Layout),
				layout.Flexed(1, func(gtx C) D {
					l := material.Body2(th, d.err)
					l.Color, l.TextSize, l.MaxLines = pal.Err, 12, 2
					return l.Layout(gtx)
				}),
			)
		})
	}
	foot := func(gtx C) D {
		if footer == nil {
			return layout.Spacer{Height: 10}.Layout(gtx)
		}
		return layout.Inset{Left: formPad - 9, Right: formPad, Top: 12, Bottom: 18}.Layout(gtx, footer)
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, layout.Rigid(head), layout.Flexed(1, list), layout.Rigid(errLine), layout.Rigid(foot))
}

// formRows builds the rows of a form, with the labels beside the fields.
type formRows struct{ th *material.Theme }

const formLabelW = unit.Dp(112)

func (f formRows) row(label string, w layout.Widget) layout.FlexChild {
	return layout.Rigid(func(gtx C) D {
		return layout.Inset{Bottom: 12}.Layout(gtx, func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx C) D {
					lw := gtx.Dp(formLabelW)
					gtx.Constraints.Min.X, gtx.Constraints.Max.X = lw, lw
					return lbl(gtx, f.th, fontSans, 12.5, pal.TextDim, label)
				}),
				layout.Flexed(1, func(gtx C) D {
					gtx.Constraints.Min = image.Point{}
					return w(gtx)
				}),
			)
		})
	})
}

func (f formRows) text(label string, ed *widget.Editor, hint string) layout.FlexChild {
	return f.row(label, func(gtx C) D { return textField(gtx, f.th, ed, hint, false) })
}

// under places w below the previous field, aligned with it.
func (f formRows) under(w layout.Widget) layout.FlexChild {
	return layout.Rigid(func(gtx C) D {
		return layout.Inset{Left: formLabelW, Bottom: 12}.Layout(gtx, w)
	})
}

// options draws exclusive choices: side by side, or one per line when their
// labels are long.
func options(gtx C, th *material.Theme, btns []widget.Clickable, labels []string, sel int) D {
	n := 0
	for _, l := range labels {
		n += len(l) + 3
	}
	if n <= 60 {
		gtx.Constraints.Min.X = 0
		return segmented(gtx, th, btns, labels, sel)
	}
	var ch []layout.FlexChild
	for i := range labels {
		ch = append(ch, layout.Rigid(func(gtx C) D {
			return btns[i].Layout(gtx, func(gtx C) D {
				ic, c, tc := icRadioOff, pal.TextDim, pal.Text
				if i == sel {
					ic, c, tc = icRadioOn, pal.Accent, pal.TextBright
				}
				return insetHV(0, 3).Layout(gtx, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D { return mdi(gtx, ic, c, 16) }),
						layout.Rigid(layout.Spacer{Width: 8}.Layout),
						layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 12.5, tc, labels[i]) }),
					)
				})
			})
		}))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, ch...)
}

// settingRow is a setting with its explanation on the left and its control on
// the right.
func settingRow(gtx C, th *material.Theme, title, desc string, control layout.Widget) D {
	return insetHV(0, 11).Layout(gtx, func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Flexed(1, func(gtx C) D {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 13, pal.TextBright, title) }),
					layout.Rigid(func(gtx C) D {
						if desc == "" {
							return D{}
						}
						return layout.Inset{Top: 3}.Layout(gtx, func(gtx C) D {
							l := material.Body2(th, desc)
							l.Color, l.TextSize = pal.TextDim, 12
							return l.Layout(gtx)
						})
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Width: 24}.Layout),
			layout.Rigid(func(gtx C) D { gtx.Constraints.Min = image.Point{}; return control(gtx) }),
		)
	})
}

// switchButton is an on/off switch.
func switchButton(gtx C, cl *widget.Clickable, on bool) D {
	return cl.Layout(gtx, func(gtx C) D {
		w, h, m := gtx.Dp(34), gtx.Dp(20), gtx.Dp(3)
		track, knob, x := pal.Border, pal.TextDim, m
		if on {
			track, knob, x = pal.Accent, pal.OnAccent, w-h+m
		}
		if cl.Hovered() {
			track = lighten(track, 0.12)
		}
		fillRRect(gtx, track, image.Rect(0, 0, w, h), h/2)
		k := h - 2*m
		fillRRect(gtx, knob, image.Rect(x, m, x+k, m+k), k/2)
		pointer.CursorPointer.Add(gtx.Ops)
		return D{Size: image.Pt(w, h)}
	})
}

// stepper shows a value between a minus and a plus button.
func stepper(gtx C, th *material.Theme, less, more *widget.Clickable, value string) D {
	return rborder(gtx, pal.Border, pal.Bg, 7, func(gtx C) D {
		return inset(2).Layout(gtx, func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(func(gtx C) D { return pillButton(gtx, th, less, nil, "−", pal.Text, colorNRGBA{}) }),
				layout.Rigid(func(gtx C) D {
					gtx.Constraints.Min.X = gtx.Dp(48)
					gtx.Constraints.Max.X = gtx.Constraints.Min.X
					return lblAlign(gtx, th, fontSans, 13, pal.TextBright, value, text.Middle)
				}),
				layout.Rigid(func(gtx C) D { return pillButton(gtx, th, more, nil, "+", pal.Text, colorNRGBA{}) }),
			)
		})
	})
}

// driverMarks are the letters and the color telling databases apart.
var driverMarks = map[string]struct {
	text  string
	color uint32
}{
	"postgres": {"Pg", 0x5b9bd5}, "cockroachdb": {"Cr", 0x8f7bea}, "mysql": {"My", 0xe09a3e}, "mariadb": {"Ma", 0xc08a5a},
	"tidb": {"Ti", 0xe0605a}, "sqlite": {"Sq", 0x4fb3d9}, "sqlserver": {"Ms", 0xd9626b}, "oracle": {"Or", 0xe06a4a},
	"clickhouse": {"Ch", 0xd9b93a}, "firebird": {"Fb", 0xe5814a}, "cassandra": {"Ca", 0x5fb8c9}, "trino": {"Tr", 0xd66fb0},
	"mongodb": {"Mo", 0x5fb36a}, "ferretdb": {"Fe", 0x4aa3a0}, "redis": {"Re", 0xe0594f}, "valkey": {"Va", 0x7a8cf0},
	"dragonfly": {"Df", 0xa47be0}, "nats": {"Na", 0x55b58c},
}

func driverMark(gtx C, th *material.Theme, id, name string, size unit.Dp) D {
	m, ok := driverMarks[id]
	if !ok {
		m.text, m.color = name[:min(2, len(name))], 0x6c93c0
	}
	s, c := gtx.Dp(size), rgb(m.color)
	fillRRect(gtx, withAlpha(c, 0x2c), image.Rect(0, 0, s, s), gtx.Dp(6))
	if pal.Light {
		c = mix(c, pal.TextBright)
	}
	g := gtx
	g.Constraints = layout.Exact(image.Pt(s, s))
	layout.Center.Layout(g, func(gtx C) D { return lbl(gtx, th, fontBold, unit.Sp(float32(size)*0.42), c, m.text) })
	return D{Size: image.Pt(s, s)}
}

// mix is the color halfway between two.
func mix(a, b colorNRGBA) colorNRGBA {
	h := func(x, y uint8) uint8 { return uint8((int(x) + int(y)) / 2) }
	return colorNRGBA{R: h(a.R, b.R), G: h(a.G, b.G), B: h(a.B, b.B), A: 0xff}
}
