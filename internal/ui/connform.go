package ui

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"
	"github.com/xo/dburl"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/knownhosts"
	"github.com/twoojoo/lumino/internal/safety"
	"github.com/twoojoo/lumino/internal/secrets"
)

var tlsModes = []string{"", "disable", "require", "verify-ca", "verify-full"}
var tlsLabels = []string{"Default", "Off", "Require", "Verify CA", "Verify full"}
var sshAuths = []string{"password", "key", "agent"}
var connColors = []string{"", "#e6b450", "#59c2ff", "#7fd962", "#d2a6ff", "#f29668", "#95e6cb", "#f07178"}

// ConnDialog creates or edits a connection.
type ConnDialog struct {
	app     *App
	editing string // connection id ("" = new)
	drivers []db.Driver
	drv     int
	done    bool
	d       dialog

	name, host, port, database, user, password, file, urlEd widget.Editor
	caFile, certFile, keyFile, serverName                   widget.Editor
	sshHost, sshPort, sshUser, sshKey, sshSecret            widget.Editor
	initSQL, params                                         widget.Editor
	savePw, useSSH, readOnly, createFile                    bool
	tlsMode, sshAuth, protected, color                      int // protected: 0 auto, 1 yes, 2 no
	drvBtns                                                 []widget.Clickable
	tlsBtns                                                 [5]widget.Clickable
	sshBtns                                                 [3]widget.Clickable
	protBtns                                                [3]widget.Clickable
	colorBtns                                               []widget.Clickable
	savePwBtn, sshBtn, roBtn, createBtn, showPw             widget.Clickable
	testBtn, saveBtn, connectBtn, cancelBtn, urlBtn, advBtn widget.Clickable
	choiceSel                                               map[string]int // Info.Choices: selected value by parameter
	choiceBtns                                              map[string][]widget.Clickable
	paramEds                                                map[string]*widget.Editor // Info.Params, by parameter
	advanced, pwVisible                                     bool
	secretOf                                                map[string]string // typed for the other authentications, by label
	pwKnown, sshKnown                                       bool              // a password (SSH secret) was stored when the form opened
	saving                                                  bool              // waiting for the keyring
	testing                                                 bool
	testMsg                                                 string
	testOK                                                  bool
	err                                                     string
	initial                                                 string // snapshot when opened
}

// snapshot is the content of the form as text.
func (d *ConnDialog) snapshot() string {
	var b strings.Builder
	for _, ed := range []*widget.Editor{&d.name, &d.host, &d.port, &d.database, &d.user, &d.password, &d.file, &d.urlEd,
		&d.caFile, &d.certFile, &d.keyFile, &d.serverName, &d.sshHost, &d.sshPort, &d.sshUser, &d.sshKey, &d.sshSecret, &d.initSQL, &d.params} {
		b.WriteString(ed.Text() + "\x00")
	}
	for _, p := range d.info().Params {
		b.WriteString(d.paramEd(p.Param).Text() + "\x00")
	}
	fmt.Fprint(&b, d.drv, d.savePw, d.useSSH, d.readOnly, d.createFile, d.tlsMode, d.sshAuth, d.protected, d.color, d.choiceSel)
	return b.String()
}

func (d *ConnDialog) unsaved() bool { return d.snapshot() != d.initial }

// openConnDialog edits a connection ("" = new).
func (a *App) openConnDialog(id string) {
	d := &ConnDialog{app: a, editing: id, drivers: db.Drivers(), savePw: true, colorBtns: make([]widget.Clickable, len(connColors))}
	d.drvBtns = make([]widget.Clickable, len(d.drivers))
	for _, ed := range []*widget.Editor{&d.name, &d.host, &d.port, &d.database, &d.user, &d.password, &d.file, &d.urlEd,
		&d.caFile, &d.certFile, &d.keyFile, &d.serverName, &d.sshHost, &d.sshPort, &d.sshUser, &d.sshKey, &d.sshSecret} {
		ed.SingleLine = true
	}
	d.password.Mask, d.sshSecret.Mask = '•', '•'
	if c, ok := a.prefs.Conn(id); ok {
		d.load(c)
	} else {
		d.editing = ""
		for i, dr := range d.drivers {
			if dr.Info().ID == "postgres" {
				d.drv = i
			}
		}
		d.host.SetText("localhost")
		d.initial = d.snapshot()
	}
	a.overlay = d
}

func (d *ConnDialog) info() db.Info { return d.drivers[d.drv].Info() }

// paramEd is the field of a parameter of the driver.
func (d *ConnDialog) paramEd(param string) *widget.Editor {
	ed := d.paramEds[param]
	if ed == nil {
		if d.paramEds == nil {
			d.paramEds = map[string]*widget.Editor{}
		}
		ed = &widget.Editor{SingleLine: true}
		d.paramEds[param] = ed
	}
	return ed
}

// param is the value a parameter has in the form.
func (d *ConnDialog) param(name string) string {
	info := d.info()
	for _, ch := range info.Choices {
		if i := d.choiceSel[ch.Param]; ch.Param == name && i < len(ch.Values) {
			return ch.Values[i]
		}
	}
	for _, p := range info.Params {
		if p.Param == name {
			return strings.TrimSpace(d.paramEd(name).Text())
		}
	}
	return ""
}

