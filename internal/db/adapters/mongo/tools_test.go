package mongo

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/twoojoo/lumino/internal/db"
)

func TestTranslateSQL(t *testing.T) {
	l := &language{}
	cases := map[string]string{
		"SELECT * FROM users": `db.users.find({})`,
		"select name, email from users where age > 30 and status = 'A'":                                                                              `db.users.find({age: {$gt: 30}, status: "A"}, {name: 1, email: 1, _id: 0})`,
		"SELECT * FROM users WHERE a = 1 OR (b <> 'x' AND c IS NOT NULL) ORDER BY name DESC, _id LIMIT 10 OFFSET 20":                                 `db.users.find({$or: [{a: 1}, {b: {$nin: ["x", null]}, c: {$ne: null}}]}).sort({name: -1, _id: 1}).skip(20).limit(10)`,
		"SELECT * FROM t WHERE name LIKE 'Ad_%' AND x NOT IN (1, 2) AND d BETWEEN 1 AND 5":                                                           `db.t.find({name: RegExp("^Ad..*$", "s"), x: {$nin: [1, 2, null]}, d: {$gte: 1, $lte: 5}})`,
		"SELECT * FROM t WHERE a = 1 AND a < 5":                                                                                                      `db.t.find({$and: [{a: 1}, {a: {$lt: 5}}]})`,
		"SELECT * FROM t WHERE NOT a = 1":                                                                                                            `db.t.find({a: {$nin: [1, null]}})`,
		"SELECT COUNT(*) FROM orders WHERE status = 'paid'":                                                                                          `db.orders.countDocuments({status: "paid"})`,
		"SELECT DISTINCT status FROM orders WHERE total > 10":                                                                                        `db.orders.distinct("status", {total: {$gt: 10}})`,
		"SELECT customer, COUNT(*) AS n, SUM(total) FROM orders WHERE status = 'paid' GROUP BY customer HAVING COUNT(*) > 1 ORDER BY n DESC LIMIT 5": `db.orders.aggregate([{$match: {status: "paid"}}, {$group: {_id: "$customer", n: {$sum: 1}, sum_total: {$sum: "$total"}}}, {$match: {n: {$gt: 1}}}, {$project: {_id: 0, customer: "$_id", n: 1, sum_total: 1}}, {$sort: {n: -1}}, {$limit: NumberLong("5")}])`,
		"SELECT a.b, c, AVG(x) avg_x FROM t GROUP BY a.b, c":                                                                                         `db.t.aggregate([{$group: {_id: {a_b: "$a.b", c: "$c"}, avg_x: {$avg: "$x"}}}, {$project: {_id: 0, "a.b": "$_id.a_b", c: "$_id.c", avg_x: 1}}])`,
		"INSERT INTO users (name, address.city, age) VALUES ('Ada', 'London', 36)":                                                                   `db.users.insertOne({name: "Ada", address: {city: "London"}, age: 36})`,
		"INSERT INTO t (a) VALUES (1), (-2.5), (NULL);":                                                                                              `db.t.insertMany([{a: 1}, {a: -2.5}, {a: null}])`,
		"UPDATE users SET status = 'B', n = 2 WHERE age >= 18":                                                                                       `db.users.updateMany({age: {$gte: 18}}, {$set: {status: "B", n: 2}})`,
		"DELETE FROM users WHERE status = 'X'":                                                                                                       `db.users.deleteMany({status: "X"})`,
		`SELECT "my field" FROM "my coll"`:                                                                                                           `db.getCollection("my coll").find({}, {"my field": 1, _id: 0})`,
	}
	for sql, want := range cases {
		got, err := l.TranslateSQL(sql)
		if err != nil || got != want {
			t.Errorf("%s\n got %s (%v)\nwant %s", sql, got, err, want)
			continue
		}
		if _, err := parseStatement(got); err != nil {
			t.Errorf("%s: translation doesn't parse: %v", got, err)
		}
	}
	for _, bad := range []string{"SELECT * FROM a JOIN b ON a.x = b.y", "SELECT name, COUNT(*) FROM t", "CREATE TABLE t (a int)",
		"SELECT * FROM t WHERE", "SELECT * FROM t HAVING a > 1", "SELECT DISTINCT a, b FROM t"} {
		if got, err := l.TranslateSQL(bad); err == nil {
			t.Errorf("%s translated to %s", bad, got)
		}
	}
}

