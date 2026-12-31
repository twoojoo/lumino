//go:build integration

package conformance

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/twoojoo/lumino/internal/db"
	"github.com/twoojoo/lumino/internal/db/dbtest"
)

// databases of these tests: the default one of the connection and another
const (
	mongoRegressDB    = "lumino_regress_a"
	mongoRegressOther = "lumino_regress_b"
)

func TestMongoRegress(t *testing.T) {
	needs(t, "127.0.0.1:55017")
	ctx := context.Background()
	cfg := dbtest.Targets()["mongo"].Config
	cfg.Database = mongoRegressDB
	conn := ping(t, cfg, db.OpenOptions{})
	session := func(t *testing.T) db.Session {
		t.Helper()
		s, err := conn.Session(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	try := func(s db.Session, q string) ([]db.Row, error) {
		_, rows, err := dbtest.Query(ctx, s, q)
		return rows, err
	}
	run := func(t *testing.T, s db.Session, q string) []db.Row {
		t.Helper()
		rows, err := try(s, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return rows
	}
	// text of the first cell
	one := func(t *testing.T, s db.Session, q string) string {
		t.Helper()
		rows := run(t, s, q)
		if len(rows) != 1 {
			t.Fatalf("%s: %d rows", q, len(rows))
		}
		return fmt.Sprint(rows[0][0])
	}
	clean := func(s db.Session) {
		for _, n := range []string{mongoRegressDB, mongoRegressOther} {
			_, _ = try(s, fmt.Sprintf("db.getSiblingDB(%q).dropDatabase()", n))
		}
	}
	base := session(t)
	clean(base)
	t.Cleanup(func() {
		if s, err := conn.Session(ctx); err == nil {
			clean(s)
			s.Close()
		}
	})
	lang := conn.Language()
	dl := lang.(db.DocumentLanguage)
	coll := func(schema, name string) db.ObjectRef {
		return db.ObjectRef{Schema: schema, Name: name, Type: db.ObjCollection}
	}

	// the statements of a collection of another database run there, on a
	// session of the connection's default one
	t.Run("OtherDatabase", func(t *testing.T) {
		s := session(t)
		run(t, s, `db.same.insertMany([{_id: "a1"}, {_id: "a2"}])`)
		run(t, s, fmt.Sprintf(`db.getSiblingDB(%q).same.insertOne({_id: "b1"})`, mongoRegressOther))
		ref := coll(mongoRegressOther, "same")
		q, err := lang.Browse(ref, db.BrowseQuery{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if got := one(t, s, q); got != "b1" {
			t.Errorf("%s: %s", q, got)
		}
		q, _ = lang.Count(ref, "{_id: {$exists: true}}")
		if got := one(t, s, q); got != "1" {
			t.Errorf("%s: %s", q, got)
		}
		q, _ = dl.Aggregate(ref, []string{"{$match: {}}"}, 10)
		if got := one(t, s, q); got != "b1" {
			t.Errorf("%s: %s", q, got)
		}
		for _, truncate := range []bool{true, false} {
			q, _, _ = lang.DropStatement(ref, truncate)
			run(t, s, q)
			if got := one(t, s, `db.same.countDocuments({})`); got != "2" {
				t.Fatalf("%s removed the documents of %s: %s left", q, mongoRegressDB, got)
			}
			if got := one(t, s, fmt.Sprintf(`db.getSiblingDB(%q).same.countDocuments({})`, mongoRegressOther)); got != "0" {
				t.Errorf("%s: %s left", q, got)
			}
		}
	})

	// a grid row whose _id type isn't told by its column is still the
	// document changed
	t.Run("AmbiguousKeys", func(t *testing.T) {
		s := session(t)
		run(t, s, `db.keys.insertMany([{_id: 123, v: "int"}, {_id: "123", v: "string"}, {_id: true, v: "bool"}, {_id: "true", v: "text"},
			{_id: ObjectId("65f1c0a2e4b0a1b2c3d4e5f6"), v: "oid"}, {_id: BinData(3, "jz4cKktdTm+KmwwdLj9KWw=="), v: "uuid3"},
			{_id: BinData(5, "AQI="), v: "md5"}, {_id: {a: 1, b: "x"}, v: "doc"}, {_id: NumberDecimal("1.50"), v: "dec"}])`)
		ref := coll(mongoRegressDB, "keys")
		cols, rows, err := dbtest.Query(ctx, s, `db.keys.find({})`)
		if err != nil || len(rows) != 9 || cols[0].Kind != db.KindOther {
			t.Fatalf("%v %v %v", cols, rows, err)
		}
		for _, r := range rows {
			want := fmt.Sprint(r[1])
			key := []db.ColValue{{Column: "_id", Kind: cols[0].Kind, Value: r[0]}}
			if _, err := db.Apply(ctx, s, conn, ref, []db.Change{{Op: db.OpUpdate, Key: key, Values: []db.ColValue{{Column: "n", Kind: db.KindText, Value: want}}}}); err != nil {
				t.Errorf("update %s: %v", want, err)
			}
		}
		for _, r := range run(t, s, `db.keys.find({}, {_id: 0, v: 1, n: 1})`) {
			if len(r) != 2 || r[0] != r[1] {
				t.Errorf("another document was changed: %v", r)
			}
		}
		for _, r := range rows {
			key := []db.ColValue{{Column: "_id", Kind: cols[0].Kind, Value: r[0]}}
			if _, err := db.Apply(ctx, s, conn, ref, []db.Change{{Op: db.OpDelete, Key: key}}); err != nil {
				t.Errorf("delete %v: %v", r[1], err)
			}
			if got := one(t, s, fmt.Sprintf(`db.keys.countDocuments({v: %q})`, r[1])); got != "0" {
				t.Errorf("%v is still there", r[1])
			}
		}
		// a collection of legacy UUIDs
		run(t, s, `db.keys3.insertOne({_id: BinData(3, "jz4cKktdTm+KmwwdLj9KWw=="), v: 1})`)
		cols, rows, _ = dbtest.Query(ctx, s, `db.keys3.find({})`)
		if _, err := db.Apply(ctx, s, conn, coll(mongoRegressDB, "keys3"), []db.Change{{Op: db.OpDelete, Key: []db.ColValue{{Column: "_id", Kind: cols[0].Kind, Value: rows[0][0]}}}}); err != nil {
			t.Errorf("legacy UUID: %v", err)
		}
	})

	// a filter left out, or a variable that isn't set, must not select
	// every document
	t.Run("MissingFilter", func(t *testing.T) {
		s := session(t)
		run(t, s, `db.nofilter.insertMany([{_id: 1, u: 1}, {_id: 2, u: 2}])`)
		for _, q := range []string{
			`db.nofilter.deleteMany()`, `db.nofilter.deleteMany(null)`, `db.nofilter.remove()`, `db.nofilter.deleteOne()`,
			`let o = {}; db.nofilter.deleteMany(o.filter)`,
			`db.nofilter.bulkWrite([{deleteMany: {}}])`, `db.nofilter.bulkWrite([{deleteMany: {fliter: {_id: 1}}}])`,
			`let p = {}; db.nofilter.updateMany(p.filter, {$set: {u: 9}})`,
			`db.nofilter.findOneAndUpdate({_id: 1}, {name: "x"})`, `db.nofilter.findOneAndReplace({_id: 1}, {$set: {name: "x"}})`,
			`db.nofilter.findOneAndDelete()`,
		} {
			if _, err := try(s, q); err == nil {
				t.Errorf("%s ran", q)
			}
		}
		// undefined is null, like in mongosh
		if _, err := try(s, `let q = {}; db.nofilter.deleteMany({u: q.user})`); err != nil {
			t.Error(err)
		}
		if got := one(t, s, `db.nofilter.countDocuments({u: {$in: [1, 2]}})`); got != "2" {
			t.Errorf("%s documents left of 2", got)
		}
		// undefined options are absent ones
		if _, err := try(s, `let opt = {}; db.nofilter.updateOne({_id: 1}, {$set: {z: 1}}, {upsert: opt.up, collation: opt.coll})`); err != nil {
			t.Error(err)
		}
	})

	t.Run("BulkWriteErrors", func(t *testing.T) {
		s := session(t)
		run(t, s, `db.bulk.insertOne({_id: 1})`)
		_, err := try(s, `db.bulk.bulkWrite([{insertOne: {document: {_id: 1}}}, {insertOne: {document: {_id: 2}}}], {ordered: false})`)
		if err == nil || !strings.Contains(err.Error(), "1 of 2") {
			t.Errorf("failed operation not reported: %v", err)
		}
		if got := one(t, s, `db.bulk.countDocuments({})`); got != "2" {
			t.Errorf("unordered: %s documents", got)
		}
	})

	// a rollback after a cancelled statement ends the transaction on the
	// server: its locks would block the others for a minute
	t.Run("CancelledRollback", func(t *testing.T) {
		s, other := session(t), session(t)
		run(t, s, `db.locks.insertOne({_id: 1, n: 0})`)
		if err := s.Begin(ctx); err != nil {
			t.Fatal(err)
		}
		run(t, s, `db.locks.updateOne({_id: 1}, {$set: {n: 1}})`)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := s.Rollback(cctx); err != nil {
			t.Fatal(err)
		}
		if _, err := try(other, `db.runCommand({update: "locks", updates: [{q: {_id: 1}, u: {$set: {n: 2}}}], maxTimeMS: 3000})`); err != nil {
			t.Errorf("the document is still locked: %v", err)
		}
	})

	// a pipeline writing its result runs even when nobody reads the cursor
	t.Run("ScriptOut", func(t *testing.T) {
		s := session(t)
		run(t, s, `db.outsrc.insertOne({_id: 1})`)
		run(t, s, `for (const to of ["out1", "out2"]) { db.outsrc.aggregate([{$match: {}}, {$out: to}]) } 0`)
		if got := one(t, s, `db.out2.countDocuments({})`); got != "1" {
			t.Errorf("$out in a loop didn't run: %s documents", got)
		}
		if err := s.SetReadOnly(ctx, true); err != nil {
			t.Fatal(err)
		}
		if _, err := try(s, `for (const to of ["out3"]) { db.outsrc.aggregate([{$out: to}]) } 0`); err == nil {
			t.Error("$out in a read-only session")
		}
	})

	// a failed edit ends the user's transaction on the server: saying that
	// the other documents are still in it would be wrong
	t.Run("FailedEditInTransaction", func(t *testing.T) {
		s := session(t)
		run(t, s, `db.txerr.insertOne({_id: 1})`)
		if err := s.Begin(ctx); err != nil {
			t.Fatal(err)
		}
		ins := func(id int64) db.Change {
			return db.Change{Op: db.OpInsert, Values: []db.ColValue{{Column: "_id", Kind: db.KindInt, Value: id}}}
		}
		_, err := db.Apply(ctx, s, conn, coll(mongoRegressDB, "txerr"), []db.Change{ins(2), ins(1)})
		if err == nil || strings.Contains(err.Error(), "still in your open") || !strings.Contains(err.Error(), "roll it back") {
			t.Errorf("duplicate key: %v", err)
		}
		if _, err := try(s, `db.txerr.countDocuments({})`); err == nil {
			t.Error("the transaction goes on")
		}
		if err := s.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	})

	// cursors left open by scripts are closed with the session (more than
	// 16 MB: the server sends the rest of smaller results at once)
	t.Run("ScriptCursors", func(t *testing.T) {
		watch := session(t)
		name := fmt.Sprintf("cur_left_%d", time.Now().UnixNano()) // cursors outlive a failed run
		run(t, watch, strings.ReplaceAll(`const pad = "x".repeat(20000); for (let b = 0; b < 4; b++) { const many = []; for (let i = 0; i < 500; i++) many.push({i: b * 500 + i, pad}); db.cur_left.insertMany(many) } 0`, "cur_left", name))
		s, err := conn.Session(ctx)
		if err != nil {
			t.Fatal(err)
		}
		run(t, s, strings.ReplaceAll(`for (let i = 0; i < 3; i++) db.cur_left.find().next(); let kept = db.cur_left.find(); kept.next().i`, "cur_left", name))
		if got := one(t, s, `kept.next().i`); got != "1" {
			t.Errorf("cursor kept between statements: %s", got)
		}
		open := `db.getSiblingDB("admin").aggregate([{$currentOp: {idleCursors: true, allUsers: true}}, {$match: {type: "idleCursor", ns: "` + mongoRegressDB + "." + name + `"}}, {$count: "n"}])`
		if rows := run(t, watch, open); len(rows) != 1 {
			t.Fatalf("no open cursor seen: %v", rows)
		}
		s.Close()
		if rows := run(t, watch, open); len(rows) != 0 {
			t.Errorf("%v cursors still open", rows[0])
		}
	})

	t.Run("Results", func(t *testing.T) {
		s := session(t)
		run(t, s, `db.res.insertMany([{_id: 1, s: "b"}, {_id: 2, s: "B"}, {_id: 3, s: "a\nfoo"}, {_id: 4}, {_id: 5, s: null}])`)
		for q, want := range map[string]string{
			`db.res.aggregate([{$match: {}}]).itcount()`:                                              "5",
			`let c = db.res.aggregate([{$match: {}}]); c.itcount()`:                                   "5",
			`db.res.distinct("s", {_id: {$lte: 2}}, {collation: {locale: "en", strength: 1}}).length`: "1",
			`db.res.find().limit(1).limit(3).toArray().length`:                                        "3",
			`db.res.distinct("_id").reverse()[0]`:                                                     "5",
			`db.res.find().sort({_id: -1}).next()._id`:                                                "5",
		} {
			if got := one(t, s, q); got != want {
				t.Errorf("%s: %s, want %s", q, got, want)
			}
		}
		for q, want := range map[string]string{
			"SELECT COUNT(s) n FROM res":                                     "3",
			"SELECT COUNT(*) n FROM res WHERE s LIKE '%foo%'":                "1",
			"SELECT _id AS k FROM res WHERE _id > 1 ORDER BY k DESC LIMIT 1": "5",
			"SELECT DISTINCT s FROM res WHERE s = 'b' ORDER BY s":            "b",
			"SELECT _id, COUNT(*) FROM res GROUP BY _id HAVING _id = 2":      "2",
		} {
			stmt, err := lang.(interface{ TranslateSQL(string) (string, error) }).TranslateSQL(q)
			if err != nil {
				t.Errorf("%s: %v", q, err)
				continue
			}
			if got := one(t, s, stmt); got != want {
				t.Errorf("%s: %s: %s, want %s", q, stmt, got, want)
			}
		}
	})

	// "drop the collection first" must not lose it to a file that can't be
	// read
	t.Run("ImportDrop", func(t *testing.T) {
		s := session(t)
		run(t, s, `db.imp.insertOne({_id: 1})`)
		tools, ok := db.As[db.DocumentTools](conn)
		if !ok {
			t.Fatal("no document tools")
		}
		for format, data := range map[string]string{"json": "not json", "bson": "not bson at all", "csv": "a,b\n1,2,3\n"} {
			if _, err := tools.Import(ctx, coll(mongoRegressDB, "imp"), strings.NewReader(data), db.ImportOptions{Format: format, Drop: true}, nil); err == nil {
				t.Errorf("%s: no error", format)
			}
			if got := one(t, s, `db.imp.countDocuments({_id: 1})`); got != "1" {
				t.Fatalf("%s: the collection was dropped for nothing", format)
			}
		}
		n, err := tools.Import(ctx, coll(mongoRegressDB, "imp"), bytes.NewReader([]byte(`{"_id": 2}`)), db.ImportOptions{Format: "json", Drop: true}, nil)
		if err != nil || n != 1 || one(t, s, `db.imp.countDocuments({})`) != "1" {
			t.Errorf("import after dropping: %d %v", n, err)
		}
	})

	// documents with every awkward value survive the document editor
	t.Run("EditorFidelity", func(t *testing.T) {
		s := session(t)
		run(t, s, `db.fid.insertOne({_id: 1, n: 0, a: [Code("f()", {x: 1}), BSONSymbol("s"), new Date(253402300800000), "\u000b\u{E0067}", NumberLong(9007199254740993)], "x.y": {"$k": 1}})`)
		doc := func() db.DocNode {
			res, err := s.Execute(ctx, `db.fid.find({})`)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Close()
			if _, _, err := res.Fetch(ctx, 1); err != nil {
				t.Fatal(err)
			}
			return res.(db.DocumentResult).Documents()[0].Node()
		}
		before := dl.FormatDocument(doc())
		// the whole array is written back when an item is added
		edited := strings.Replace(before, "a: [", "a: [1, ", 1)
		if edited == before {
			edited = strings.Replace(before, "a: [\n", "a: [\n 1,\n", 1)
		}
		key, vals, err := dl.DocumentChanges(doc(), edited)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Apply(ctx, s, conn, coll(mongoRegressDB, "fid"), []db.Change{{Op: db.OpUpdate, Key: key, Values: vals}}); err != nil {
			t.Fatal(err)
		}
		if got := one(t, s, `db.fid.aggregate([{$project: {_id: 0, t: {$reduce: {input: "$a", initialValue: "", in: {$concat: ["$$value", {$type: "$$this"}, " "]}}}}}])`); got != "int javascriptWithScope symbol date string long " {
			t.Errorf("types after the edit: %s", got)
		}
	})

	// translated conditions leave out null and missing fields as SQL does
	t.Run("TranslatedNegations", func(t *testing.T) {
		s := session(t)
		run(t, s, `db.neg.insertMany([{_id: 1, a: 1}, {_id: 2, a: 7}, {_id: 3, a: null}, {_id: 4}, {_id: 5, a: "x1"}])`)
		tr, ok := lang.(interface{ TranslateSQL(string) (string, error) })
		if !ok {
			t.Fatal("no SQL translation")
		}
		for where, want := range map[string]string{
			"a <> 1":                   "[2 5]",
			"NOT a = 1":                "[2 5]",
			"a NOT IN (1, 7)":          "[5]",
			"NOT a < 5":                "[2]",
			"a NOT LIKE 'x%'":          "[1 2]",
			"a NOT BETWEEN 2 AND 9":    "[1]",
			"NOT a IS NULL":            "[1 2 5]",
			"NOT (a = 1 OR a = 7)":     "[5]",
			"NOT (a <> 1 AND a <> 7)":  "[1 2]",
			"NOT (a = 1 AND _id <> 1)": "[1 2 5]",
		} {
			q, err := tr.TranslateSQL("SELECT _id FROM neg WHERE " + where + " ORDER BY _id")
			if err != nil {
				t.Fatal(err)
			}
			ids := []any{}
			for _, r := range run(t, s, q) {
				ids = append(ids, r[0])
			}
			if got := fmt.Sprint(ids); got != want {
				t.Errorf("%s (%s): %s, want %s", where, q, got, want)
			}
		}
	})
}