// noSecret is the Info.SecretLabel of connections without a secret.
const noSecret = "-"

// secretLabel names the secret of the connection; alone means that it
// comes without a user.
func (d *ConnDialog) secretLabel() (label string, alone bool) {
	label = d.info().SecretLabel(d.param)
	return label, label != "Password"
}

// choose selects a value of a choice. A secret is of its authentication: the
// password isn't sent as a token.
func (d *ConnDialog) choose(param string, i int) {
	was, _ := d.secretLabel()
	d.choiceSel[param] = i
	now, _ := d.secretLabel()
	if was == now {
		return
	}
	if d.secretOf == nil {
		d.secretOf = map[string]string{}
	}
	d.secretOf[was] = d.password.Text()
	d.password.SetText(d.secretOf[now])
}

// lowerFirst starts a label with a small letter, except acronyms.
func lowerFirst(s string) string {
	if len(s) > 1 && s[1] >= 'A' && s[1] <= 'Z' {
		return s
	}
	return strings.ToLower(s[:min(1, len(s))]) + s[min(1, len(s)):]
}

func (d *ConnDialog) load(c *db.Config) {
	for i, dr := range d.drivers {
		if dr.Info().ID == c.Driver {
			d.drv = i
		}
	}
	d.name.SetText(c.Name)
	d.host.SetText(c.Host)
	if c.Port != 0 {
		d.port.SetText(strconv.Itoa(c.Port))
	}
	d.database.SetText(c.Database)
	d.user.SetText(c.User)
	d.file.SetText(c.File)
	d.savePw = c.SavePassword
	for i, m := range tlsModes {
		if m == c.TLS.Mode {
			d.tlsMode = i
		}
	}
	d.caFile.SetText(c.TLS.CAFile)
	d.certFile.SetText(c.TLS.CertFile)
	d.keyFile.SetText(c.TLS.KeyFile)
	d.serverName.SetText(c.TLS.ServerName)
	if c.SSH != nil && c.SSH.Host != "" {
		d.useSSH = true
		d.sshHost.SetText(c.SSH.Host)
		if c.SSH.Port != 0 {
			d.sshPort.SetText(strconv.Itoa(c.SSH.Port))
		}
		d.sshUser.SetText(c.SSH.User)
		d.sshKey.SetText(c.SSH.KeyFile)
		for i, a := range sshAuths {
			if a == c.SSH.Auth {
				d.sshAuth = i
			}
		}
	}
	d.initSQL.SetText(c.InitSQL)
	fileDrv := d.info().Has(db.FieldFile)
	var ps []string
	for k, v := range d.takeChoices(c.Params) {
		if fileDrv && k == "create" {
			continue // shown as the "Create the file" toggle only
		}
		ps = append(ps, k+"="+v)
	}
	sort.Strings(ps)
	d.params.SetText(strings.Join(ps, "\n"))
	d.readOnly = c.ReadOnly
	switch {
	case c.Protected == nil:
		d.protected = 0
	case *c.Protected:
		d.protected = 1
	default:
		d.protected = 2
	}
	for i, col := range connColors {
		if col == c.Color {
			d.color = i
		}
	}
	d.createFile = c.Param("create") == "true"
	d.advanced = c.InitSQL != "" || len(ps) > 0
	d.initial = d.snapshot()
	d.loadSecrets(c.ID)
}

// loadSecrets fills the secrets of the connection, later when the keyring is
// locked: what was typed meanwhile stays.
func (d *ConnDialog) loadSecrets(id string) {
	var pw, ssh string
	var pwOK, sshOK bool
	d.app.await(func() {
		pw, pwOK = secrets.Get(id, secrets.Password)
		ssh, sshOK = secrets.Get(id, secrets.SSH)
	}, func() {
		untouched := !d.unsaved()
		d.pwKnown, d.sshKnown = pwOK, sshOK
		if pwOK && d.password.Text() == "" {
			d.password.SetText(pw)
		}
		if sshOK && d.sshSecret.Text() == "" {
			d.sshSecret.SetText(ssh)
		}
		if untouched {
			d.initial = d.snapshot()
		}
	})
}

