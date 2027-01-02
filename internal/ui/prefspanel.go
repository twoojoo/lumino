package ui

import (
	"fmt"
	"image"
	"slices"
	"strconv"
	"strings"

	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"

	"github.com/twoojoo/lumino/internal/prefs"
	"github.com/twoojoo/lumino/internal/secrets"
)

// PrefsPanel edits appearance, data and update preferences.
type PrefsPanel struct {
	app  *App
	done bool
	d    dialog

	themeBtns             []widget.Clickable
	fontLess, fontMore    widget.Clickable
	scaleLess, scaleMore  widget.Clickable
	railBtns              [4]widget.Clickable
	section               int
	fetch, maxRows, notif widget.Editor
	updAutoBtn, updNowBtn widget.Clickable
	orderPKBtn, warnBtn   widget.Clickable
	err                   string
}

var fontSizes = []int{12, 13, 14, 15, 16}

func newPrefsPanel(a *App) *PrefsPanel {
	p := &PrefsPanel{app: a, themeBtns: make([]widget.Clickable, len(Themes))}
	for _, e := range []*widget.Editor{&p.fetch, &p.maxRows, &p.notif} {
		e.SingleLine = true
	}
	p.fetch.SetText(strconv.Itoa(a.prefs.Fetch()))
	p.maxRows.SetText(strconv.Itoa(a.prefs.RowLimit()))
	p.notif.SetText(strconv.Itoa(a.prefs.NotifySeconds()))
	return p
}

func (p *PrefsPanel) Done() bool { return p.done }

// cancelled keeps the numbers typed before Escape, when they are valid.
func (p *PrefsPanel) cancelled() { p.apply() }

// apply saves the numbers; false when one isn't valid.
func (p *PrefsPanel) apply() bool {
	a := p.app
	f, m, n, err := parsePrefNumbers(p.fetch.Text(), p.maxRows.Text(), p.notif.Text())
	p.err = err
	if err != "" {
		return false
	}
	if f != a.prefs.Fetch() || m != a.prefs.RowLimit() || n != a.prefs.NotifySeconds() {
		a.prefs.FetchSize, a.prefs.MaxRows, a.prefs.NotifyAfter = f, m, n
		a.savePrefs()
	}
	return true
}

// parsePrefNumbers validates the numeric preferences (surrounding spaces
// and "_" digit separators are tolerated); err is "" when they are valid.
func parsePrefNumbers(fetch, maxRows, notify string) (f, m, n int, err string) {
	num := func(s string, lo, hi int, name string) (int, bool) {
		s = strings.TrimSpace(s)
		s = strings.ReplaceAll(s, "_", "")
		v, e := strconv.Atoi(s)
		if e != nil || v < lo || v > hi {
			if err == "" {
				err = name + ": enter a number between " + strconv.Itoa(lo) + " and " + strconv.Itoa(hi)
			}
			return 0, false
		}
		return v, true
	}
	f, ok1 := num(fetch, 50, 100000, "Rows per page")
	m, ok2 := num(maxRows, 1000, 50_000_000, "Rows kept in memory")
	n, ok3 := num(notify, 1, 3600, "Notify after")
	if !ok1 || !ok2 || !ok3 {
		return 0, 0, 0, err
	}
	if f > m {
		return 0, 0, 0, "Rows per page can't exceed the rows kept in memory"
	}
	return f, m, n, ""
}

func (p *PrefsPanel) Layout(gtx C) D {
	a, th := p.app, p.app.th
	for i := range p.themeBtns {
		if p.themeBtns[i].Clicked(gtx) {
			a.setThemeName(Themes[i].ID)
		}
	}
	font := p.fontIndex()
	if p.fontLess.Clicked(gtx) {
		font--
	}
	if p.fontMore.Clicked(gtx) {
		font++
	}
	if font = max(0, min(font, len(fontSizes)-1)); font != p.fontIndex() {
		a.prefs.FontSize = fontSizes[font]
		a.savePrefs()
	}
	if p.scaleLess.Clicked(gtx) {
		a.zoom(-1)
	}
	if p.scaleMore.Clicked(gtx) {
		a.zoom(1)
	}
	if p.updAutoBtn.Clicked(gtx) {
		a.prefs.SetUpdates(!a.prefs.UpdatesEnabled())
		a.savePrefs()
		if a.prefs.UpdatesEnabled() {
			a.checkUpdates(false)
		}
	}
	if p.orderPKBtn.Clicked(gtx) {
		a.prefs.SetOrderByPrimaryKey(!a.prefs.OrderByPrimaryKey())
		a.savePrefs()
	}
	if p.warnBtn.Clicked(gtx) {
		a.prefs.SetWarnUnfiltered(!a.prefs.WarnUnfiltered())
		a.savePrefs()
	}
	if p.updNowBtn.Clicked(gtx) {
		p.done = true
		a.checkUpdates(true)
	}
	// numbers are saved when their field is left
	if !gtx.Focused(&p.fetch) && !gtx.Focused(&p.maxRows) && !gtx.Focused(&p.notif) {
		p.apply()
	}
	if p.d.close.Clicked(gtx) {
		p.done = p.apply()
	}
	p.d.err = p.err
	titles := [...]string{"Appearance", "Results", "Security", "Updates"}
	icons := [...]*widget.Icon{icSun, icTable, icSecurity, icDownload}
	items := make([]railItem, len(titles))
	for i, t := range titles {
		items[i] = railItem{ic: icons[i], label: t}
		if p.railBtns[i].Clicked(gtx) {
			p.section = i
			p.d.list.Position = layout.Position{}
		}
	}
	return p.d.layoutRail(gtx, th, [2]unit.Dp{720, 440}, "Preferences", items, p.railBtns[:], p.section, titles[p.section], func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, p.rows(p.section)...)
	}, nil)
}

