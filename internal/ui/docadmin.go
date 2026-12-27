package ui

import (
	"context"
	"errors"
	"image"
	"slices"
	"strconv"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/widget"

	"github.com/twoojoo/lumino/internal/db"
)

// Shared helpers of the management features of document databases:
// statements reviewed then run under the connection policies, reads of
// documents, and a small form dialog.

// docTools returns the management features of a connection (nil when the
// database has none or is not connected).
func (cs *connState) docTools() db.DocumentTools {
	if cs.conn == nil {
		return nil
	}
	t, _ := db.As[db.DocumentTools](cs.conn)
	return t
}

// docLanguage returns the document language of a connection.
func (cs *connState) docLanguage() (db.DocumentLanguage, bool) {
	dl, ok := cs.language().(db.DocumentLanguage)
	return dl, ok
}

// runStatement runs one statement on a fresh session (in schema unless
// empty, read-only on read-only connections), drains its result and returns
// what the database said.
func runStatement(ctx context.Context, conn db.Conn, ro bool, schema, stmt string) ([]string, error) {
	s, err := conn.Session(ctx)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	if schema != "" {
		if err := s.SetCurrentSchema(ctx, schema); err != nil {
			return nil, err
		}
	}
	if ro {
		if err := s.SetReadOnly(ctx, true); err != nil && !errors.Is(err, db.ErrNotSupported) {
			return nil, err
		}
	}
	res, err := s.Execute(ctx, stmt)
	if err != nil {
		return nil, err
	}
	defer res.Close()
	for res.Columns() != nil {
		_, more, err := res.Fetch(ctx, 1000)
		if err != nil {
			return nil, err
		}
		if !more {
			break
		}
	}
	return res.Messages(), nil
}

// reviewRun shows a management statement for review (typed confirmation
// on protected connections), then runs it; shown replaces the statement
// in the review (passwords). done runs after success.
func (a *App) reviewRun(connID, title, stmt, shown string, done func()) {
	a.reviewRunIn(connID, "", title, stmt, shown, done)
}

// reviewRunIn is reviewRun with a current schema.
func (a *App) reviewRunIn(connID, schema, title, stmt, shown string, done func()) {
	a.reviewRunWith(connID, schema, title, stmt, runHooks{shown: shown, done: done})
}

// sessionSchema is the schema of the sessions of a view: key spaces and
// logs can be objects of databases without schemas.
func (a *App) sessionSchema(connID, schema string) string {
	if cs := a.connState(connID); cs.conn != nil && !cs.caps().Schemas {
		return ""
	}
	return schema
}

// runHooks is what happens around a reviewed statement; all are optional.
type runHooks struct {
	shown string // instead of the statement (passwords)
	// before runs just before the statement, in the background: an error
	// stops it.
	before    func(ctx context.Context, conn db.Conn) error
	done      func()
	failed    func(error)
	cancelled func() // the user went back
}

// reviewRunWith is reviewRunIn for dialogs that come back when the
// statement doesn't run.
func (a *App) reviewRunWith(connID, schema, title, stmt string, h runHooks) {
	schema = a.sessionSchema(connID, schema)
	cs := a.connState(connID)
	lang := cs.language()
	if k := lang.Classify(stmt); k.Modifies() && !a.allowMutation(connID, title) {
		return
	}
	shown := h.shown
	if shown == "" {
		shown = stmt
	}
	rev := newSQLReview(a, connID, title, lang.Terminate(shown)+"\n", "", 1, func() {
		a.connectOr(connID, func(cs *connState) {
			conn, ro := cs.conn, a.connReadOnly(connID)
			var said []string
			a.do(title, func() (err error) {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
				defer cancel()
				if h.before != nil {
					err = h.before(ctx, conn)
				}
				if err == nil {
					said, err = runStatement(ctx, conn, ro, schema, stmt)
				}
				if err != nil && h.failed != nil {
					a.post(func() { h.failed(err) })
				}
				return err
			}, func() {
				if len(said) > 0 && said[0] != "" { // "already stored…" isn't just "done"
					a.flash(title+" — "+said[0], false)
				}
				if h.done != nil {
					h.done()
				}
			})
		}, func(err error) {
			a.flash(err.Error(), true)
			if h.failed != nil {
				h.failed(err)
			}
		})
	})
	rev.onCancel = h.cancelled
	a.overlay = rev
}

// queryDocs reads the documents of a read statement on a fresh session.
func (a *App) queryDocs(connID, stmt string, then func([]db.DocNode, error)) {
	cs := a.connState(connID)
	if k := cs.language().Classify(stmt); k.Modifies() {
		then(nil, errors.New("not a read statement"))
		return
	}
	a.connectOr(connID, func(cs *connState) {
		conn := cs.conn
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			var docs []db.DocNode
			err := func() error {
				s, err := conn.Session(ctx)
				if err != nil {
					return err
				}
				defer s.Close()
				_ = s.SetReadOnly(ctx, true)
				res, err := s.Execute(ctx, stmt)
				if err != nil {
					return err
				}
				defer res.Close()
				for res.Columns() != nil && len(docs) < 10000 {
					rows, more, err := res.Fetch(ctx, 1000)
					if err != nil {
						return err
					}
					d := docsOf(res, len(rows))
					if d == nil {
						return errors.New("the result has no documents")
					}
					docs = append(docs, db.Nodes(d)...)
					if !more {
						break
					}
				}
				return nil
			}()
			a.post(func() { then(docs, err) })
		}()
	}, func(err error) { then(nil, err) })
}