// config builds the connection from the form (secrets included).
func (d *ConnDialog) config() (db.Config, error) {
	info := d.info()
	// editing starts from the stored connection so that fields the form
	// doesn't show (Group, future ones) survive; every form field is reset
	// below and set only when the driver uses it.
	var c db.Config
	if d.editing != "" && d.app != nil && d.app.prefs != nil {
		if old, ok := d.app.prefs.Conn(d.editing); ok {
			c = *old
		}
	}
	c.ID, c.Driver, c.Name = d.editing, info.ID, strings.TrimSpace(d.name.Text())
	c.Host, c.Port, c.Database, c.User, c.File = "", 0, "", "", ""
	c.Password, c.SavePassword = "", false
	c.TLS, c.SSH, c.Params, c.Protected = db.TLSConfig{}, nil, nil, nil
	if c.ID == "" {
		c.ID = newID()
	}
	if info.Has(db.FieldHost) {
		c.Host = strings.TrimSpace(d.host.Text())
		if p := strings.TrimSpace(d.port.Text()); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil || n <= 0 || n > 65535 {
				return c, fmt.Errorf("invalid port %q", p)
			}
			c.Port = n
		}
	}
	if info.Has(db.FieldDatabase) {
		c.Database = strings.TrimSpace(d.database.Text())
	}
	secret, alone := d.secretLabel()
	if info.Has(db.FieldUser) && !alone {
		c.User = strings.TrimSpace(d.user.Text())
	}
	if info.Has(db.FieldPassword) && secret != noSecret {
		c.Password = d.password.Text()
		c.SavePassword = d.savePw
	}
	if info.Has(db.FieldFile) {
		c.File = strings.TrimSpace(d.file.Text())
		if c.File == "" {
			return c, fmt.Errorf("choose a database file")
		}
	}
	c.TLS = db.TLSConfig{Mode: tlsModes[d.tlsMode], CAFile: strings.TrimSpace(d.caFile.Text()),
		CertFile: strings.TrimSpace(d.certFile.Text()), KeyFile: strings.TrimSpace(d.keyFile.Text()),
		ServerName: strings.TrimSpace(d.serverName.Text())}
	if d.useSSH && info.Has(db.FieldHost) {
		s := &db.SSHConfig{Host: strings.TrimSpace(d.sshHost.Text()), User: strings.TrimSpace(d.sshUser.Text()),
			Auth: sshAuths[d.sshAuth], KeyFile: strings.TrimSpace(d.sshKey.Text()), Secret: d.sshSecret.Text()}
		if p := strings.TrimSpace(d.sshPort.Text()); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil {
				return c, fmt.Errorf("invalid SSH port %q", p)
			}
			s.Port = n
		}
		if s.Host == "" || s.User == "" {
			return c, fmt.Errorf("SSH tunnel: host and user are required")
		}
		if s.Auth == "key" && s.KeyFile == "" {
			return c, fmt.Errorf("SSH tunnel: choose the private key file")
		}
		c.SSH = s
	}
	c.InitSQL = strings.TrimSpace(d.initSQL.Text())
	for _, l := range strings.Split(d.params.Text(), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			return c, fmt.Errorf("parameter %q: use key=value", l)
		}
		if c.Params == nil {
			c.Params = map[string]string{}
		}
		c.Params[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	d.setChoices(&c)
	if info.Has(db.FieldFile) {
		// the toggle is the only source of "create" (load() keeps it out
		// of the Parameters text), so unchecking it really turns it off
		delete(c.Params, "create")
		if d.createFile {
			if c.Params == nil {
				c.Params = map[string]string{}
			}
			c.Params["create"] = "true"
		}
		if len(c.Params) == 0 {
			c.Params = nil
		}
	}
	c.ReadOnly = d.readOnly
	switch d.protected {
	case 1:
		on := true
		c.Protected = &on
	case 2:
		off := false
		c.Protected = &off
	}
	c.Color = connColors[d.color]
	if c.Name == "" {
		switch {
		case c.File != "":
			c.Name = shortPath(c.File)
		case c.Database != "":
			c.Name = c.Database + "@" + c.Host
		default:
			c.Name = info.Name + " " + c.Host
		}
	}
	if ck, ok := d.drivers[d.drv].(db.ConfigChecker); ok {
		if err := ck.CheckConfig(&c); err != nil {
			return c, err
		}
	}
	return c, nil
}

// fromURL fills the form from a connection URL.
func (d *ConnDialog) fromURL(s string) error {
	// drivers with their own URL syntax (several hosts, mongodb+srv…)
	for i, dr := range d.drivers {
		p, ok := dr.(db.URLParser)
		if !ok {
			continue
		}
		cfg, ok, err := p.ParseURL(s)
		if !ok {
			continue
		}
		if err != nil {
			return err
		}
		d.drv = i
		d.fillFrom(cfg)
		return nil
	}
	s = strings.TrimSpace(s)
	if len(s) > 5 && strings.EqualFold(s[:5], "file:") {
		// dburl guesses the database of a file, also PostgreSQL for a socket
		f, err := url.Parse(s)
		if err != nil {
			return err
		}
		p := f.Path
		if p == "" {
			if p, err = url.PathUnescape(f.Opaque); err != nil {
				return err
			}
		}
		for i, dr := range d.drivers {
			if slices.Contains(dr.Info().Schemes, "file") {
				d.drv = i
				d.file.SetText(p)
				d.setParams(f.Query())
				return nil
			}
		}
	}
	u, err := dburl.Parse(s)
	if err != nil {
		return err
	}
	match := func(scheme string) int {
		for i, dr := range d.drivers {
			for _, sc := range dr.Info().Schemes {
				if strings.EqualFold(sc, scheme) {
					return i
				}
			}
		}
		return -1
	}
	i := -1
	for _, sc := range []string{u.OriginalScheme, u.SchemeName, u.Dialect, u.Driver} {
		if sc = strings.SplitN(sc, "+", 2)[0]; sc != "" && i < 0 {
			i = match(sc)
		}
	}
	if i < 0 {
		return fmt.Errorf("unsupported scheme %q", u.OriginalScheme)
	}
	d.drv = i
	info := d.info()
	if info.Has(db.FieldFile) {
		p := u.Opaque
		if p == "" {
			p = u.Path
		}
		d.file.SetText(p)
		d.setParams(u.Query())
		return nil
	}
	d.host.SetText(u.Hostname())
	d.port.SetText(u.Port())
	if u.User != nil {
		d.user.SetText(u.User.Username())
		if pw, ok := u.User.Password(); ok {
			d.password.SetText(pw)
		}
	}
	d.database.SetText(strings.TrimPrefix(u.Path, "/"))
	q := u.Query()
	if m := q.Get("sslmode"); m != "" {
		for k, mode := range tlsModes {
			if mode == m {
				d.tlsMode = k
			}
		}
		q.Del("sslmode")
	}
	d.setParams(q)
	return nil
}

