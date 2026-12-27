//go:build dev && integration

package ui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gioui.org/io/key"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// TestUISiteScreenshots renders the screenshots of the website
// (internal/site/static/img) from a SQLite database. It runs only with
// LUMINO_SITE_SHOTS=<dir> (make site-shots).
func TestUISiteScreenshots(t *testing.T) {
	out := os.Getenv("LUMINO_SITE_SHOTS")
	if out == "" {
		t.Skip("LUMINO_SITE_SHOTS not set (make site-shots)")
	}
	out, _ = filepath.Abs(out)
	_ = os.MkdirAll(devDir(), 0o755)
	t.Setenv("HOME", devDir()) // the navigator shows the file as ~/site-shop.sqlite
	path := devDir("site-shop.sqlite")
	os.Remove(path)
	cfg := db.Config{Driver: "sqlite", File: path, Params: map[string]string{"create": "true"}}
	conn, err := db.Open(context.Background(), &cfg, db.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := dbtest.Load(context.Background(), conn, siteFixture()); err != nil {
		t.Fatal(err)
	}
	conn.Close()

	h := newHarness(t, []db.Config{{ID: "shop", Name: "shop", Driver: "sqlite", File: path}}, Options{Connection: "shop"})
	h.dir = out
	h.setWindow(1120, 700, 2) // small: shown at about its real size
	a := h.a
	h.waitFor("console", func() bool { return h.console() != nil && a.connState("shop").status == stReady })
	a.sidebar.expand(schemaKey("shop", metaKey{schema: "main"}), true)
	a.sidebar.expand(folderKey("shop", metaKey{schema: "main"}, db.ObjTable), true)
	h.waitFor("tree", func() bool { return a.connState("shop").objects[metaKey{schema: "main"}] != nil })

	c := h.console()
	c.ed.SetText(`-- top customers by revenue
SELECT c.name, c.country, count(o.id) AS orders, round(sum(o.total), 2) AS revenue
FROM customers c
JOIN orders o ON o.customer_id = c.id
WHERE o.status <> 'cancelled'
GROUP BY c.id
ORDER BY revenue DESC;`)
	c.ed.SetCaretOffset(len(c.ed.Text()))
	c.run(false)
	h.waitFor("results", func() bool { return !c.running && len(c.results) == 1 })
	if rs := c.results[0]; rs.err != nil || len(rs.rows) == 0 {
		t.Fatalf("query: %v, %d rows", rs.err, len(rs.rows))
	}
	h.settle(300 * time.Millisecond)
	h.shot("console")

	// light theme on the same console
	a.setThemeName("ayu-light")
	h.settle(300 * time.Millisecond)
	h.shot("light")
	a.setThemeName("ayu-dark")

	// completion of a table name
	h.focusEditor(c)
	c.ed.SetText("SELECT * FROM or")
	h.typeText("d")
	// the first keystroke loads the completion metadata: type again
	h.waitFor("completion metadata", func() bool { return c.ed.comp != nil || c.cs().completion[metaKey{schema: "main"}] != nil })
	// columns of an alias
	q := "SELECT c\nFROM customers c\nJOIN orders o ON o.customer_id = c.id\nWHERE o.total > 100\nORDER BY o.created_at DESC;"
	c.ed.SetText(q)
	c.ed.SetCaretOffset(len("SELECT c"))
	h.typeText(".")
	h.waitFor("completion", func() bool { return c.ed.comp != nil && len(c.ed.comp.items) > 0 })
	h.settle(200 * time.Millisecond)
	h.shot("completion")
	h.press(key.NameEscape)

	// table data with pending edits, then the SQL review
	a.openObject("shop", db.ObjectRef{Schema: "main", Name: "customers", Type: db.ObjTable}, "data")
	tt := a.activeTab().(*TableTab)
	h.waitFor("table", func() bool { return tt.data != nil && tt.info != nil })
	tt.setText(33, 2, "m.stonebraker@example.org", false)
	tt.setText(36, 3, "Norway", false)
	tt.addRow()
	r := tt.data.Rows() - 1
	tt.setText(r, 0, "41", false)
	tt.setText(r, 1, "Mary Shaw", false)
	tt.setText(r, 2, "mary.shaw@example.com", false)
	tt.setText(r, 3, "USA", false)
	tt.setText(r, 4, "2024-11-11", false)
	h.settle(300 * time.Millisecond)
	h.shot("table")
	tt.review()
	if _, ok := a.overlay.(*SQLReview); !ok {
		t.Fatalf("no review dialog: %T", a.overlay)
	}
	h.settle(300 * time.Millisecond)
	h.shot("review")
	a.overlay = nil

	a.openObject("shop", db.ObjectRef{Schema: "main", Name: "orders", Type: db.ObjTable}, "structure")
	ot := a.activeTab().(*TableTab)
	h.waitFor("structure", func() bool { return ot.info != nil })
	h.settle(300 * time.Millisecond)
	h.shot("structure")

	// a destructive statement on a protected connection: typed confirmation
	prot := true
	stored, _ := a.prefs.Conn("shop")
	stored.Protected = &prot
	a.tabIdx = a.findTab(func(x Tab) bool { return x == Tab(c) })
	c.ed.SetText("DROP TABLE orders;")
	c.run(false)
	if cf, ok := a.overlay.(*Confirm); !ok || cf.typeName == "" {
		t.Fatalf("no typed confirmation: %T", a.overlay)
	}
	h.settle(300 * time.Millisecond)
	h.shot("protected")
	a.overlay = nil
}

// TestUISiteMongoScreenshots renders the MongoDB screenshots of the website
// on the disposable server of scripts/dbs (make site-shots starts it).
func TestUISiteMongoScreenshots(t *testing.T) {
	out := os.Getenv("LUMINO_SITE_SHOTS")
	if out == "" {
		t.Skip("LUMINO_SITE_SHOTS not set (make site-shots)")
	}
	out, _ = filepath.Abs(out)
	cfg := dbtest.Targets()["mongo"].Config
	cfg.ID, cfg.Name, cfg.Database, cfg.SavePassword = "shop", "shop", "shop", true
	conn, err := db.Open(context.Background(), &cfg, db.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := dbtest.Load(context.Background(), conn, siteMongoFixture()); err != nil {
		t.Fatal(err)
	}

	h := newHarness(t, []db.Config{cfg}, Options{Connection: "shop"})
	h.dir = out
	h.setWindow(1440, 900, 2)
	a := h.a
	h.waitFor("console", func() bool { return h.console() != nil && a.connState("shop").status == stReady })
	a.openPipeline("shop", db.ObjectRef{Schema: "shop", Name: "orders", Type: db.ObjCollection}, `{status: "shipped"}`)
	pt := a.activeTab().(*PipelineTab)
	dl, _ := a.connState("shop").docLanguage()
	pt.addStage(dl, "$group", `{_id: "$customer.country", orders: {$sum: 1},
 revenue: {$sum: "$total"}, last: {$max: "$created"}}`)
	pt.addStage(dl, "$sort", `{revenue: -1}`)
	h.waitFor("preview", func() bool { return pt.rs != nil && !pt.running && pt.shown == pt.editVer })
	if pt.err != nil || len(pt.rs.rows) < 4 {
		t.Fatalf("pipeline preview: %v, %d rows", pt.err, len(pt.rs.rows))
	}
	h.settle(300 * time.Millisecond)
	h.shot("pipeline")
}

// TestUISiteRedisScreenshots renders the key browser on the disposable
// Redis of scripts/dbs.
func TestUISiteRedisScreenshots(t *testing.T) {
	out := os.Getenv("LUMINO_SITE_SHOTS")
	if out == "" {
		t.Skip("LUMINO_SITE_SHOTS not set (make site-shots)")
	}
	out, _ = filepath.Abs(out)
	tg := dbtest.KeyTargets()["redis"]
	tg.Schema = "db0"
	conn := dbtest.OpenKeys(t, tg)
	dbtest.Cmd(t, dbtest.KeySession(t, conn, "db0"), "FLUSHALL\n"+siteRedisFixture()) // a disposable server
	cfg := tg.Config
	cfg.ID, cfg.Name = "shop", "shop"
	h := newHarness(t, []db.Config{cfg}, Options{Connection: "shop"})
	h.dir = out
	h.setWindow(1120, 700, 2)
	a := h.a
	h.waitFor("console", func() bool { return h.console() != nil && a.connState("shop").status == stReady })
	kt := a.openKeys("shop", "db0", "")
	h.waitFor("keys", func() bool { return kt.finished })
	for _, p := range []string{"cart:", "session:"} {
		kt.expanded[p] = true
	}
	kt.showKey("customer:7")
	h.waitFor("key", func() bool { return kt.detail.data != nil })
	d := kt.detail
	for r := 0; r < d.data.Rows(); r++ {
		if d.data.Value(r, 0) == "points" {
			d.setText(r, 1, "1450", false)
			d.grid.SelectCell(r, 1)
		}
	}
	h.settle(300 * time.Millisecond)
	a.status = ""
	h.shot("keys")
	d.revert()
	lt := a.openLog("shop", "db0", "orders")
	h.waitFor("messages", func() bool { return len(lt.list.msgs) > 0 })
	lt.startFollow()
	h.waitFor("live", func() bool { return lt.live })
	lt.list.grid.SelectCell(1, 4)
	h.settle(300 * time.Millisecond)
	a.status = ""
	h.shot("stream")
}

// TestUISiteNATSScreenshots renders a stream and the history of a key on the
// disposable NATS of scripts/dbs.
func TestUISiteNATSScreenshots(t *testing.T) {
	out := os.Getenv("LUMINO_SITE_SHOTS")
	if out == "" {
		t.Skip("LUMINO_SITE_SHOTS not set (make site-shots)")
	}
	out, _ = filepath.Abs(out)
	h := newBrokerHarness(t, "nats", func(cfg *db.Config) { cfg.Name = "shop" })
	h.fresh(siteNATSFixture(), "stream ORDERS", "stream PAYMENTS", "kv config", "kv sessions", "object invoices")
	h.dir = out
	h.setWindow(1440, 820, 2)
	a := h.a
	for _, ty := range []db.ObjectType{db.ObjStream, db.ObjBucket, db.ObjBlobStore} {
		a.sidebar.expand(folderKey(h.id, metaKey{}, ty), true)
	}
	h.row("invoices")
	lt := a.openLog(h.id, "", "ORDERS")
	h.waitFor("messages", func() bool { return len(lt.list.msgs) > 0 })
	lt.startFollow()
	h.waitFor("live", func() bool { return lt.live })
	lt.list.grid.SelectCell(1, 4)
	lt.list.value.open = true
	h.settle(300 * time.Millisecond)
	a.status = ""
	h.shot("jetstream")
	lt.unfollow()

	kt := a.openKeys(h.id, "config", "")
	h.waitFor("keys", func() bool { return kt.finished })
	kt.expanded["shop."] = true
	d := h.openKey(kt, "shop.checkout")
	d.showHistory()
	h.waitFor("history", func() bool { return d.hist != nil && len(d.hist.revs) == 4 })
	h.settle(300 * time.Millisecond)
	a.status = ""
	h.shot("kv-history")
}

// siteNATSFixture is the messaging of the shop.
func siteNATSFixture() string {
	var b strings.Builder
	b.WriteString(`stream add ORDERS --subjects 'orders.>'
stream add PAYMENTS --subjects 'payments.>'
consumer add ORDERS billing --filter 'orders.*.paid'
consumer add ORDERS shipping
kv add config --history 10
kv add sessions
object add invoices
`)
	for i := range 40 {
		status := []string{"created", "paid", "shipped"}[i%3]
		fmt.Fprintf(&b, "pub orders.%d.%s '{\"order\": %d, \"customer\": \"%s\", \"items\": [\"%s\"], \"total\": %d.90}' -H 'Trace-Id: %x' --jetstream\n",
			900+i/3, status, 900+i/3, []string{"Ada Lovelace", "Alan Turing", "Grace Hopper", "Ken Thompson"}[i/3%4],
			[]string{"KB-01", "MS-02", "HS-03", "MN-27"}[i/3%4], 20+(i/3*37)%300, 0x7f3a01+i/3*7919)
	}
	b.WriteString(`kv put config shop.checkout '{"currency": "EUR", "free_shipping_over": 80}'
kv put config shop.checkout '{"currency": "EUR", "free_shipping_over": 60}'
kv put config shop.checkout '{"currency": "EUR", "free_shipping_over": 50}'
kv put config shop.checkout '{"currency": "EUR", "free_shipping_over": 50, "guest": true}'
kv put config shop.banner 'Free shipping this week'
kv put config shop.languages '["it", "en", "de"]'
kv put config mail.sender shop@example.com
kv put config mail.retries 5
kv put config limits.cart 50
kv put sessions 9f86d081 '{"customer": 7}'`)
	return b.String()
}

// siteRedisFixture is the cache of the shop.
func siteRedisFixture() string {
	names := []string{"Ada Lovelace", "Alan Turing", "Grace Hopper", "Edsger Dijkstra", "Margaret Hamilton", "Donald Knuth", "Barbara Liskov", "Ken Thompson"}
	var b strings.Builder
	for i, n := range names {
		mail := strings.ToLower(strings.ReplaceAll(n, " ", "."))
		fmt.Fprintf(&b, "HSET customer:%d name %q email %s@example.com country %s points %d tier gold last_order %d\n", i+1, n, mail, []string{"UK", "USA", "Italy"}[i%3], 120*(i+3), 900+i)
	}
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&b, "XADD orders %d-0 customer %d product %s total %d.90 status %s\n", 1777880000000+i*431_000, i%8+1,
			[]string{"KB-01", "MS-02", "HS-03", "MN-27"}[i*i%4], 20+(i*37)%300, []string{"paid", "shipped", "pending"}[i%3])
	}
	b.WriteString(`HSET customer:7 otp 418203
HPEXPIRE customer:7 540000 FIELDS 1 otp
SADD cart:3 KB-01 MS-02
SADD cart:7 HS-03 MN-27 CB-10
EXPIRE cart:3 5400
EXPIRE cart:7 86000
SET session:9f86d081 '{"customer": 7, "since": "2026-05-04T09:12:00Z"}' EX 1500
SET session:5e884898 '{"customer": 3, "since": "2026-05-04T09:31:00Z"}' EX 3300
RPUSH queue:mail welcome:41 receipt:907 receipt:908
ZADD top:products 412 KB-01 380 MS-02 275 HS-03 190 MN-27
JSON.SET config:checkout $ '{"currency": "EUR", "free_shipping_over": 50}'
SET rate:api:10.0.0.4 17 EX 40`)
	return b.String()
}

