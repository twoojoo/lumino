package mongo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/twoojoo/lumino/internal/db"
)

// Literals must read back as the value they were written from: documents are
// edited, exported and rendered as shell text.
func TestLiteralRoundTrip(t *testing.T) {
	ns := bson.CodeWithScope{Code: "f(x)", Scope: bson.D{{Key: "x", Value: int32(1)}}}
	for name, v := range map[string]any{
		"control characters": "bell\a vtab\v nul\x00 del\x7f esc\x1b",
		"flag of England":    "\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F",
		"private use":        "\uE000 \u2028 \u00a0",
		"far date":           bson.DateTime(1<<63 - 1),
		"date before year 0": bson.DateTime(-99999999999999),
		"exact long date":    bson.DateTime(9007199254740993),
		"code with scope":    bson.A{ns},
		"symbol":             bson.A{bson.Symbol("s")},
		"db pointer":         bson.A{bson.DBPointer{DB: "a.b", Pointer: bson.ObjectID{1}}},
	} {
		back, err := parseValue(shellLit(v))
		if err != nil {
			t.Errorf("%s: %s: %v", name, shellLit(v), err)
			continue
		}
		if a, b := mustMarshal(t, v), mustMarshal(t, back); a != b {
			t.Errorf("%s: %q read back as %#v", name, shellLit(v), back)
		}
		if name == "code with scope" || strings.Contains(name, "date") {
			back, err := toBSON(ejsonText(bson.D{{Key: "v", Value: v}}), db.KindJSON, nil)
			if err != nil {
				t.Errorf("%s as Extended JSON: %v", name, err)
			} else if a, b := mustMarshal(t, v), mustMarshal(t, fieldOr(back.(bson.D), "v")); a != b {
				t.Errorf("%s: Extended JSON %s read back as %#v", name, ejsonText(v), back)
			}
		}
	}
	for src, want := range map[string]any{
		`"\ud83d\ude00 \u{1F600} a\vb"`:  "😀 😀 a\vb",
		`"\u00e9\x41\` + `'"`:            "éA'",
		`NumberLong(9007199254740993)`:   int64(9007199254740993),
		`Long(9223372036854775807)`:      int64(9223372036854775807),
		`new Date(9007199254740993)`:     bson.DateTime(9007199254740993),
		`BSONSymbol("x")`:                bson.Symbol("x"),
		`NumberInt("2147483647")`:        int32(2147483647),
		`NumberDecimal(900719925474099)`: mustDecimal(t, "900719925474099"),
	} {
		if v, err := parseValue(src); err != nil || v != want {
			t.Errorf("%s: %#v %v, want %#v", src, v, err, want)
		}
	}
	if v, err := parseValue("NumberInt(3000000000)"); err == nil {
		t.Errorf("NumberInt out of range: %#v", v)
	}
	// an interpolated template is JavaScript, not the text "${n}"
	if _, err := parseStatement("db.c.insertOne({a: `total ${n}`})"); err == nil {
		t.Error("template literal with an expression taken as text")
	}
	if got := split("db.c.insertOne({a: `one\ntwo (`})\ndb.c.drop()"); len(got) != 2 {
		t.Errorf("multi-line template: %d statements", len(got))
	}
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := bson.Marshal(bson.D{{Key: "v", Value: v}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustDecimal(t *testing.T, s string) bson.Decimal128 {
	t.Helper()
	d, err := bson.ParseDecimal128(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestNewDocumentFieldNames(t *testing.T) {
	l := &language{}
	src := `{"a.b": 1, $x: 2, "": 3, n: {"c.d": 4}, z: null}`
	vals, err := l.NewDocument(src)
	if err != nil {
		t.Fatal(err)
	}
	d, err := insertDoc(vals, noLike)
	if err != nil || shellLit(d) != src {
		t.Errorf("inserted %s (%v), written %s", shellLit(d), err, src)
	}
	// the columns of nested documents are nested again in exported inserts
	got := l.InsertText(db.ObjectRef{Name: "c"}, []db.Column{{Name: "_id", Kind: db.KindInt}, {Name: "address.city", Kind: db.KindText}, {Name: `"x.y"`, Kind: db.KindInt}},
		db.Row{int64(1), "Rome", int64(2)})
	if want := `db.c.insertOne({_id: 1, address: {city: "Rome"}, "x.y": 2});`; got != want {
		t.Errorf("insert %s, want %s", got, want)
	}
}

// The value of a mixed-type column keeps the type stored in the document.
func TestMixedColumnTypes(t *testing.T) {
	id := bson.NewObjectID()
	for _, c := range []struct {
		v    any
		k    db.Kind
		like any
		want any
	}{
		{"1.20", db.KindOther, mustDecimal(t, "1.10"), mustDecimal(t, "1.20")},
		{id.Hex(), db.KindOther, bson.NewObjectID(), id},
		{"7", db.KindOther, int64(5), int64(7)},
		{"7", db.KindOther, 5.0, 7.0},
		{float64(6), db.KindFloat, int32(5), int32(6)},
		{float64(6), db.KindFloat, int64(5), int64(6)},
		{6.5, db.KindFloat, int32(5), 6.5},
		{"plain", db.KindOther, int64(5), "plain"},
	} {
		if got, err := toBSON(c.v, c.k, c.like); err != nil || got != c.want {
			t.Errorf("%v over %#v: %#v %v, want %#v", c.v, c.like, got, err, c.want)
		}
	}
	// filters on a value whose type isn't known match it whatever it is
	l := &language{}
	if got := l.EqualsFilter("k", id.Hex(), db.KindOther); !strings.Contains(got, `ObjectId("`+id.Hex()+`")`) || !strings.Contains(got, `"`+id.Hex()+`"`) {
		t.Errorf("filter %s", got)
	}
	if got := l.EqualsFilter("k", "plain", db.KindOther); got != `{k: "plain"}` {
		t.Errorf("filter %s", got)
	}
	if got := l.EqualsFilter("k", "true", db.KindOther); got != `{k: "true"}` {
		t.Errorf("filter %s", got)
	}
}

func TestClassifyRegress(t *testing.T) {
	l := &language{}
	for src, want := range map[string]db.StmtKind{
		"db.c.update({}, {$set: {a: 1}}, {multi: true})":                                   db.StmtDestructive,
		"db.c.update({}, {$set: {a: 1}})":                                                  db.StmtWrite,
		"db.c.bulkWrite([{insertOne: {document: {}}}, {deleteMany: {filter: {}}}])":        db.StmtDestructive,
		"db.c.bulkWrite([{updateMany: {filter: {}, update: {$set: {a: 1}}}}])":             db.StmtDestructive,
		"db.c.bulkWrite([{deleteMany: {filter: {a: 1}}}])":                                 db.StmtWrite,
		"db.runCommand({update: 'c', updates: [{q: {}, u: {$set: {a: 1}}, multi: true}]})": db.StmtDestructive,
		"db.c.renameCollection('d', true)":                                                 db.StmtDestructive,
		"db.c.renameCollection('d')":                                                       db.StmtDDL,
		"db.adminCommand({renameCollection: 'a.c', to: 'a.d', dropTarget: true})":          db.StmtDestructive,
	} {
		if got := l.Classify(src); got != want {
			t.Errorf("%s: %v, want %v", src, got, want)
		}
		if unf := want == db.StmtDestructive && !strings.Contains(src, "rename"); l.Unfiltered(src) != unf {
			t.Errorf("%s: unfiltered %v", src, !unf)
		}
	}
	// calls the statement parser would ignore run as JavaScript
	for _, s := range []string{`db.c.distinct("a").sort()`, `db.c.find().toArray().reverse()`, `db.getCollectionNames().sort()`, `db.c.find().next()`, `db.c.find().hasNext()`} {
		if !l.Dynamic(s) {
			t.Errorf("%s: the calls after the operation are ignored", s)
		}
	}
	for _, s := range []string{`db.c.find().sort({a: 1}).limit(1).toArray()`, `db.c.find().count()`, `db.c.aggregate([]).explain()`, `db.c.find().explain("executionStats")`} {
		if l.Dynamic(s) {
			t.Errorf("%s is a plain statement", s)
		}
	}
}

func TestJSConversions(t *testing.T) {
	j := testShell()
	for src, want := range map[string]string{
		`({a: undefined, b: 1})`:         `{a: null, b: 1}`,
		`({n: 5n})`:                      `{n: NumberLong("5")}`,
		`NumberInt(5) + 1`:               `6`,
		`[NumberLong(5), Double(2)]`:     `[NumberLong("5"), Double(2)]`,
		`Code("f()", {x: 1})`:            `Code("f()", {x: 1})`,
		`NumberLong("9007199254740993")`: `NumberLong("9007199254740993")`,
	} {
		if got := shellLit(eval(t, j, src)); got != want {
			t.Errorf("%s = %s, want %s", src, got, want)
		}
	}
	// reading an array of a document doesn't change the types of its values
	doc := bson.D{{Key: "a", Value: bson.A{int64(5), 2.0, bson.A{int64(1)}, "x"}}}
	if err := j.r.Set("doc", j.toJS(doc)); err != nil {
		t.Fatal(err)
	}
	if got := shellLit(eval(t, j, `let sum = 0; doc.a.forEach(x => { sum += Number(x) || 0 }); doc`)); got != shellLit(doc) {
		t.Errorf("read document %s, was %s", got, shellLit(doc))
	}
	if got := shellLit(eval(t, j, `doc.a[0] = 6; doc.a.push(7); doc`)); got != `{a: [6, Double(2), [NumberLong("1")], "x", 7]}` {
		t.Errorf("changed array %s", got)
	}
	for _, src := range []string{`new Date("nonsense")`, `1n << 70n`} {
		v, err := j.r.RunString(src)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := j.toBSON(v); err == nil {
			t.Errorf("%s written as %s", src, shellLit(b))
		}
	}
}

// Scripts that would exhaust the stack, or throw while their result is
// read, fail with an error: they must not take the application down.
func TestJSRunaway(t *testing.T) {
	ctx := context.Background()
	for _, src := range []string{
		"let a = {}; a.self = a; a",
		"let b = []; b.push(b); print(b, {b}); b",
		"function f() { return f() + 1 }; f()",
		"function g() { return [1].map(g) }; g()",
		`({get a() { throw new Error("boom") }})`,
		"let c = []; c[4000000000] = 1; c",
	} {
		j := testShell()
		if _, err := j.run(ctx, src); err == nil {
			t.Errorf("%s: no error", src)
		}
		if _, err := j.run(ctx, "1"); err != nil {
			t.Errorf("after %s: %v", src, err)
		}
	}
	// an endless getter of the result is stopped by the cancellation
	j := testShell()
	cctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := j.run(cctx, `({get a() { while (true) {} }})`); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("endless getter: %v", err)
	}
	if _, err := j.run(ctx, "1"); err != nil {
		t.Errorf("after the getter: %v", err)
	}
}

// Running a script again declares its variables again, like in mongosh.
func TestJSRedeclare(t *testing.T) {
	j := testShell()
	for i := range 2 {
		res, err := j.run(context.Background(), "const k = 2, {z} = {z: 1}\nlet last; if (last === undefined) last = k + z; [last]")
		if err != nil {
			t.Fatalf("run %d: %v", i+1, err)
		}
		if rows, _, _ := res.Fetch(context.Background(), 1); len(rows) != 1 || rows[0][0] != int64(3) {
			t.Fatalf("run %d: %v", i+1, rows)
		}
		if _, err := j.run(context.Background(), "last = 9"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTranslateSQLRegress(t *testing.T) {
	l := &language{}
	for sql, want := range map[string]string{
		"SELECT name AS n, age FROM t ORDER BY n":                                            `db.t.find({}, {n: "$name", age: 1, _id: 0}).sort({name: 1})`,
		"SELECT COUNT(x) c, SUM(y) s FROM t":                                                 `db.t.aggregate([{$group: {_id: null, c: {$sum: {$cond: [{$gt: ["$x", null]}, 1, 0]}}, s: {$sum: "$y"}}}, {$project: {_id: 0, c: 1, s: 1}}])`,
		"SELECT city AS c, COUNT(*) n FROM t GROUP BY city HAVING city <> 'x' ORDER BY city": `db.t.aggregate([{$group: {_id: "$city", n: {$sum: 1}}}, {$match: {_id: {$nin: ["x", null]}}}, {$project: {_id: 0, c: "$_id", n: 1}}, {$sort: {c: 1}}])`,
		"SELECT a, b, COUNT(*) n FROM t GROUP BY a, b HAVING b = 1":                          `db.t.aggregate([{$group: {_id: {a: "$a", b: "$b"}, n: {$sum: 1}}}, {$match: {"_id.b": 1}}, {$project: {_id: 0, a: "$_id.a", b: "$_id.b", n: 1}}])`,
		"SELECT DISTINCT s FROM t WHERE x = 1 ORDER BY s DESC LIMIT 3":                       `db.t.aggregate([{$match: {x: 1}}, {$group: {_id: "$s"}}, {$project: {_id: 0, s: "$_id"}}, {$sort: {s: -1}}, {$limit: NumberLong("3")}])`,
		`SELECT * FROM t WHERE a LIKE '50\%_'`:                                               `db.t.find({a: RegExp("^50%.$", "s")})`,
		`SELECT * FROM t WHERE a LIKE 'x!_%' ESCAPE '!' AND b = 1`:                           `db.t.find({a: RegExp("^x_.*$", "s"), b: 1})`,
	} {
		if got, err := l.TranslateSQL(sql); err != nil || got != want {
			t.Errorf("%s\n got %s (%v)\nwant %s", sql, got, err, want)
		}
	}
	for _, bad := range []string{
		"SELECT * FROM t LIMIT 0",                               // limit(0) returns everything
		"SELECT city, COUNT(*) FROM t GROUP BY city ORDER BY x", // not in the result: no order
		"SELECT DISTINCT COUNT(*) n FROM t GROUP BY a",
	} {
		if got, err := l.TranslateSQL(bad); err == nil {
			t.Errorf("%s translated to %s", bad, got)
		}
	}
}

func TestGeneratedOptions(t *testing.T) {
	l := &language{}
	for _, s := range []string{
		`db.c.updateOne({a: 1}, {$set: {"b.$[e]": 1}}, {arrayFilters: [{e: 1}]})`,
		`db.c.deleteMany({a: "x"}, {collation: {locale: "en", strength: 2}})`,
		`db.c.aggregate([{$match: {}}], {let: {x: 1}})`,
		`db.c.find({}, {}, {collation: {locale: "en"}})`,
		`db.c.countDocuments({}, {limit: 5})`,
		`db.c.aggregate([]).explain()`,
	} {
		for _, target := range CodeTargets {
			if code, err := l.GenerateCode(s, "d", target, false); err == nil {
				t.Errorf("%s in %s: an option was dropped:\n%s", s, target, code)
			}
		}
	}
	if code, err := l.GenerateCode(`db.c.updateOne({a: 1}, {$set: {b: 1}}, {upsert: true})`, "d", "node", false); err != nil || !strings.Contains(code, "upsert: true") {
		t.Errorf("upsert: %s %v", code, err)
	}
	// JavaScript has no \a nor \U escape
	code, err := l.GenerateCode(`db.c.insertOne({s: "\x07\u{E0067}", d: new Date(253402300800000)})`, "d", "node", false)
	if err != nil || strings.Contains(code, `\a`) || strings.Contains(code, `\U`) || !strings.Contains(code, "new Date(253402300800000)") {
		t.Errorf("node literals: %s %v", code, err)
	}
}

func TestImportRegress(t *testing.T) {
	n := 0
	emit := func(bson.D) error { n++; return nil }
	for _, src := range []string{`[{"a": 1}, {"a": 2}`, `[{"a": 1},`, `[`, `[{"a": 1}] {"a": 2}`} {
		if err := readJSON(strings.NewReader(src), emit); err == nil {
			t.Errorf("%s: read without an error", src)
		}
	}
	n = 0
	if err := readJSON(strings.NewReader("\ufeff[{\"a\": 1}]\n"), emit); err != nil || n != 1 {
		t.Errorf("byte order mark: %d %v", n, err)
	}
	for s, want := range map[string]any{
		"00123": "00123", "+390551234": "+390551234", "12345678901234567890": "12345678901234567890", "Infinity": "Infinity", "nan": "nan", "Inf": "Inf",
		"0": int32(0), "-5": int32(-5), "0.5": 0.5, "1e3": 1000.0, "-0.25": -0.25,
	} {
		if got := csvValue(s); got != want {
			t.Errorf("CSV %s: %#v, want %#v", s, got, want)
		}
	}
	if err := readCSV(strings.NewReader("a,b\n1,2,3\n"), false, emit); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("more values than columns: %v", err)
	}
	if err := readCSV(strings.NewReader("a,b\n1,2,\n"), false, emit); err != nil {
		t.Errorf("trailing comma: %v", err)
	}
}

func TestIndexAdviceRegress(t *testing.T) {
	key := func(name string, d bson.D, opts ...bson.E) (string, bson.D) {
		return name, append(bson.D{{Key: "key", Value: d}, {Key: "name", Value: name}}, opts...)
	}
	a := bson.D{{Key: "a", Value: int32(1)}}
	ab := bson.D{{Key: "a", Value: int32(1)}, {Key: "b", Value: int32(1)}}
	for _, opt := range []bson.E{{Key: "partialFilterExpression", Value: bson.D{{Key: "b", Value: int32(1)}}}, {Key: "sparse", Value: true},
		{Key: "collation", Value: bson.D{{Key: "locale", Value: "en"}}}, {Key: "hidden", Value: true}} {
		specs := map[string]bson.D{}
		n1, s1 := key("a_1", a)
		n2, s2 := key("a_1_b_1", ab, opt)
		specs[n1], specs[n2] = s1, s2
		us := []db.IndexUsage{{Name: n1, Ops: 5}, {Name: n2, Ops: 5}}
		indexIssues(us, specs)
		if us[0].Issue != "" {
			t.Errorf("%s: a useful index called %q", opt.Key, us[0].Issue)
		}
	}
	rep := &db.ExplainReport{Plan: db.PlanNode{Stage: "COLLSCAN"}, DocsExamined: 1000, Returned: 3}
	l := &language{}
	find := func(filter, sort string) bson.D {
		f, _ := parseDocument(filter)
		s, _ := parseDocument(sort)
		return bson.D{{Key: "find", Value: "c"}, {Key: "filter", Value: f}, {Key: "sort", Value: s}}
	}
	if s := suggestIndexes(db.ObjectRef{Name: "c"}, find("{}", "{$natural: -1}"), rep, nil, l); s != nil {
		t.Errorf("natural order: %+v", s)
	}
	_, spec := key("ab", ab)
	if s := suggestIndexes(db.ObjectRef{Name: "c"}, find("{b: 1, a: 2}", "{}"), rep, []bson.D{spec}, l); s != nil {
		t.Errorf("the index on the same equality fields exists: %+v", s)
	}
}

// A trailing comment must not swallow what is appended to a statement.
func TestTrailingComments(t *testing.T) {
	l := &language{}
	ref := db.ObjectRef{Name: "c"}
	q, err := l.Browse(ref, db.BrowseQuery{Filter: "{a: 1} // mine", Limit: 5})
	if err != nil || l.Dynamic(q) {
		t.Errorf("browse %q %v", q, err)
	}
	q, err = l.Aggregate(ref, []string{"{$match: {}} // all", "{$sort: {a: 1}}"}, 5)
	if err != nil || l.Dynamic(q) {
		t.Errorf("aggregate %q %v", q, err)
	}
	if q, err := l.Explain("db.c.find({}); // all"); err != nil || q != `db.c.find({}).explain("queryPlanner")` {
		t.Errorf("explain %q %v", q, err)
	}
	if q, err := l.AdminStatement("createIndex", ref, "{a: 1} // key", "{unique: true} // opt"); err != nil || l.Classify(q) != db.StmtDDL {
		t.Errorf("index %q %v", q, err)
	}
}

func TestURLAuthSource(t *testing.T) {
	// the users of a connection string are in its database unless said
	// otherwise (connection string specification)
	for url, want := range map[string]string{
		"mongodb://u:p@h/shop":                          "shop",
		"mongodb://u:p@h/shop?authSource=admin":         "admin",
		"mongodb://u:p@h/":                              "",
		"mongodb://h/shop":                              "",
		"mongodb+srv://u:p@h.example.net/shop":          "", // the TXT record may tell
		"mongodb://u@h/shop?authMechanism=MONGODB-X509": "",
	} {
		cfg, _, err := Driver{}.ParseURL(url)
		if err != nil || cfg.Param("authSource") != want {
			t.Errorf("%s: authSource %q (%v), want %q", url, cfg.Param("authSource"), err, want)
		}
	}
}

// Negations don't select the documents where the field is null or missing:
// in SQL the comparison is unknown there, negated or not.
func TestTranslateSQLNegations(t *testing.T) {
	for where, want := range map[string]string{
		"a <> 1":                         `{a: {$nin: [1, null]}}`,
		"NOT a <> 1":                     `{a: 1}`,
		"NOT NOT a = 1":                  `{a: 1}`,
		"NOT a < 5":                      `{a: {$gte: 5}}`,
		"NOT a IN (1, 2)":                `{a: {$nin: [1, 2, null]}}`,
		"NOT a NOT IN (1, 2)":            `{a: {$in: [1, 2]}}`,
		"a NOT LIKE 'x%'":                `{a: {$not: RegExp("^x.*$", "s"), $ne: null}}`,
		"a NOT BETWEEN 1 AND 5":          `{$or: [{a: {$lt: 1}}, {a: {$gt: 5}}]}`,
		"NOT a NOT BETWEEN 1 AND 5":      `{a: {$gte: 1, $lte: 5}}`,
		"NOT a IS NULL":                  `{a: {$ne: null}}`,
		"NOT a IS NOT NULL":              `{a: null}`,
		"NOT (a = 1 OR b = 2)":           `{a: {$nin: [1, null]}, b: {$nin: [2, null]}}`,
		"NOT (a = 1 AND b = 2)":          `{$or: [{a: {$nin: [1, null]}}, {b: {$nin: [2, null]}}]}`,
		"NOT (a = 1 AND NOT b = 2)":      `{$or: [{a: {$nin: [1, null]}}, {b: 2}]}`,
		"c = 3 AND NOT (a = 1 OR b = 2)": `{c: 3, a: {$nin: [1, null]}, b: {$nin: [2, null]}}`,
	} {
		got, err := (&language{}).TranslateSQL("SELECT * FROM t WHERE " + where)
		if want = "db.t.find(" + want + ")"; err != nil || got != want {
			t.Errorf("%s\n got %s (%v)\nwant %s", where, got, err, want)
		}
	}
}