// setParams writes the query of a pasted URL in the parameters.
func (d *ConnDialog) setParams(q url.Values) {
	var ps []string
	for k := range q {
		ps = append(ps, k+"="+q.Get(k))
	}
	if len(ps) > 0 {
		sort.Strings(ps)
		d.params.SetText(strings.Join(ps, "\n"))
		d.advanced = true
	}
}

// fillFrom sets the address, credentials, TLS and parameters fields from
// a parsed connection.
func (d *ConnDialog) fillFrom(c db.Config) {
	d.host.SetText(c.Host)
	d.port.SetText("")
	if c.Port > 0 {
		d.port.SetText(strconv.Itoa(c.Port))
	}
	d.user.SetText(c.User)
	if c.Password != "" {
		d.password.SetText(c.Password)
	}
	d.database.SetText(c.Database)
	for k, mode := range tlsModes {
		if mode == c.TLS.Mode {
			d.tlsMode = k
		}
	}
	d.caFile.SetText(c.TLS.CAFile)
	d.certFile.SetText(c.TLS.CertFile)
	d.keyFile.SetText(c.TLS.KeyFile)
	var ps []string
	for k, v := range d.takeChoices(c.Params) {
		ps = append(ps, k+"="+v)
	}
	sort.Strings(ps)
	d.params.SetText(strings.Join(ps, "\n"))
	if len(ps) > 0 || c.TLS.Enabled() {
		d.advanced = true
	}
}

// takeChoices selects the values of the driver's choices found in params
// and returns the other parameters.
func (d *ConnDialog) takeChoices(params map[string]string) map[string]string {
	d.choiceSel = map[string]int{}
	rest := map[string]string{}
	for k, v := range params {
		rest[k] = v
	}
	for _, p := range d.info().Params {
		ed := d.paramEd(p.Param)
		ed.SetText("")
		for k, v := range rest {
			if strings.EqualFold(k, p.Param) {
				ed.SetText(v)
				delete(rest, k)
			}
		}
	}
	for _, ch := range d.info().Choices {
		for k, v := range rest {
			if !strings.EqualFold(k, ch.Param) {
				continue
			}
			for i, cv := range ch.Values {
				if i > 0 && strings.EqualFold(cv, v) {
					d.choiceSel[ch.Param] = i
					delete(rest, k)
				}
			}
		}
	}
	return rest
}

// setChoices stores the selected values of the driver's choices in c.
func (d *ConnDialog) setChoices(c *db.Config) {
	for _, ch := range d.info().Choices {
		i := d.choiceSel[ch.Param]
		if i <= 0 || i >= len(ch.Values) {
			continue
		}
		for k := range c.Params {
			if strings.EqualFold(k, ch.Param) {
				delete(c.Params, k) // the form's choice wins
			}
		}
		if c.Params == nil {
			c.Params = map[string]string{}
		}
		c.Params[ch.Param] = ch.Values[i]
	}
	for _, p := range d.info().Params {
		v := strings.TrimSpace(d.paramEd(p.Param).Text())
		if v == "" || !p.Shown(d.param) {
			continue
		}
		for k := range c.Params {
			if strings.EqualFold(k, p.Param) {
				delete(c.Params, k)
			}
		}
		if c.Params == nil {
			c.Params = map[string]string{}
		}
		c.Params[p.Param] = v
	}
}

func (d *ConnDialog) Done() bool { return d.done }

// save stores the connection and its secrets.
func (d *ConnDialog) save(connect bool) {
	a := d.app
	if d.saving {
		return
	}
	d.err = ""
	c, err := d.config()
	if err != nil {
		d.err = err.Error()
		return
	}
	d.saving = true
	store := d.secretWrites(&c)
	a.await(func() { err = store() }, func() {
		d.saving = false
		if err != nil {
			d.err = "Keyring: " + err.Error()
			return
		}
		d.saved(c, connect)
	})
}