// siteMongoFixture is the orders collection of the pipeline screenshot.
func siteMongoFixture() string {
	countries := []string{"Italy", "Netherlands", "Norway", "Germany", "Japan", "Canada"}
	statuses := []string{"shipped", "paid", "shipped", "pending", "shipped"}
	var docs []string
	for i := 0; i < 240; i++ {
		docs = append(docs, fmt.Sprintf(`{_id: %d, customer: {country: %q}, status: %q, total: %d.5, created: ISODate("2025-%02d-%02dT10:00:00Z")}`,
			i+1, countries[(i*i+i/7)%len(countries)], statuses[i%len(statuses)], 20+(i*37)%400, i%12+1, i%28+1))
	}
	return "db.orders.deleteMany({});\ndb.orders.insertMany([" + strings.Join(docs, ",\n") + "]);"
}

// siteFixture is a small shop database with plausible data.
func siteFixture() string {
	names := []string{"Ada Lovelace", "Alan Turing", "Grace Hopper", "Edsger Dijkstra", "Margaret Hamilton",
		"Donald Knuth", "Barbara Liskov", "Ken Thompson", "Frances Allen", "Dennis Ritchie", "Radia Perlman",
		"John McCarthy", "Hedy Lamarr", "Tim Berners-Lee", "Karen Spärck Jones", "Niklaus Wirth", "Sophie Wilson",
		"Bjarne Stroustrup", "Adele Goldberg", "Guido van Rossum", "Shafi Goldwasser", "Leslie Lamport",
		"Anita Borg", "Linus Torvalds", "Jean Sammet", "Rob Pike", "Lynn Conway", "Edgar Codd", "Mary Wilkes",
		"James Gosling", "Kathleen Booth", "Ward Cunningham", "Evelyn Berezin", "Michael Stonebraker",
		"Annie Easley", "Jim Gray", "Joan Clarke", "Charles Bachman", "Ida Rhodes", "Ted Codd"}
	countries := []string{"UK", "USA", "Netherlands", "Switzerland", "Italy", "Germany", "Canada", "France", "Norway", "Japan"}
	statuses := []string{"paid", "paid", "shipped", "paid", "cancelled", "shipped", "pending"}
	var b strings.Builder
	b.WriteString(`CREATE TABLE customers (id INTEGER PRIMARY KEY, name TEXT NOT NULL, email TEXT UNIQUE, country TEXT,
  joined DATE NOT NULL DEFAULT CURRENT_DATE);
CREATE TABLE products (id INTEGER PRIMARY KEY, sku TEXT NOT NULL UNIQUE, title TEXT NOT NULL, price DECIMAL(10,2) NOT NULL);
CREATE TABLE orders (id INTEGER PRIMARY KEY, customer_id INTEGER NOT NULL REFERENCES customers(id),
  product_id INTEGER NOT NULL REFERENCES products(id), quantity INTEGER NOT NULL CHECK (quantity > 0),
  total DECIMAL(10,2) NOT NULL, status TEXT NOT NULL DEFAULT 'pending', created_at TIMESTAMP NOT NULL);
CREATE INDEX orders_customer ON orders(customer_id);
CREATE INDEX orders_created ON orders(created_at);
CREATE VIEW revenue_by_country AS
  SELECT c.country, sum(o.total) AS revenue FROM orders o JOIN customers c ON c.id = o.customer_id GROUP BY c.country;
INSERT INTO products (id, sku, title, price) VALUES
  (1, 'KB-01', 'Mechanical keyboard', 129.00), (2, 'MS-02', 'Wireless mouse', 49.90), (3, 'MN-27', '27" monitor', 329.00),
  (4, 'DK-01', 'USB-C dock', 189.50), (5, 'HS-03', 'Headset', 79.00), (6, 'CB-10', 'Cable kit', 19.99);
`)
	for i, n := range names {
		email := strings.ToLower(strings.NewReplacer(" ", ".", "ä", "a", "-", "").Replace(n)) + "@example.com"
		fmt.Fprintf(&b, "INSERT INTO customers VALUES (%d, '%s', '%s', '%s', date('2023-01-01', '+%d days'));\n",
			i+1, n, email, countries[(i*7)%len(countries)], i*17)
	}
	prices := []float64{129.00, 49.90, 329.00, 189.50, 79.00, 19.99}
	seed := uint32(7)
	rnd := func(n int) int { // deterministic LCG: same screenshots on every run
		seed = seed*1664525 + 1013904223
		return int(seed>>8) % n
	}
	for i := 1; i <= 600; i++ {
		// a few customers buy a lot more than the others
		cust := rnd(len(names)) + 1
		if rnd(3) == 0 {
			cust = rnd(8) + 1
		}
		prod := rnd(len(prices)) + 1
		q := rnd(4) + 1
		fmt.Fprintf(&b, "INSERT INTO orders VALUES (%d, %d, %d, %d, %.2f, '%s', datetime('2025-01-01', '+%d hours'));\n",
			i, cust, prod, q, prices[prod-1]*float64(q), statuses[rnd(len(statuses))], i*11)
	}
	return b.String()
}