func TestAnalyzeAndSuggest(t *testing.T) {
	docs := []bson.D{
		{{Key: "_id", Value: int32(1)}, {Key: "n", Value: int32(5)}, {Key: "tags", Value: bson.A{"a", "b"}}, {Key: "o", Value: bson.D{{Key: "x", Value: "k"}}}},
		{{Key: "_id", Value: int32(2)}, {Key: "n", Value: 2.5}, {Key: "tags", Value: bson.A{"a"}}},
		{{Key: "_id", Value: int32(3)}, {Key: "n", Value: "text"}},
	}
	fs := analyze(docs)
	got := map[string]*fieldAcc{}
	var paths []string
	for _, f := range fs {
		got[f.path] = f
		paths = append(paths, f.path)
	}
	if strings.Join(paths, ",") != "_id,n,tags,tags[],o,o.x" {
		t.Fatalf("paths %v", paths)
	}
	if n := got["n"]; n.present != 3 || n.types["int"] != 1 || n.types["double"] != 1 || n.types["string"] != 1 || shellLit(n.min) != "2.5" || shellLit(n.max) != "5" {
		t.Fatalf("n: %+v", n)
	}
	if tg := got["tags[]"]; tg.values[`"a"`] != 2 || tg.present != 2 {
		t.Fatalf("tags[]: %+v", tg)
	}
	lang := &language{}
	ref := db.ObjectRef{Name: "orders"}
	find := bson.D{{Key: "find", Value: "orders"}, {Key: "filter", Value: bson.D{{Key: "total", Value: bson.D{{Key: "$gt", Value: int32(5)}}}, {Key: "status", Value: "A"}}},
		{Key: "sort", Value: bson.D{{Key: "created", Value: int32(-1)}}}}
	rep := &db.ExplainReport{Plan: db.PlanNode{Stage: "SORT", Children: []db.PlanNode{{Stage: "COLLSCAN"}}}, DocsExamined: 1000, Returned: 3}
	s := suggestIndexes(ref, find, rep, nil, lang)
	if len(s) != 1 || s[0].Keys != "{status: 1, created: -1, total: 1}" || s[0].Statement != "db.orders.createIndex({status: 1, created: -1, total: 1})" {
		t.Fatalf("suggestion %+v", s)
	}
	// an index with these keys already exists
	if s := suggestIndexes(ref, find, rep, []bson.D{{{Key: "key", Value: bson.D{{Key: "status", Value: int32(1)}, {Key: "created", Value: int32(-1)}, {Key: "total", Value: int32(1)}, {Key: "x", Value: int32(1)}}}}}, lang); s != nil {
		t.Fatalf("existing index: %+v", s)
	}
	// a selective index scan needs nothing
	ok := &db.ExplainReport{Plan: db.PlanNode{Stage: "FETCH", Children: []db.PlanNode{{Stage: "IXSCAN"}}}, DocsExamined: 3, Returned: 3}
	if s := suggestIndexes(ref, find, ok, nil, lang); s != nil {
		t.Fatalf("no suggestion expected: %+v", s)
	}
	n := planNode(bson.D{{Key: "stage", Value: "FETCH"}, {Key: "nReturned", Value: int32(3)}, {Key: "inputStage", Value: bson.D{{Key: "stage", Value: "IXSCAN"},
		{Key: "indexName", Value: "a_1"}, {Key: "keyPattern", Value: bson.D{{Key: "a", Value: int32(1)}}}}}})
	if n.Stage != "FETCH" || n.NReturned != 3 || len(n.Children) != 1 || n.Children[0].Index != "a_1" || !strings.Contains(n.Children[0].Details, "keyPattern: {a: 1}") {
		t.Fatalf("plan %+v", n)
	}
}