func (d *ConnDialog) saved(c db.Config, connect bool) {
	a := d.app
	old, existed := a.prefs.Conn(c.ID)
	changed := existed && connChanged(old, &c)
	a.prefs.PutConn(c)
	a.savePrefs()
	d.done = true
	open := func() {
		if !connect {
			return
		}
		a.sidebar.expand(connKey(c.ID), true)
		a.connect(c.ID, func(cs *connState) {
			if a.findTab(func(t Tab) bool { return t.ConnID() == c.ID }) < 0 {
				a.newConsole(c.ID, "", "")
			}
		})
	}
	a.flash("Saved "+c.Name, false)
	if changed {
		// reconnect with the new settings (asking first when work is open)
		a.requestDisconnect(c.ID, open)
		return
	}
	open()
}

// storeSecrets writes the password / SSH secret of the form.
//
// An empty password field is ambiguous: in a new session a "don't save"
// password is not known, so the field opens empty. Storing "" then would
// make connect use an empty password without asking. So:
//   - saved password: stored (even empty: a valid password) unless the
//     field is empty and no password was known when the form opened
//     (keyring cleared/unavailable): connect will ask;
//   - not saved: a typed password is kept for the session; an empty field
//     forgets it, so connect asks. Either way the keyring copy is removed.
func (d *ConnDialog) storeSecrets(c *db.Config) error { return d.secretWrites(c)() }

// secretWrites returns the writes of storeSecrets, which may wait for the
// keyring: they don't use the form, so they can run in background.
func (d *ConnDialog) secretWrites(c *db.Config) func() error {
	var writes []func() error
	set := func(kind, value string, persist bool) {
		writes = append(writes, func() error { return secrets.Set(c.ID, kind, value, persist) })
	}
	forget := func(kind string) {
		writes = append(writes, func() error { secrets.Delete(c.ID, kind); return nil })
	}
	if d.info().Has(db.FieldPassword) {
		switch {
		case c.SavePassword && (c.Password != "" || d.pwKnown || d.editing == ""):
			set(secrets.Password, c.Password, true)
		case c.SavePassword:
			// unknown and empty: leave it unset, connect asks
		case c.Password != "":
			set(secrets.Password, c.Password, false)
		default:
			forget(secrets.Password)
		}
	}
	persistSSH := c.SavePassword || !d.info().Has(db.FieldPassword)
	switch {
	case c.SSH != nil && c.SSH.Secret != "":
		secret := c.SSH.Secret
		writes = append(writes, func() error { _ = secrets.Set(c.ID, secrets.SSH, secret, persistSSH); return nil })
	case !persistSSH, c.SSH != nil && d.sshKnown:
		forget(secrets.SSH) // "don't save" and a cleared field remove the keyring copy
	}
	return func() error {
		for _, w := range writes {
			if err := w(); err != nil {
				return err
			}
		}
		return nil
	}
}

// connChanged tells whether an open connection must be opened again (the
// stored settings have no secrets: they aren't compared).
func connChanged(a, b *db.Config) bool {
	ssh := func(c *db.Config) string {
		if c.SSH == nil {
			return ""
		}
		s := *c.SSH
		s.Secret = ""
		return fmt.Sprint(s)
	}
	return a.Driver != b.Driver || a.Host != b.Host || a.Port != b.Port || a.Database != b.Database || a.User != b.User ||
		a.File != b.File || a.TLS != b.TLS || ssh(a) != ssh(b) || fmt.Sprint(a.Params) != fmt.Sprint(b.Params) ||
		a.InitSQL != b.InitSQL || a.ReadOnly != b.ReadOnly
}

// test opens and closes a connection with the form settings.
func (d *ConnDialog) test() {
	a := d.app
	c, err := d.config()
	if err != nil {
		d.testMsg, d.testOK = err.Error(), false
		return
	}
	if err := safety.CheckConnection(&c); err != nil {
		d.testMsg, d.testOK = err.Error(), false
		return
	}
	d.testing, d.testMsg = true, "Connecting…"
	hostKey := knownhosts.Callback(func(host, fp string) bool {
		// the test trusts nothing new silently: report the fingerprint
		a.post(func() { d.testMsg = "SSH host " + host + " is unknown (" + fp + "): connect once to trust it" })
		return false
	})
	go func() {
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), db.ConnectTimeout)
		defer cancel()
		conn, err := db.Open(ctx, &c, db.OpenOptions{HostKey: hostKey})
		msg := ""
		if err == nil {
			err = conn.Ping(ctx)
			msg = fmt.Sprintf("Connected in %s — %s", fmtDur(time.Since(start)), conn.ServerVersion())
			conn.Close()
		}
		a.post(func() {
			d.testing = false
			if err != nil {
				if strings.HasPrefix(d.testMsg, "SSH host") {
					return
				}
				d.testMsg, d.testOK = err.Error(), false
				return
			}
			d.testMsg, d.testOK = msg, true
		})
	}()
}

