package ui

import (
	"image"
	"strconv"
	"strings"

	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/secrets"
)

// Sections of the connection form.
const (
	secGeneral = iota
	secTLS
	secSSH
	secSafety
	secAdvanced
	secCount
)

func isConnURL(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.Contains(s, "://") || strings.HasPrefix(s, "file:")
}

// matches lists the drivers whose name contains the searched text.
func (d *ConnDialog) matches() []int {
	q := strings.ToLower(strings.TrimSpace(d.urlEd.Text()))
	var out []int
	for i, dr := range d.drivers {
		if q == "" || isConnURL(q) || strings.Contains(strings.ToLower(dr.Info().Name), q) {
			out = append(out, i)
		}
	}
	return out
}

func (d *ConnDialog) pickDriver(i int) {
	d.drv, d.picking, d.focused = i, false, false
	d.section = secGeneral
	d.testMsg, d.err = "", ""
	d.urlEd.SetText("")
}

// updatePicker handles the field that searches a database or takes a URL.
func (d *ConnDialog) updatePicker(gtx C) {
	d.urlEd.Submit = true
	was := d.urlLen
	submit := false
	for {
		ev, ok := d.urlEd.Update(gtx)
		if !ok {
			break
		}
		if _, ok := ev.(widget.SubmitEvent); ok {
			submit = true
		}
	}
	s := d.urlEd.Text()
	d.urlLen = len(s)
	switch {
	case isConnURL(s) && (submit || len(s)-was > 8): // pasted
		if err := d.fromURL(s); err != nil {
			d.err = "URL: " + err.Error()
			return
		}
		d.pickDriver(d.drv)
	case submit:
		if m := d.matches(); len(m) > 0 {
			d.pickDriver(m[0])
		}
	case d.urlLen != was:
		d.err = ""
	}
}

func (d *ConnDialog) layoutForm(gtx C) D {
	th := d.app.th
	d.d.err = d.err
	if d.picking {
		if !d.focused {
			gtx.Execute(key.FocusCmd{Tag: &d.urlEd})
			d.focused = true
		}
		return d.d.layoutRail(gtx, th, [2]unit.Dp{760, 520}, "", nil, nil, 0, "Choose a database", func(gtx C) D { return d.layoutPicker(gtx) }, nil)
	}
	title := "New connection"
	if d.editing != "" {
		title = "Edit connection"
	}
	secs := d.sections()
	if !secs[d.section] {
		d.section = secGeneral
	}
	labels := [secCount]string{"General", "Encryption", "SSH tunnel", "Safety", "Advanced"}
	icons := [secCount]*widget.Icon{icDatabase, icLock, icLink, icSecurity, icTool}
	var items []railItem
	var at []int
	sel := 0
	for i := range labels {
		if !secs[i] {
			continue
		}
		if i == d.section {
			sel = len(items)
		}
		items = append(items, railItem{ic: icons[i], label: labels[i], marked: d.customized(i)})
		at = append(at, i)
	}
	for i := range at {
		if d.railBtns[i].Clicked(gtx) {
			d.section, sel = at[i], i
			d.d.list.Position = layout.Position{}
		}
	}
	return d.d.layoutRail(gtx, th, [2]unit.Dp{760, 520}, title, items, d.railBtns[:], sel, labels[d.section], func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, d.fields(formRows{th: th}, d.section)...)
	}, d.footer())
}

// sections tells which sections the database has.
func (d *ConnDialog) sections() [secCount]bool {
	info := d.info()
	return [secCount]bool{true, info.Caps.TLS, info.Has(db.FieldHost), true, true}
}

// customized tells whether a section was changed from the defaults.
func (d *ConnDialog) customized(sec int) bool {
	switch sec {
	case secTLS:
		return d.tlsMode != 0
	case secSSH:
		return d.useSSH
	case secSafety:
		return d.protected != 0 || d.readOnly
	case secAdvanced:
		for _, c := range d.info().Choices {
			if c.Secrets == nil && d.choiceSel[c.Param] != 0 {
				return true
			}
		}
		for _, p := range d.info().Params {
			if p.When == nil && strings.TrimSpace(d.paramEd(p.Param).Text()) != "" {
				return true
			}
		}
		return strings.TrimSpace(d.params.Text()) != "" || strings.TrimSpace(d.initSQL.Text()) != ""
	}
	return false
}

func (d *ConnDialog) footer() layout.Widget {
	a, th := d.app, d.app.th
	return footerButtons(func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &d.testBtn, icPlug, "Test", pal.Text, colorNRGBA{}) }),
			layout.Rigid(layout.Spacer{Width: 8}.Layout),
			layout.Flexed(1, func(gtx C) D {
				if d.testMsg == "" {
					return D{}
				}
				c := pal.Err
				if d.testOK {
					c = pal.Ok
				} else if d.testing {
					c = pal.TextDim
				}
				return a.tipLbl(gtx, "conntest", fontSans, 12, c, d.testMsg)
			}),
		)
	},
		func(gtx C) D { return pillButton(gtx, th, &d.saveBtn, nil, "Save", pal.Text, colorNRGBA{}) },
		func(gtx C) D { return button(gtx, th, &d.connectBtn, "Save & connect", pal.Accent) },
	)
}