func TestImportReaders(t *testing.T) {
	var got []bson.D
	emit := func(d bson.D) error { got = append(got, d); return nil }
	if err := readJSON(strings.NewReader(` [{"_id": {"$oid": "507f1f77bcf86cd799439011"}, "n": {"$numberLong": "5"}}, {"a": 1.5}]`), emit); err != nil {
		t.Fatal(err)
	}
	if err := readJSON(strings.NewReader("{\"x\": 1}\n{\"x\": {\"$date\": \"2024-01-01T00:00:00Z\"}}\n"), emit); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || shellLit(got[0]) != `{_id: ObjectId("507f1f77bcf86cd799439011"), n: NumberLong("5")}` || shellLit(got[3]) != `{x: ISODate("2024-01-01T00:00:00.000Z")}` {
		t.Fatalf("json %v", got)
	}
	got = nil
	if err := readCSV(strings.NewReader("\ufeffname,address.city,age,ok,when\nAda,London,36,true,2024-01-02\nBob,,x,false,\n"), true, emit); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || shellLit(got[0]) != `{name: "Ada", address: {city: "London"}, age: 36, ok: true, when: ISODate("2024-01-02T00:00:00.000Z")}` ||
		shellLit(got[1]) != `{name: "Bob", age: "x", ok: false}` {
		t.Fatalf("csv %v", got)
	}
	got = nil
	var buf bytes.Buffer
	for _, d := range []bson.D{{{Key: "a", Value: int32(1)}}, {{Key: "b", Value: "x"}}} {
		b, _ := bson.Marshal(d)
		buf.Write(b)
	}
	if err := readBSON(&buf, emit); err != nil || len(got) != 2 || shellLit(got[1]) != `{b: "x"}` {
		t.Fatalf("bson %v %v", got, err)
	}
	if err := readBSON(strings.NewReader("not bson at all"), emit); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestAdminStatements(t *testing.T) {
	l := &language{}
	coll := db.ObjectRef{Schema: "shop", Name: "orders"}
	cases := []struct {
		op   string
		ref  db.ObjectRef
		args []string
		want string
		kind db.StmtKind
	}{
		{"createIndex", coll, []string{"{status: 1}", "{unique: true}"}, `db.getSiblingDB("shop").getCollection("orders").createIndex({status: 1}, {unique: true})`, db.StmtDDL},
		{"dropIndex", coll, []string{"status_1"}, `db.getSiblingDB("shop").getCollection("orders").dropIndex("status_1")`, db.StmtDDL},
		{"setValidator", coll, []string{"{$jsonSchema: {required: [\"a\"]}}", "moderate", "warn"}, `db.getSiblingDB("shop").runCommand({collMod: "orders", validator: {$jsonSchema: {required: ["a"]}}, validationLevel: "moderate", validationAction: "warn"})`, db.StmtDDL},
		{"listUsers", db.ObjectRef{Schema: "shop"}, nil, `db.getSiblingDB("shop").runCommand({usersInfo: 1})`, db.StmtRead},
		{"createUser", db.ObjectRef{Schema: "shop"}, []string{"ada", "s3cret", `["readWrite"]`}, `db.getSiblingDB("shop").runCommand({createUser: "ada", pwd: "s3cret", roles: ["readWrite"]})`, db.StmtWrite},
		{"dropUser", db.ObjectRef{Schema: "shop"}, []string{"ada"}, `db.getSiblingDB("shop").runCommand({dropUser: "ada"})`, db.StmtWrite},
		{"grantRoles", db.ObjectRef{Schema: "shop"}, []string{"ada", `[{role: "read", db: "reports"}]`}, `db.getSiblingDB("shop").runCommand({grantRolesToUser: "ada", roles: [{role: "read", db: "reports"}]})`, db.StmtWrite},
		{"killOp", db.ObjectRef{}, []string{"123"}, `db.killOp(123)`, db.StmtWrite},
	}
	for _, c := range cases {
		got, err := l.AdminStatement(c.op, c.ref, c.args...)
		if err != nil || got != c.want {
			t.Errorf("%s: %s (%v)", c.op, got, err)
			continue
		}
		if k := l.Classify(got); k != c.kind {
			t.Errorf("%s classified %v", got, k)
		}
	}
	for _, bad := range [][]string{{"createIndex", "{}"}, {"createIndex", "{a: }"}, {"setValidator", "{}", "loose"}, {"createUser", "u", ""}, {"grantRoles", "u", "{}"}, {"nope"}} {
		if _, err := l.AdminStatement(bad[0], coll, bad[1:]...); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	q, err := l.Aggregate(db.ObjectRef{Name: "c"}, []string{"{$match: {a: 1}}", `{$group: {_id: "$a"}}`}, 20)
	if err != nil || q != `db.c.aggregate([{$match: {a: 1}}, {$group: {_id: "$a"}}, {$limit: 20}])` {
		t.Fatalf("aggregate %q %v", q, err)
	}
	if _, err := l.Aggregate(db.ObjectRef{Name: "c"}, []string{"{a: 1}"}, 0); err == nil {
		t.Fatal("bad stage accepted")
	}
	if len(l.StageTemplates()) < 15 {
		t.Fatal("stage templates")
	}
	for _, st := range l.StageTemplates() {
		if _, err := l.Aggregate(db.ObjectRef{Name: "c"}, []string{"{" + st[0] + ": " + st[1] + "}"}, 0); err != nil {
			t.Errorf("template %s: %v", st[0], err)
		}
	}
}

func TestQuotedPaths(t *testing.T) {
	l := &language{}
	orig := docNode("", bson.D{{Key: "_id", Value: bson.D{{Key: "b", Value: int32(2)}, {Key: "a", Value: int32(1)}}},
		{Key: "a.b", Value: int32(5)}, {Key: "n", Value: bson.D{{Key: "$e", Value: int32(1)}, {Key: "k", Value: int32(1)}}}})
	text := l.FormatDocument(orig)
	edited := strings.Replace(strings.Replace(text, `"a.b": 5`, `"a.b": 6`, 1), `$e: 1,`, "", 1)
	key, vals, err := l.DocumentChanges(orig, edited)
	if err != nil {
		t.Fatalf("%v\n%s", err, edited)
	}
	if key[0].Value != db.Raw("{b: 2, a: 1}") {
		t.Fatalf("composite key %v", key[0].Value)
	}
	got := map[string]any{}
	for _, v := range vals {
		got[v.Column] = v.Value
	}
	if got[`"a.b"`] != db.Raw("6") || got[`n."$e"`] != db.Unset || len(got) != 2 {
		t.Fatalf("changes %v", got)
	}
	upd, err := updateDoc(vals, noLike)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{$replaceWith: {$setField: {field: "a.b", input: "$$ROOT", value: {$literal: 6}}}}, ` +
		`{$replaceWith: {$setField: {field: "n", input: "$$ROOT", value: {$cond: [{$eq: [{$type: {$getField: {field: "n", input: "$$ROOT"}}}, "object"]}, ` +
		`{$unsetField: {field: {$literal: "$e"}, input: {$getField: {field: "n", input: "$$ROOT"}}}}, {$getField: {field: "n", input: "$$ROOT"}}]}}}}]`
	if shellLit(upd) != want {
		t.Fatalf("pipeline\n%s\nwant\n%s", shellLit(upd), want)
	}
	// plain paths keep $set / $unset
	upd, _ = updateDoc([]db.ColValue{{Column: "n.k", Kind: db.KindInt, Value: int64(2)}}, noLike)
	if shellLit(upd) != `{$set: {"n.k": 2}}` {
		t.Fatalf("plain update %s", shellLit(upd))
	}
	if p := l.RenderChange(db.ObjectRef{Name: "c"}, db.Change{Op: db.OpUpdate, Key: key, Values: vals}); !strings.HasPrefix(p, "db.c.updateOne({_id: {b: 2, a: 1}}, [{$replaceWith:") {
		t.Fatalf("render %s", p)
	}
	ins, err := insertDoc([]db.ColValue{{Column: `x."y.z"`, Kind: db.KindInt, Value: int64(1)}}, noLike)
	if err != nil || shellLit(ins) != `{x: {"y.z": 1}}` {
		t.Fatalf("insert %s %v", shellLit(ins), err)
	}
	if cell(bson.D{{Key: "b", Value: int32(1)}, {Key: "a", Value: 2.0}}) != `{"b": 1, "a": 2.0}` {
		t.Fatalf("ordered cell %v", cell(bson.D{{Key: "b", Value: int32(1)}, {Key: "a", Value: 2.0}}))
	}
	if back, _ := toBSON(`{"b": 1, "a": 2.0}`, db.KindJSON, nil); shellLit(back) != "{b: 1, a: Double(2)}" {
		t.Fatalf("back %s", shellLit(back))
	}
}

func TestIndexAdvisor(t *testing.T) {
	k := func(kv ...any) bson.D {
		d := bson.D{}
		for i := 0; i < len(kv); i += 2 {
			d = append(d, bson.E{Key: kv[i].(string), Value: kv[i+1]})
		}
		return d
	}
	specs := map[string]bson.D{
		"_id_":         {{Key: "key", Value: k("_id", int32(1))}},
		"a_1":          {{Key: "key", Value: k("a", int32(1))}},
		"a_1_b_1":      {{Key: "key", Value: k("a", int32(1), "b", int32(1))}},
		"a_1_b_1_copy": {{Key: "key", Value: k("a", int32(1), "b", int32(1))}},
		"email_1":      {{Key: "key", Value: k("email", int32(1))}, {Key: "unique", Value: true}},
		"c_1":          {{Key: "key", Value: k("c", int32(1))}},
		"d_1":          {{Key: "key", Value: k("d", int32(1))}},
		"d_sparse":     {{Key: "key", Value: k("d", int32(1))}, {Key: "sparse", Value: true}},
	}
	since := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	us := []db.IndexUsage{{Name: "_id_", Ops: 0}, {Name: "a_1", Ops: 9}, {Name: "a_1_b_1", Ops: 3}, {Name: "a_1_b_1_copy", Ops: 1},
		{Name: "email_1", Ops: 0}, {Name: "c_1", Ops: 0, Since: since}, {Name: "d_1", Ops: 4}, {Name: "d_sparse", Ops: 2}}
	indexIssues(us, specs)
	got := map[string]string{}
	for _, u := range us {
		got[u.Name] = u.Issue
	}
	want := map[string]string{
		"_id_": "", "a_1": "prefix of a_1_b_1 (which serves the same queries)", "a_1_b_1": "",
		"a_1_b_1_copy": "duplicate of a_1_b_1", "email_1": "", "c_1": "never used since 2026-01-02 03:04", "d_1": "", "d_sparse": "same keys as d_1, which covers every document",
	}
	for n, w := range want {
		if got[n] != w {
			t.Errorf("%s: %q, want %q", n, got[n], w)
		}
	}
	if prefixOf(k("a", int32(1)), k("a", int32(-1), "b", int32(1))) {
		t.Error("directions differ")
	}
	for _, c := range []struct {
		cmd  bson.D
		want string
	}{
		{k("find", "c", "filter", k("a", int32(1)), "sort", k("b", int32(-1))), `{find: "", filter: {a: 1}, sort: {b: -1}}`},
		{k("count", "c", "query", k("a", int32(1))), `{find: "", filter: {a: 1}}`},
		{k("aggregate", "c", "pipeline", bson.A{k("$match", k("x", int32(2)))}), `{find: "", filter: {x: 2}}`},
		{k("q", k("z", int32(1)), "u", k("$set", k("y", int32(1)))), `{find: "", filter: {z: 1}}`},
	} {
		f, ok := profiledFind(c.cmd)
		if !ok || shellLit(f) != c.want {
			t.Errorf("%s: %s", shellLit(c.cmd), shellLit(f))
		}
	}
	if _, ok := profiledFind(k("aggregate", "c", "pipeline", bson.A{k("$group", k("_id", nil))})); ok {
		t.Error("aggregate without $match")
	}
	l := &language{}
	for op, want := range map[string]string{
		"hideIndex":   `db.getSiblingDB("shop").runCommand({collMod: "orders", index: {name: "a_1", hidden: true}})`,
		"unhideIndex": `db.getSiblingDB("shop").runCommand({collMod: "orders", index: {name: "a_1", hidden: false}})`,
	} {
		if s, err := l.AdminStatement(op, db.ObjectRef{Schema: "shop", Name: "orders"}, "a_1"); err != nil || s != want || l.Classify(s) != db.StmtDDL {
			t.Errorf("%s: %s %v", op, s, err)
		}
	}
	if s, err := l.AdminStatement("setProfiler", db.ObjectRef{Schema: "shop"}, "1", "50"); err != nil || s != `db.getSiblingDB("shop").runCommand({profile: 1, slowms: 50})` || l.Classify(s) != db.StmtWrite {
		t.Errorf("profiler: %s %v", s, err)
	}
	if _, err := l.AdminStatement("setProfiler", db.ObjectRef{Schema: "shop"}, "3", "50"); err == nil {
		t.Error("bad level accepted")
	}
}

func TestLazyDocuments(t *testing.T) {
	r := &result{last: []bson.D{{{Key: "a", Value: int32(1)}, {Key: "b", Value: bson.D{{Key: "c", Value: "x"}}}}}}
	ds := r.Documents()
	l := ds[0].(*lazyDoc)
	if l.d == nil || len(l.n.Children) != 0 {
		t.Fatal("converted before it was asked")
	}
	n := ds[0].Node()
	if c, ok := n.Field("b"); !ok || len(c.Children) != 1 || l.d != nil || len(ds[0].Node().Children) != 2 {
		t.Fatalf("node %+v", n)
	}
}

// An explicit collation {locale: "simple"} (listed by some servers,
// SERVER-89953) is the default: not an option that sets indexes apart.
func TestOptionsKeySimpleCollation(t *testing.T) {
	simple := bson.D{{Key: "v", Value: 2}, {Key: "key", Value: bson.D{{Key: "a", Value: 1}}}, {Key: "name", Value: "a_1"},
		{Key: "collation", Value: bson.D{{Key: "locale", Value: "simple"}}}}
	if k := optionsKey(simple); k != "" {
		t.Errorf("simple collation counted as an option: %q", k)
	}
	fr := bson.D{{Key: "collation", Value: bson.D{{Key: "locale", Value: "fr"}, {Key: "strength", Value: 2}}}}
	if k := optionsKey(fr); k == "" {
		t.Error("a real collation is an option")
	}
}
