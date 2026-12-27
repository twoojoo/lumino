package ui

import (
	"context"
	"fmt"
	"image"
	"time"

	"gioui.org/layout"
	"gioui.org/widget"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/prefs"
)

// SpaceTab shows what the memory of a key space is used by.
type SpaceTab struct {
	a       *App
	connID  string
	schema  string
	rep     *db.SpaceReport
	err     error
	cancel  context.CancelFunc
	gen     int
	sampled int64
	view    int    // 0 prefixes, 1 keys
	unit    string // what is measured: memory, or space where it is stored
	grids   [2]*DataGrid

	viewBtn       [2]widget.Clickable
	runBtn, allBt widget.Clickable
}

// spaceSample is the number of keys measured unless all are asked for.
const spaceSample = 100_000

func (a *App) openSpace(connID, schema string) *SpaceTab {
	t := &SpaceTab{a: a, connID: connID, schema: schema, grids: [2]*DataGrid{newDataGrid(a), newDataGrid(a)}, unit: "memory"}
	if _, ok := db.As[db.KeySpaceDescriber](a.connState(connID).conn); ok {
		t.unit = "space"
	}
	t.grids[0].OnActivate = func(r, _ int) {
		if t.rep != nil && r < len(t.rep.Groups) {
			a.openKeys(connID, schema, t.rep.Groups[r].Prefix)
		}
	}
	t.grids[1].OnActivate = func(r, _ int) {
		if t.rep != nil && r < len(t.rep.Biggest) {
			a.openKeys(connID, schema, "").showKey(t.rep.Biggest[r].Key)
		}
	}
	a.addTab(t)
	t.run(spaceSample)
	return t
}

func (t *SpaceTab) Title() string         { return t.schema + " · " + t.unit }
func (t *SpaceTab) Icon() *widget.Icon    { return icTree }
func (t *SpaceTab) ConnID() string        { return t.connID }
func (t *SpaceTab) Focused(gtx C) bool    { return t.grids[t.view].Focused(gtx) }
func (t *SpaceTab) Dirty() string         { return "" }
func (t *SpaceTab) StatusInfo() string    { return t.Title() }
func (t *SpaceTab) State() prefs.TabState { return prefs.TabState{} }
func (t *SpaceTab) Disconnected()         { t.stopTab() }
func (t *SpaceTab) Dispose()              { t.stopTab() }
func (t *SpaceTab) refreshTab()           { t.run(spaceSample) }
func (t *SpaceTab) stopTab() {
	t.gen++
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
}

func (t *SpaceTab) run(maxKeys int) {
	a := t.a
	cs := a.connState(t.connID)
	if cs.conn == nil {
		t.err = fmt.Errorf("not connected")
		return
	}
	sa, ok := db.As[db.SpaceAnalyzer](cs.conn)
	if !ok {
		t.err = db.ErrNotSupported
		return
	}
	t.stopTab()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	t.cancel, t.err, t.sampled = cancel, nil, 0
	gen := t.gen
	go func() {
		defer cancel()
		rep, err := sa.AnalyzeSpace(ctx, t.schema, maxKeys, func(n int64) {
			a.post(func() {
				if gen == t.gen {
					t.sampled = n
				}
			})
		})
		a.post(func() {
			if gen != t.gen {
				return
			}
			t.cancel, t.err = nil, err
			if err == nil {
				t.show(rep)
			}
		})
	}()
}

func (t *SpaceTab) show(rep *db.SpaceReport) {
	t.rep = rep
	kb := (&KeysTab{a: t.a, connID: t.connID}).kb()
	name := func(k string) string {
		if kb != nil {
			return kb.DisplayKey(k)
		}
		return k
	}
	pct := func(n int64) string { return fmt.Sprintf("%.1f%%", 100*float64(n)/float64(max(rep.Bytes, 1))) }
	g := &sliceModel{cols: textCols("keys like", t.unit, "share", "keys", "average", "without expiration", "types", "biggest key", "its size")}
	g.cols[3].Kind, g.cols[5].Kind = db.KindInt, db.KindInt
	for _, x := range rep.Groups {
		g.rows = append(g.rows, []any{x.Prefix, db.HumanBytes(x.Bytes), pct(x.Bytes), x.Keys, db.HumanBytes(x.Bytes / max(x.Keys, 1)), x.NoTTL, x.Types,
			name(x.Biggest), db.HumanBytes(x.BigSize)})
	}
	t.grids[0].SetModel(g)
	b := &sliceModel{cols: textCols("key", "type", t.unit, "share", "expires in")}
	for _, k := range rep.Biggest {
		ttl := any("never")
		if k.TTL >= 0 {
			ttl = db.FormatTTL(k.TTL)
		}
		b.rows = append(b.rows, []any{name(k.Key), k.Type, db.HumanBytes(k.Size), pct(k.Size), ttl})
	}
	t.grids[1].SetModel(b)
}