// fields are the fields of a section.
func (d *ConnDialog) fields(f formRows, sec int) []layout.FlexChild {
	th, info := d.app.th, d.info()
	var ch []layout.FlexChild
	add := func(c ...layout.FlexChild) { ch = append(ch, c...) }
	small := func(s string) layout.Widget {
		return func(gtx C) D {
			l := material.Body2(th, s)
			l.Color, l.TextSize = pal.TextDim, 12
			return l.Layout(gtx)
		}
	}
	choices := func(secret bool) {
		for _, c := range info.Choices {
			if (c.Secrets != nil) != secret {
				continue
			}
			add(f.row(c.Label, func(gtx C) D { return options(gtx, th, d.choiceBtns[c.Param], c.Labels, d.choiceSel[c.Param]) }))
			if c.Hint != "" {
				add(f.under(small(c.Hint)))
			}
		}
	}
	params := func(needed bool) {
		for _, p := range info.Params {
			if (p.When != nil) == needed && p.Shown(d.param) {
				add(f.text(p.Label, d.paramEd(p.Param), p.Hint))
			}
		}
	}
	hostPort := func(label string, host, port *widget.Editor, hint, portHint string) {
		add(f.row(label, func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, func(gtx C) D { return textField(gtx, th, host, hint, false) }),
				layout.Rigid(layout.Spacer{Width: 8}.Layout),
				layout.Rigid(func(gtx C) D {
					gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(76), gtx.Dp(76)
					return textField(gtx, th, port, portHint, false)
				}),
			)
		}))
	}
	switchRow := func(cl *widget.Clickable, title, desc string, on bool) {
		add(layout.Rigid(func(gtx C) D {
			return layout.Inset{Bottom: 8}.Layout(gtx, func(gtx C) D {
				return settingRow(gtx, th, title, desc, func(gtx C) D { return switchButton(gtx, cl, on) })
			})
		}))
	}
	switch sec {
	case secGeneral:
		add(f.row("Database type", func(gtx C) D { return d.layoutDriver(gtx) }),
			f.row("Name", func(gtx C) D {
				return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
					layout.Flexed(1, func(gtx C) D { return textField(gtx, th, &d.name, "optional", false) }),
					layout.Rigid(layout.Spacer{Width: 8}.Layout),
					layout.Rigid(func(gtx C) D { return d.layoutColorButton(gtx) }),
				)
			}))
		if d.colorOpen {
			add(f.under(d.layoutColors))
		}
		if info.Has(db.FieldFile) {
			add(f.text("File", &d.file, "/path/to/database.sqlite"),
				f.under(func(gtx C) D {
					return toggle(gtx, th, &d.createBtn, "Create the file if it doesn't exist", d.createFile)
				}))
		}
		if info.Has(db.FieldHost) {
			hostPort("Host", &d.host, &d.port, "localhost", strconv.Itoa(info.DefaultPort))
		}
		if info.Has(db.FieldDatabase) {
			l := info.DatabaseLabel
			if l == "" {
				l = "Database"
			}
			add(f.text(l, &d.database, info.DefaultDB))
		}
		choices(true) // naming the secret: before it
		secret, alone := d.secretLabel()
		user := info.Has(db.FieldUser) && !alone
		pass := info.Has(db.FieldPassword) && secret != noSecret
		password := func(gtx C) D {
			return layout.Stack{Alignment: layout.E}.Layout(gtx,
				layout.Stacked(func(gtx C) D { return textField(gtx, th, &d.password, "", false) }),
				layout.Stacked(func(gtx C) D {
					ic := icEye
					if d.pwVisible {
						ic = icEyeOff
					}
					return layout.Inset{Right: 5}.Layout(gtx, func(gtx C) D { return iconOnly(gtx, &d.showPw, ic, 15) })
				}),
			)
		}
		if user {
			add(f.text("User", &d.user, info.DefaultUser))
		}
		if pass {
			add(f.row(secret, password))
			l := "Save in the system keyring"
			if !secrets.Available() {
				l = "Remember for this session (no system keyring)"
			}
			add(f.under(func(gtx C) D { return toggle(gtx, th, &d.savePwBtn, l, d.savePw) }))
		}
		params(true)
	case secTLS:
		add(f.row("TLS", func(gtx C) D { return options(gtx, th, d.tlsBtns[:], tlsLabels, d.tlsMode) }),
			f.under(small([]string{"What the driver does when nothing is set.", "The connection is not encrypted.",
				"Encrypted, without checking who the server is.", "Encrypted; the certificate must come from a trusted authority.",
				"Encrypted; trusted authority and matching host name."}[d.tlsMode])))
		if d.tlsMode >= 2 {
			add(f.text("CA certificate", &d.caFile, "empty = system roots"), f.text("Client cert", &d.certFile, "optional"), f.text("Client key", &d.keyFile, "optional"))
			if d.tlsMode == 4 {
				add(f.text("Server name", &d.serverName, "default: host"))
			}
		}
	case secSSH:
		switchRow(&d.sshBtn, "Connect through an SSH server", "For databases reachable only from another machine.", d.useSSH)
		if !d.useSSH {
			break
		}
		hostPort("SSH host", &d.sshHost, &d.sshPort, "bastion.example.com", "22")
		add(f.text("SSH user", &d.sshUser, ""),
			f.row("Sign in with", func(gtx C) D {
				return options(gtx, th, d.sshBtns[:], []string{"Password", "Private key", "SSH agent"}, d.sshAuth)
			}))
		switch d.sshAuth {
		case 0:
			add(f.text("SSH password", &d.sshSecret, ""))
		case 1:
			add(f.text("Key file", &d.sshKey, "~/.ssh/id_ed25519"), f.text("Passphrase", &d.sshSecret, "if the key is encrypted"))
		}
	case secSafety:
		add(f.row("Production", func(gtx C) D {
			return options(gtx, th, d.protBtns[:], []string{"Automatic", "Protected", "Not protected"}, d.protected)
		}), f.under(small([]string{"Protected when the name looks like production.",
			"Red frame, manual transactions, every change is confirmed.", "Changes run without the confirmations of production."}[d.protected])))
		switchRow(&d.roBtn, "Read-only", "Blocks every statement that changes data or schema.", d.readOnly)
	case secAdvanced:
		choices(false)
		params(false)
		add(f.row("Parameters", func(gtx C) D { return textArea(gtx, th, &d.params, "driver options, one key=value per line", 76) }),
			f.row("On connect", func(gtx C) D {
				return textArea(gtx, th, &d.initSQL, "statements run on every new session", 76)
			}))
	}
	return ch
}