// rows are the settings of a section.
func (p *PrefsPanel) rows(section int) []layout.FlexChild {
	a, th := p.app, p.app.th
	row := func(title, desc string, control layout.Widget) layout.FlexChild {
		return layout.Rigid(func(gtx C) D { return settingRow(gtx, th, title, desc, control) })
	}
	number := func(ed *widget.Editor) layout.Widget {
		return func(gtx C) D {
			gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(104), gtx.Dp(104)
			return textField(gtx, th, ed, "", false)
		}
	}
	switch section {
	case 0:
		return []layout.FlexChild{
			layout.Rigid(p.layoutThemes),
			row("Editor font size", "Text of the editors and the data grid.", func(gtx C) D {
				return stepper(gtx, th, &p.fontLess, &p.fontMore, strconv.Itoa(fontSizes[p.fontIndex()]))
			}),
			row("Interface size", "Also with "+shortcutLabel("+")+", "+shortcutLabel("−")+" and "+shortcutLabel("0")+".", func(gtx C) D {
				return stepper(gtx, th, &p.scaleLess, &p.scaleMore, fmt.Sprintf("%d%%", int(a.uiScale()*100+0.5)))
			}),
		}
	case 1:
		return []layout.FlexChild{
			row("Rows per page", "Fetched at a time while scrolling.", number(&p.fetch)),
			row("Rows kept in memory", "Limit of each result.", number(&p.maxRows)),
			row("Notify after", "Seconds a query must take to send a notification.", number(&p.notif)),
			row("Sort tables by primary key", "Unless a column is sorted.", func(gtx C) D { return switchButton(gtx, &p.orderPKBtn, a.prefs.OrderByPrimaryKey()) }),
		}
	case 2:
		where, c := "System keyring", pal.Ok
		desc := "Kept by the system, never in the settings file."
		if !secrets.Available() {
			where, c, desc = "This session only", pal.Warn, "No system keyring was found."
		}
		return []layout.FlexChild{
			row("Confirm UPDATE and DELETE without WHERE", "Protected connections always ask.", func(gtx C) D { return switchButton(gtx, &p.warnBtn, a.prefs.WarnUnfiltered()) }),
			row("Saved passwords", desc, func(gtx C) D { return lbl(gtx, th, fontSans, 12.5, c, where) }),
		}
	default:
		return []layout.FlexChild{
			row("Check for updates", "Once a day, on GitHub. Updates are verified before installing.", func(gtx C) D { return switchButton(gtx, &p.updAutoBtn, a.prefs.UpdatesEnabled()) }),
			row(AppName+" "+Version, "Settings in "+shortPath(prefs.Dir()), func(gtx C) D {
				return pillButton(gtx, th, &p.updNowBtn, nil, "Check now", pal.Text, pal.Hover)
			}),
		}
	}
}

func (p *PrefsPanel) fontIndex() int {
	if i := slices.Index(fontSizes, p.app.prefs.FontSize); i >= 0 {
		return i
	}
	return 1 // 13, the default
}

// layoutThemes shows the themes as small windows in their colors.
func (p *PrefsPanel) layoutThemes(gtx C) D {
	a, th := p.app, p.app.th
	return layout.Inset{Top: 4, Bottom: 10}.Layout(gtx, func(gtx C) D {
		var ch []layout.FlexChild
		for i, t := range Themes {
			if i > 0 {
				ch = append(ch, layout.Rigid(layout.Spacer{Width: 12}.Layout))
			}
			sel := t.ID == a.prefs.Theme || a.prefs.Theme == "" && i == 0
			ch = append(ch, layout.Flexed(1, func(gtx C) D {
				return p.themeBtns[i].Layout(gtx, func(gtx C) D {
					b, c := pal.Border, pal.TextDim
					if p.themeBtns[i].Hovered() {
						b, c = pal.TextDim, pal.Text
					}
					if sel {
						b, c = pal.Accent, pal.TextBright
					}
					q := themePalette(t.ID)
					return layout.Flex{Axis: layout.Vertical, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx C) D {
							return rborder(gtx, b, q.Bg, 8, func(gtx C) D {
								w, h := gtx.Constraints.Max.X, gtx.Dp(78)
								px := func(v int) int { return gtx.Dp(unit.Dp(v)) }
								fillRect(gtx, q.Panel, image.Rect(px(1), px(8), w/4, h-px(8)))
								bar := func(x, y, n int, c colorNRGBA) { fillRRect(gtx, c, image.Rect(x, px(y), x+px(n), px(y+4)), px(2)) }
								for k, n := range []int{18, 24, 14} {
									bar(px(8), 18+k*12, n, q.TextDim)
								}
								x := w/4 + px(12)
								bar(x, 18, 26, q.Keyword)
								bar(x+px(31), 18, 34, q.Text)
								bar(x, 30, 18, q.Keyword)
								bar(x+px(23), 30, 44, q.String)
								bar(x, 42, 30, q.Func)
								bar(x, 54, 52, q.Accent)
								return D{Size: image.Pt(w, h)}
							})
						}),
						layout.Rigid(layout.Spacer{Height: 7}.Layout),
						layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 12.5, c, t.Name) }),
					)
				})
			}))
		}
		return layout.Flex{}.Layout(gtx, ch...)
	})
}

func themePalette(id string) Palette {
	switch id {
	case "ayu-mirage":
		return ayuMirage
	case "ayu-light":
		return ayuLight
	}
	return ayuDark
}