func (t *SpaceTab) Layout(gtx C) D {
	a, th := t.a, t.a.th
	for i := range t.viewBtn {
		if t.viewBtn[i].Clicked(gtx) {
			t.view = i
		}
	}
	if t.runBtn.Clicked(gtx) {
		if t.cancel != nil {
			t.stopTab()
		} else {
			t.run(spaceSample)
		}
	}
	if t.allBt.Clicked(gtx) {
		t.run(1 << 40)
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return bg(gtx, pal.Header, func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.Inset{Left: 10, Right: 8, Top: 5, Bottom: 5}.Layout(gtx, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D {
							return iconText(gtx, th, icTree, 13, pal.TextBright, upper(t.unit[:1])+t.unit[1:]+" of "+t.schema)
						}),
						layout.Rigid(layout.Spacer{Width: 14}.Layout),
						layout.Rigid(func(gtx C) D { return segmented(gtx, th, t.viewBtn[:], []string{"By prefix", "Biggest keys"}, t.view) }),
						layout.Rigid(layout.Spacer{Width: 10}.Layout),
						layout.Rigid(func(gtx C) D {
							if t.cancel != nil {
								return pillButton(gtx, th, &t.runBtn, icStop, "Stop", pal.Text, pal.Hover)
							}
							return pillButton(gtx, th, &t.runBtn, icRefresh, "Measure again", pal.Text, pal.Hover)
						}),
						layout.Rigid(func(gtx C) D {
							if t.rep == nil || t.cancel != nil || t.rep.Sampled >= t.rep.Total {
								return D{}
							}
							return pillButton(gtx, th, &t.allBt, nil, "Measure all keys", pal.Text, colorNRGBA{})
						}),
						layout.Flexed(1, func(gtx C) D { return D{Size: image.Pt(gtx.Constraints.Min.X, 1)} }),
						layout.Rigid(func(gtx C) D { return a.connBadges(gtx, t.connID) }),
					)
				})
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Rigid(func(gtx C) D {
			return inset(8).Layout(gtx, func(gtx C) D {
				switch {
				case t.err != nil:
					return lbl(gtx, th, fontSans, 12.5, pal.Err, db.AsError(t.err).Error())
				case t.cancel != nil:
					return lbl(gtx, th, fontSans, 12.5, pal.Text, fmt.Sprintf("Measuring… %d keys so far", t.sampled))
				case t.rep == nil:
					return lbl(gtx, th, fontSans, 12.5, pal.TextDim, "Stopped")
				}
				r := t.rep
				tiles := [][2]string{{"Keys", fmt.Sprint(r.Total)}, {"Measured", fmt.Sprintf("%d (%.0f%%)", r.Sampled, 100*float64(r.Sampled)/float64(max(r.Total, r.Sampled, 1)))},
					{upper(t.unit[:1]) + t.unit[1:] + " measured", db.HumanBytes(r.Bytes)}}
				if r.Sampled > 0 {
					tiles = append(tiles, [2]string{"Average key", db.HumanBytes(r.Bytes / r.Sampled)})
					if r.Sampled < r.Total {
						tiles = append(tiles, [2]string{"Estimated total", db.HumanBytes(int64(float64(r.Bytes) / float64(r.Sampled) * float64(r.Total)))})
					}
				}
				return drawTiles(gtx, th, tiles)
			})
		}),
		layout.Rigid(func(gtx C) D { return hline(gtx, pal.Border) }),
		layout.Flexed(1, t.grids[t.view].Layout),
	)
}