func (d *ConnDialog) Layout(gtx C) D {
	a, th := d.app, d.app.th
	for i := range d.drvBtns {
		if d.drvBtns[i].Clicked(gtx) {
			d.drv = i
			d.testMsg, d.err = "", ""
		}
	}
	for i := range d.tlsBtns {
		if d.tlsBtns[i].Clicked(gtx) {
			d.tlsMode = i
		}
	}
	for i := range d.sshBtns {
		if d.sshBtns[i].Clicked(gtx) {
			d.sshAuth = i
		}
	}
	for i := range d.protBtns {
		if d.protBtns[i].Clicked(gtx) {
			d.protected = i
		}
	}
	for i := range d.colorBtns {
		if d.colorBtns[i].Clicked(gtx) {
			d.color = i
		}
	}
	if d.savePwBtn.Clicked(gtx) {
		d.savePw = !d.savePw
	}
	if d.sshBtn.Clicked(gtx) {
		d.useSSH = !d.useSSH
	}
	if d.roBtn.Clicked(gtx) {
		d.readOnly = !d.readOnly
	}
	if d.createBtn.Clicked(gtx) {
		d.createFile = !d.createFile
	}
	if d.choiceBtns == nil {
		d.choiceBtns = map[string][]widget.Clickable{}
	}
	if d.choiceSel == nil {
		d.choiceSel = map[string]int{}
	}
	for _, ch := range d.info().Choices {
		btns := d.choiceBtns[ch.Param]
		if len(btns) != len(ch.Values) {
			btns = make([]widget.Clickable, len(ch.Values))
			d.choiceBtns[ch.Param] = btns
		}
		for i := range btns {
			if btns[i].Clicked(gtx) {
				d.choose(ch.Param, i)
			}
		}
	}
	if d.advBtn.Clicked(gtx) {
		d.advanced = !d.advanced
	}
	if d.showPw.Clicked(gtx) {
		d.pwVisible = !d.pwVisible
		if d.pwVisible {
			d.password.Mask = 0
		} else {
			d.password.Mask = '•'
		}
	}
	if d.urlBtn.Clicked(gtx) {
		if err := d.fromURL(d.urlEd.Text()); err != nil {
			d.err = "URL: " + err.Error()
		} else {
			d.err = ""
			d.urlEd.SetText("")
		}
	}
	if d.testBtn.Clicked(gtx) && !d.testing {
		d.test()
	}
	if d.saveBtn.Clicked(gtx) {
		d.save(false)
	}
	if d.connectBtn.Clicked(gtx) {
		d.save(true)
	}
	if d.cancelBtn.Clicked(gtx) || d.d.close.Clicked(gtx) {
		d.done = true
	}
	info := d.info()
	title := "New connection"
	if d.editing != "" {
		title = "Edit connection"
	}
	lw := unit.Dp(120)
	field := func(label string, ed *widget.Editor, hint string) layout.FlexChild {
		return layout.Rigid(func(gtx C) D {
			return formRow(gtx, th, label, lw, func(gtx C) D { return textField(gtx, th, ed, hint, false) })
		})
	}
	d.d.err = d.err
	return d.d.layout(gtx, th, 720, icDatabase, title, func(gtx C) D {
		var ch []layout.FlexChild
		ch = append(ch,
			layout.Rigid(func(gtx C) D { return sectionTitle(gtx, th, "Database") }),
			layout.Rigid(func(gtx C) D { return d.layoutDrivers(gtx, th) }),
			layout.Rigid(func(gtx C) D { return sectionTitle(gtx, th, "Connection") }),
			field("Name", &d.name, "my database"),
			layout.Rigid(func(gtx C) D {
				return formRow(gtx, th, "From URL", lw, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Flexed(1, func(gtx C) D {
							return textField(gtx, th, &d.urlEd, "paste postgres://user:pass@host:5432/db, redis://…, mongodb://…, nats://…", true)
						}),
						layout.Rigid(layout.Spacer{Width: 6}.Layout),
						layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &d.urlBtn, nil, "Fill", pal.Text, pal.Hover) }),
					)
				})
			}),
		)
		if info.Has(db.FieldFile) {
			ch = append(ch, field("File", &d.file, "/path/to/database.sqlite"),
				layout.Rigid(func(gtx C) D {
					return layout.Inset{Left: lw}.Layout(gtx, func(gtx C) D {
						return toggle(gtx, th, &d.createBtn, "Create the file if it doesn't exist", d.createFile)
					})
				}))
		}
		if info.Has(db.FieldHost) {
			ch = append(ch, layout.Rigid(func(gtx C) D {
				return formRow(gtx, th, "Host", lw, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Flexed(1, func(gtx C) D { return textField(gtx, th, &d.host, "localhost", false) }),
						layout.Rigid(layout.Spacer{Width: 8}.Layout),
						layout.Rigid(func(gtx C) D { return lbl(gtx, th, fontSans, 12.5, pal.Text, "Port") }),
						layout.Rigid(layout.Spacer{Width: 8}.Layout),
						layout.Rigid(func(gtx C) D {
							gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(90), gtx.Dp(90)
							return textField(gtx, th, &d.port, strconv.Itoa(info.DefaultPort), true)
						}),
					)
				})
			}))
		}
		if info.Has(db.FieldDatabase) {
			lbl := info.DatabaseLabel
			if lbl == "" {
				lbl = "Database"
			}
			ch = append(ch, field(lbl, &d.database, info.DefaultDB))
		}
		// the choices naming the secret come before it
		choices := func(secrets bool) {
			for _, c := range info.Choices {
				if (c.Secrets != nil) != secrets {
					continue
				}
				ch = append(ch, layout.Rigid(func(gtx C) D {
					return formRow(gtx, th, c.Label, lw, func(gtx C) D {
						return segmented(gtx, th, d.choiceBtns[c.Param], c.Labels, d.choiceSel[c.Param])
					})
				}))
				if c.Hint != "" {
					ch = append(ch, layout.Rigid(func(gtx C) D {
						return layout.Inset{Left: lw, Bottom: 4}.Layout(gtx, func(gtx C) D {
							l := material.Body2(th, c.Hint)
							l.Color, l.TextSize = pal.TextDim, 11.5
							return l.Layout(gtx)
						})
					}))
				}
			}
		}
		choices(true)
		secret, alone := d.secretLabel()
		if info.Has(db.FieldUser) && !alone {
			ch = append(ch, field("User", &d.user, info.DefaultUser))
		}
		if info.Has(db.FieldPassword) && secret != noSecret {
			ch = append(ch, layout.Rigid(func(gtx C) D {
				return formRow(gtx, th, secret, lw, func(gtx C) D {
					return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
						layout.Flexed(1, func(gtx C) D { return textField(gtx, th, &d.password, "", false) }),
						layout.Rigid(func(gtx C) D {
							ic := icEye
							if d.pwVisible {
								ic = icEyeOff
							}
							return layout.Inset{Left: 4}.Layout(gtx, func(gtx C) D { return iconOnly(gtx, &d.showPw, ic, 16) })
						}),
					)
				})
			}), layout.Rigid(func(gtx C) D {
				return layout.Inset{Left: lw}.Layout(gtx, func(gtx C) D {
					label := "Save the " + lowerFirst(secret) + " in the system keyring"
					if !secrets.Available() {
						label = "Remember the " + lowerFirst(secret) + " for this session (no system keyring available)"
					}
					return toggle(gtx, th, &d.savePwBtn, label, d.savePw)
				})
			}))
		}
		choices(false)
		for _, p := range info.Params {
			if p.Shown(d.param) {
				ch = append(ch, field(p.Label, d.paramEd(p.Param), p.Hint))
			}
		}
		if info.Caps.TLS {
			ch = append(ch,
				layout.Rigid(func(gtx C) D { return sectionTitle(gtx, th, "TLS / SSL") }),
				layout.Rigid(func(gtx C) D {
					return formRow(gtx, th, "Mode", lw, func(gtx C) D { return segmented(gtx, th, d.tlsBtns[:], tlsLabels, d.tlsMode) })
				}),
			)
			if d.tlsMode >= 2 {
				ch = append(ch, field("CA certificate", &d.caFile, "/path/ca.pem (empty = system roots)"),
					field("Client cert", &d.certFile, "optional"), field("Client key", &d.keyFile, "optional"))
				if d.tlsMode == 4 {
					ch = append(ch, field("Server name", &d.serverName, "host name in the certificate (default: host)"))
				}
			}
		}
		if info.Has(db.FieldHost) {
			ch = append(ch,
				layout.Rigid(func(gtx C) D { return sectionTitle(gtx, th, "SSH tunnel") }),
				layout.Rigid(func(gtx C) D { return toggle(gtx, th, &d.sshBtn, "Connect through an SSH bastion", d.useSSH) }),
			)
			if d.useSSH {
				ch = append(ch,
					layout.Rigid(func(gtx C) D {
						return formRow(gtx, th, "SSH host", lw, func(gtx C) D {
							return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
								layout.Flexed(1, func(gtx C) D { return textField(gtx, th, &d.sshHost, "bastion.example.com", false) }),
								layout.Rigid(layout.Spacer{Width: 8}.Layout),
								layout.Rigid(func(gtx C) D {
									gtx.Constraints.Min.X, gtx.Constraints.Max.X = gtx.Dp(90), gtx.Dp(90)
									return textField(gtx, th, &d.sshPort, "22", true)
								}),
							)
						})
					}),
					field("SSH user", &d.sshUser, ""),
					layout.Rigid(func(gtx C) D {
						return formRow(gtx, th, "Auth", lw, func(gtx C) D {
							return segmented(gtx, th, d.sshBtns[:], []string{"Password", "Private key", "SSH agent"}, d.sshAuth)
						})
					}),
				)
				switch d.sshAuth {
				case 0:
					ch = append(ch, field("SSH password", &d.sshSecret, ""))
				case 1:
					ch = append(ch, field("Key file", &d.sshKey, "~/.ssh/id_ed25519"), field("Passphrase", &d.sshSecret, "if the key is encrypted"))
				}
			}
		}
		ch = append(ch,
			layout.Rigid(func(gtx C) D { return sectionTitle(gtx, th, "Safety") }),
			layout.Rigid(func(gtx C) D {
				return formRow(gtx, th, "Production", lw, func(gtx C) D {
					return segmented(gtx, th, d.protBtns[:], []string{"Auto (by name)", "Protected", "Not protected"}, d.protected)
				})
			}),
			layout.Rigid(func(gtx C) D {
				return layout.Inset{Left: lw}.Layout(gtx, func(gtx C) D {
					l := material.Body2(th, "Protected: red frame, manual transactions by default, confirmations for changes (typed for destructive ones).")
					l.Color, l.TextSize = pal.TextDim, 11.5
					return l.Layout(gtx)
				})
			}),
			layout.Rigid(layout.Spacer{Height: 6}.Layout),
			layout.Rigid(func(gtx C) D {
				return layout.Inset{Left: lw}.Layout(gtx, func(gtx C) D {
					return toggle(gtx, th, &d.roBtn, "Read-only: block every statement that changes data or schema", d.readOnly)
				})
			}),
			layout.Rigid(func(gtx C) D {
				return formRow(gtx, th, "Color", lw, func(gtx C) D { return d.layoutColors(gtx) })
			}),
			layout.Rigid(func(gtx C) D {
				return layout.Inset{Top: 8}.Layout(gtx, func(gtx C) D {
					ic := icCollapse
					if d.advanced {
						ic = icExpand
					}
					return d.advBtn.Layout(gtx, func(gtx C) D { return iconText(gtx, th, ic, 12, pal.TextDim, "Advanced") })
				})
			}),
		)
		if d.advanced {
			ch = append(ch,
				layout.Rigid(layout.Spacer{Height: 8}.Layout),
				layout.Rigid(func(gtx C) D {
					return formRow(gtx, th, "Parameters", lw, func(gtx C) D { return textArea(gtx, th, &d.params, "driver options, one key=value per line", 70) })
				}),
				layout.Rigid(func(gtx C) D {
					return formRow(gtx, th, "On connect", lw, func(gtx C) D {
						return textArea(gtx, th, &d.initSQL, "statements run on every new session, e.g. SET search_path TO app", 70)
					})
				}),
			)
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, ch...)
	}, footerButtons(func(gtx C) D {
		return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx C) D { return pillButton(gtx, th, &d.testBtn, icPlug, "Test", pal.Text, pal.Hover) }),
			layout.Rigid(layout.Spacer{Width: 10}.Layout),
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
		func(gtx C) D { return pillButton(gtx, th, &d.cancelBtn, nil, "Cancel", pal.Text, pal.Hover) },
		func(gtx C) D { return pillButton(gtx, th, &d.saveBtn, nil, "Save", pal.Text, pal.Hover) },
		func(gtx C) D { return button(gtx, th, &d.connectBtn, "Save & connect", pal.Accent) },
	))
}