// ---- form dialog ----

// formField is a field of a FormDialog: code (in the connection's
// language), multi-line code, or plain text (masked for passwords).
type formField struct {
	label  string
	hint   string
	code   *CodeEditor
	text   widget.Editor
	multi  bool
	plain  bool
	masked bool
	height int // dp of a multi-line field (0 = 200)
}

// FormDialog asks a few values; submit validates them and returns an
// error to show, or nil to close.
type FormDialog struct {
	app      *App
	title    string
	note     string
	fields   []*formField
	submit   func(vals []string) error
	err      string
	done     bool
	ok, canc widget.Clickable
	okLabel  string
	d        dialog
	initial  []string
}

func (f *FormDialog) unsaved() bool { return !slices.Equal(f.values(), f.initial) }

func newFormDialog(a *App, lang db.Language, title, note string, submit func([]string) error, fields ...*formField) *FormDialog {
	f := &FormDialog{app: a, title: title, note: note, fields: fields, submit: submit, okLabel: "Review…"}
	for _, fl := range fields {
		if fl.plain {
			fl.text.SingleLine, fl.text.Submit = true, true
			if fl.masked {
				fl.text.Mask = '•'
			}
			continue
		}
		init := ""
		if fl.code != nil {
			init = fl.code.Text()
		}
		fl.code = newCodeEditor(a, init)
		fl.code.setLanguage(lang)
		fl.code.SingleLine = !fl.multi
		fl.code.Hint = fl.hint
		fl.code.OnSubmit = f.run
		fl.code.OnCommand = func(cmd string) bool { f.run(); return true }
		fl.code.Completer = func(e *CodeEditor) *compRequest { return queryItems(lang, nil) }
	}
	f.initial = f.values()
	return f
}

// codeField is a one-line code field with an initial text.
func codeField(label, hint, text string) *formField {
	e := newCodeEditor(nil, text)
	return &formField{label: label, hint: hint, code: e}
}

// multiField is a multi-line code field.
func multiField(label, text string) *formField {
	f := codeField(label, "", text)
	f.multi = true
	return f
}

// textField is a plain text field.
func plainField(label, hint, text string, masked bool) *formField {
	f := &formField{label: label, hint: hint, plain: true, masked: masked}
	f.text.SetText(text)
	return f
}

func (f *FormDialog) values() []string {
	out := make([]string, len(f.fields))
	for i, fl := range f.fields {
		if fl.plain {
			out[i] = fl.text.Text()
		} else {
			out[i] = fl.code.Text()
		}
	}
	return out
}

func (f *FormDialog) run() {
	if err := f.submit(f.values()); err != nil {
		f.err = err.Error()
		return
	}
	f.done = true
}

func (f *FormDialog) Done() bool { return f.done }

func (f *FormDialog) Layout(gtx C) D {
	a, th := f.app, f.app.th
	if f.canc.Clicked(gtx) || f.d.close.Clicked(gtx) {
		f.done = true
	}
	if f.ok.Clicked(gtx) {
		f.run()
	}
	for _, fl := range f.fields {
		if !fl.plain {
			continue
		}
		for {
			ev, ok := fl.text.Update(gtx)
			if !ok {
				break
			}
			if _, ok := ev.(widget.SubmitEvent); ok {
				f.run()
			}
		}
	}
	var rows []layout.FlexChild
	if f.note != "" {
		rows = append(rows, layout.Rigid(func(gtx C) D {
			return layout.Inset{Bottom: 10}.Layout(gtx, func(gtx C) D { return a.selText(gtx, "formnote", fontSans, 12, pal.TextDim, f.note, 0) })
		}))
	}
	for _, fl := range f.fields {
		fl := fl
		rows = append(rows, layout.Rigid(func(gtx C) D {
			return layout.Inset{Bottom: 8}.Layout(gtx, func(gtx C) D {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 12, pal.Text, fl.label) }),
					layout.Rigid(layout.Spacer{Height: 4}.Layout),
					layout.Rigid(func(gtx C) D {
						switch {
						case fl.plain:
							return textField(gtx, th, &fl.text, fl.hint, false)
						case fl.multi:
							h := fl.height
							if h == 0 {
								h = 200
							}
							gtx.Constraints = layout.Exact(image.Pt(gtx.Constraints.Max.X, gtx.Dp(unitDp(h))))
							return rborder(gtx, pal.Border, pal.CodeBg, 6, func(gtx C) D { return inset(1).Layout(gtx, fl.code.Layout) })
						}
						return queryField(gtx, fl.code)
					}),
				)
			})
		}))
	}
	if f.err != "" {
		rows = append(rows, layout.Rigid(func(gtx C) D {
			return a.selText(gtx, "formerr", fontMono, 12, pal.Err, f.err, 0)
		}))
	}
	return f.d.layout(gtx, th, 640, icEdit, f.title, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	}, footerButtons(nil,
		func(gtx C) D { return pillButton(gtx, th, &f.canc, nil, "Cancel", pal.Text, pal.Hover) },
		func(gtx C) D { return button(gtx, th, &f.ok, f.okLabel, pal.Accent) },
	))
}

// maskPassword hides a password literal in a statement shown for review.
func maskPassword(stmt, pw string) string {
	if pw == "" {
		return stmt
	}
	return strings.Replace(stmt, "pwd: "+strconv.Quote(pw), `pwd: "••••••"`, 1)
}