// layoutDriver shows the chosen database; a click changes it.
func (d *ConnDialog) layoutDriver(gtx C) D {
	th, info := d.app.th, d.info()
	return d.changeBtn.Layout(gtx, func(gtx C) D {
		c := pal.TextDim
		if d.changeBtn.Hovered() {
			c = pal.Accent
		}
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx C) D { return driverMark(gtx, th, info.ID, info.Name, 26) }),
			layout.Rigid(layout.Spacer{Width: 10}.Layout),
			layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 13.5, pal.TextBright, info.Name) }),
			layout.Rigid(layout.Spacer{Width: 12}.Layout),
			layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 12.5, c, "Change") }),
		)
	})
}

func (d *ConnDialog) layoutColorButton(gtx C) D {
	return d.colorBtn.Layout(gtx, func(gtx C) D {
		b := pal.Border
		if d.colorOpen || d.colorBtn.Hovered() {
			b = pal.Accent
		}
		return rborder(gtx, b, pal.Bg, 6, func(gtx C) D {
			return inset(8).Layout(gtx, func(gtx C) D {
				col, ok := parseHex(connColors[d.color])
				if !ok {
					col = pal.TextDim
				}
				return dot(gtx, col, 13)
			})
		})
	})
}

// layoutPicker is the first step: search a database or paste a URL.
func (d *ConnDialog) layoutPicker(gtx C) D {
	const perRow = 4
	th := d.app.th
	m := d.matches()
	rows := []layout.FlexChild{layout.Rigid(func(gtx C) D {
		return layout.Inset{Bottom: 16}.Layout(gtx, func(gtx C) D { return textField(gtx, th, &d.urlEd, "Search, or paste a connection URL", false) })
	})}
	if len(m) == 0 {
		rows = append(rows, layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 13, pal.TextDim, "No database with this name") }))
	}
	for start := 0; start < len(m); start += perRow {
		rows = append(rows, layout.Rigid(func(gtx C) D {
			var ch []layout.FlexChild
			for k := range perRow {
				if k > 0 {
					ch = append(ch, layout.Rigid(layout.Spacer{Width: 6}.Layout))
				}
				ch = append(ch, layout.Flexed(1, func(gtx C) D {
					if start+k >= len(m) {
						return D{Size: image.Pt(gtx.Constraints.Max.X, 0)}
					}
					i := m[start+k]
					info := d.drivers[i].Info()
					return d.drvBtns[i].Layout(gtx, func(gtx C) D {
						b, c := colorNRGBA{}, pal.Text
						if d.drvBtns[i].Hovered() {
							b, c = pal.Selected, pal.TextBright
						}
						return rbg(gtx, b, 8, func(gtx C) D {
							gtx.Constraints.Min.X = gtx.Constraints.Max.X
							return insetHV(8, 9).Layout(gtx, func(gtx C) D {
								return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
									layout.Rigid(func(gtx C) D { return driverMark(gtx, th, info.ID, info.Name, 30) }),
									layout.Rigid(layout.Spacer{Width: 10}.Layout),
									layout.Flexed(1, func(gtx C) D { return lbl(gtx, th, fontSans, 13, c, info.Name) }),
								)
							})
						})
					})
				}))
			}
			return layout.Inset{Bottom: 4}.Layout(gtx, func(gtx C) D { return layout.Flex{}.Layout(gtx, ch...) })
		}))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
}