// layoutDrivers draws the driver tiles.
func (d *ConnDialog) layoutDrivers(gtx C, th *material.Theme) D {
	perRow := 5
	var rows []layout.FlexChild
	for start := 0; start < len(d.drivers); start += perRow {
		start := start
		rows = append(rows, layout.Rigid(func(gtx C) D {
			var ch []layout.FlexChild
			for i := start; i < min(start+perRow, len(d.drivers)); i++ {
				i := i
				ch = append(ch, layout.Flexed(1, func(gtx C) D {
					return layout.Inset{Right: 6, Bottom: 6}.Layout(gtx, func(gtx C) D {
						return d.drvBtns[i].Layout(gtx, func(gtx C) D {
							sel := i == d.drv
							b, c := pal.Bg, pal.Text
							if sel {
								b, c = pal.Selected, pal.TextBright
							} else if d.drvBtns[i].Hovered() {
								b = pal.Hover
							}
							border := pal.Border
							if sel {
								border = pal.Accent
							}
							return rborder(gtx, border, b, 6, func(gtx C) D {
								gtx.Constraints.Min.X = gtx.Constraints.Max.X
								return insetHV(8, 7).Layout(gtx, func(gtx C) D {
									return iconText(gtx, th, icDatabase, 12, c, d.drivers[i].Info().Name)
								})
							})
						})
					})
				}))
			}
			for i := len(ch); i < perRow; i++ {
				ch = append(ch, layout.Flexed(1, func(gtx C) D { return D{} }))
			}
			return layout.Flex{}.Layout(gtx, ch...)
		}))
	}
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
}

func (d *ConnDialog) layoutColors(gtx C) D {
	var ch []layout.FlexChild
	for i, c := range connColors {
		i, c := i, c
		ch = append(ch, layout.Rigid(func(gtx C) D {
			return layout.Inset{Right: 6}.Layout(gtx, func(gtx C) D {
				return d.colorBtns[i].Layout(gtx, func(gtx C) D {
					col, ok := parseHex(c)
					if !ok {
						col = pal.Accent
					}
					border := pal.Border
					if i == d.color {
						border = pal.TextBright
					}
					return rborder(gtx, border, pal.Bg, 12, func(gtx C) D {
						return inset(3).Layout(gtx, func(gtx C) D {
							if c == "" {
								return dotLabel(gtx, d.app.th, "auto")
							}
							return dot(gtx, col, 16)
						})
					})
				})
			})
		}))
	}
	return layout.Flex{Alignment: layout.Middle}.Layout(gtx, ch...)
}

func dotLabel(gtx C, th *material.Theme, s string) D {
	return insetHV(4, 1).Layout(gtx, func(gtx C) D { return lbl(gtx, th, fontSans, 11, pal.TextDim, s) })
}

var _ = url.Values{}
