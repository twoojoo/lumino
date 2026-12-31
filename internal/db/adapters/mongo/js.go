package mongo

// Dynamic statements: a JavaScript runtime (goja) with the mongosh API —
// db, collections, cursors, ObjectId()/ISODate()… helpers, print — kept
// per session, so variables survive between statements like in mongosh.
// Every database operation a script performs is built as a statement,
// classified with its actual arguments and checked before it runs: a
// read-only session refuses writes, the session Guard (set by the console
// on protected connections) confirms them.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	jsparser "github.com/dop251/goja/parser"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/twoojoo/lumino/internal/db"
)

// jsShell is the runtime of a session.
type jsShell struct {
	s     *session
	r     *goja.Runtime
	ctx   context.Context
	out   []string
	depth int // of the value being converted
	// server cursors opened by scripts and not read to the end
	open map[*mongo.Cursor]struct{}
}

// Limits of scripts: the stack of a goroutine can't be exhausted (the
// whole application would end), an array bigger than a document is a
// mistake.
const (
	maxCallDepth  = 5000
	maxValueDepth = 200 // MongoDB stores 100 levels
	maxArray      = 16 << 20
)

// cursorSym is the hidden property of cursor objects: their *jsCursor.
var cursorSym = goja.NewSymbol("cursor")

// cursorOf returns the cursor of a script object (nil for the others).
func cursorOf(v goja.Value) *jsCursor {
	o, ok := v.(*goja.Object)
	if !ok || o.ClassName() != "Object" {
		return nil
	}
	v = o.GetSymbol(cursorSym)
	if v == nil {
		return nil
	}
	c, _ := v.Export().(*jsCursor)
	return c
}

// closeCursors closes the cursors scripts left open.
func (j *jsShell) closeCursors() {
	for c := range j.open {
		c.Close(context.Background())
	}
	clear(j.open)
}

// track keeps the list of open cursors after a read of res.
func (j *jsShell) track(res *result, before *mongo.Cursor) {
	if before != nil && res.cur == nil {
		delete(j.open, before)
	} else if res.cur != nil {
		j.open[res.cur] = struct{}{}
	}
}

// jsCursor is a find / aggregate not run yet (modifiers are chained) or
// being iterated.
type jsCursor struct {
	st  *statement
	res *result
}

// jsBSON wraps BSON values with no JavaScript equivalent (ObjectId,
// Decimal128, Long, binary…): methods are visible to scripts in camel case.
type jsBSON struct{ V any }

func (b *jsBSON) ToString() string {
	switch x := b.V.(type) {
	case bson.ObjectID:
		return x.Hex()
	case bson.Decimal128:
		return x.String()
	case int64:
		return strconv.FormatInt(x, 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bson.Binary:
		if x.Subtype == 4 && len(x.Data) == 16 {
			return uuidString(x.Data)
		}
	}
	return shellLit(b.V)
}

func (b *jsBSON) ToHexString() string { return b.ToString() }
func (b *jsBSON) Inspect() string     { return shellLit(b.V) }
func (b *jsBSON) ToJSON() any         { return nested(b.V) }

// ValueOf makes Int32, Long and Double usable in arithmetic.
func (b *jsBSON) ValueOf() any {
	switch x := b.V.(type) {
	case int64:
		return float64(x)
	case int32:
		return float64(x)
	case float64:
		return x
	case bson.Decimal128:
		f, _ := strconv.ParseFloat(x.String(), 64)
		return f
	}
	return b.ToString()
}

func (b *jsBSON) ToNumber() float64 {
	f, _ := b.ValueOf().(float64)
	return f
}

// Equals compares with another value (ObjectId.equals()).
func (b *jsBSON) Equals(o goja.Value) bool {
	if o == nil {
		return false
	}
	if x, ok := o.Export().(*jsBSON); ok {
		return shellLit(x.V) == shellLit(b.V)
	}
	return o.String() == b.ToString()
}

// GetTimestamp is the creation time of an ObjectId.
func (b *jsBSON) GetTimestamp() time.Time {
	if id, ok := b.V.(bson.ObjectID); ok {
		return id.Timestamp()
	}
	return time.Time{}
}

// shell returns the runtime of the session.
func (s *session) shell() *jsShell {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.js == nil {
		s.js = newJSShell(s)
	}
	return s.js
}

func (j *jsShell) interrupt() { j.r.Interrupt(context.Canceled) }

func newJSShell(s *session) *jsShell {
	j := &jsShell{s: s, r: goja.New(), open: map[*mongo.Cursor]struct{}{}}
	r := j.r
	r.SetMaxCallStackSize(maxCallDepth)
	r.SetFieldNameMapper(goja.UncapFieldNameMapper())
	must := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	must(r.Set("db", j.dbObject("")))
	printer := func(call goja.FunctionCall) goja.Value {
		parts := make([]string, len(call.Arguments))
		for i, a := range call.Arguments {
			parts[i] = j.display(a)
		}
		j.out = append(j.out, strings.Join(parts, " "))
		return goja.Undefined()
	}
	must(r.Set("print", printer))
	must(r.Set("printjson", printer))
	console := r.NewObject()
	must(console.Set("log", printer))
	must(r.Set("console", console))
	must(r.Set("sleep", func(ms int64) {
		select {
		case <-time.After(time.Duration(ms) * time.Millisecond):
		case <-j.ctx.Done():
		}
	}))
	for _, name := range []string{"ObjectId", "ObjectID", "ISODate", "NumberLong", "Long", "NumberInt", "Int32", "Double",
		"NumberDecimal", "Decimal128", "UUID", "BinData", "HexData", "Timestamp", "MinKey", "MaxKey", "Code", "BSONSymbol", "DBPointer"} {
		name := name
		must(r.Set(name, func(call goja.ConstructorCall) *goja.Object {
			return j.helper(name, call.Arguments).ToObject(r)
		}))
	}
	return j
}

// helper runs a value helper with JavaScript arguments.
func (j *jsShell) helper(name string, args []goja.Value) goja.Value {
	a := make([]any, len(args))
	for i, v := range args {
		a[i] = j.mustBSON(v)
	}
	v, err := helperValue(name, true, a)
	if err != nil {
		panic(j.r.NewGoError(err))
	}
	if name == "ISODate" {
		return j.toJS(v)
	}
	return j.r.ToValue(&jsBSON{V: v})
}

// run executes a script; the value of its last expression is the result.
func (j *jsShell) run(ctx context.Context, src string) (*result, error) {
	j.ctx, j.out = ctx, nil
	j.r.ClearInterrupt()
	stop := context.AfterFunc(ctx, j.interrupt)
	defer stop()
	v, err := j.r.RunString(j.redeclarable(src))
	if err != nil {
		return nil, j.scriptError(ctx, err)
	}
	// reading the value may run code of the script (getters): in the
	// runtime, which turns what it throws into an error
	var res *result
	read, _ := goja.AssertFunction(j.r.ToValue(func(goja.FunctionCall) goja.Value {
		res, err = j.toResult(ctx, v)
		return goja.Undefined()
	}))
	if _, jerr := read(goja.Undefined()); jerr != nil {
		err = jerr
	}
	if err != nil {
		return nil, j.scriptError(ctx, err)
	}
	res.msgs = append(append([]string{}, j.out...), res.msgs...)
	return res, nil
}

// redeclarable makes the variables of a script declarable again, like in
// mongosh (a script is run many times in a console): its top-level let and
// const become var, same length to keep the positions of errors.
func (j *jsShell) redeclarable(src string) string {
	prog, err := jsparser.ParseFile(nil, "", src, 0)
	if err != nil {
		return src // reported by the runtime
	}
	out := []byte(src)
	for _, st := range prog.Body {
		d, ok := st.(*ast.LexicalDeclaration)
		if !ok {
			continue
		}
		at := int(d.Idx) - 1
		for _, kw := range []string{"let", "const"} {
			if at >= 0 && strings.HasPrefix(src[at:], kw) {
				copy(out[at:], "var  "[:len(kw)])
			}
		}
		for _, b := range d.List {
			// "let x" starts undefined, whatever the last run left
			if id, ok := b.Target.(*ast.Identifier); ok && b.Initializer == nil {
				if v := j.r.Get(id.Name.String()); v != nil {
					_ = j.r.Set(id.Name.String(), goja.Undefined())
				}
			}
		}
	}
	return string(out)
}

// positions in runtime errors (stack) and in syntax errors (message)
// jsNoise is the part of messages repeated by the line/column fields
var jsNoise = regexp.MustCompile(`\(anonymous\): |Line \d+:\d+ `)

var jsPos = regexp.MustCompile(`<eval>:(\d+):(\d+)|Line (\d+):(\d+)`)

// scriptError maps runtime and syntax errors to *db.Error (line, column).
func (j *jsShell) scriptError(ctx context.Context, err error) error {
	var ie *goja.InterruptedError
	if errors.As(err, &ie) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("interrupted")
	}
	var so *goja.StackOverflowError
	if errors.As(err, &so) {
		return &db.Error{Msg: "RangeError: too much recursion", Err: err}
	}
	var ex *goja.Exception
	if errors.As(err, &ex) {
		// errors thrown by the Go side keep their *db.Error
		if ge, ok := ex.Value().Export().(error); ok {
			var de *db.Error
			if errors.As(ge, &de) {
				return de
			}
			if errors.Is(ge, context.Canceled) && ctx.Err() != nil {
				return ctx.Err()
			}
		}
		msg := jsNoise.ReplaceAllString(ex.Value().String(), "")
		msg = strings.Replace(msg, "SyntaxError: SyntaxError: ", "SyntaxError: ", 1)
		e := &db.Error{Msg: msg, Err: err}
		if m := jsPos.FindStringSubmatch(ex.String()); m != nil {
			l, c := m[1], m[2]
			if l == "" {
				l, c = m[3], m[4]
			}
			e.Line, _ = strconv.Atoi(l)
			e.Column, _ = strconv.Atoi(c)
		}
		return e
	}
	var se *goja.CompilerSyntaxError
	if errors.As(err, &se) {
		e := &db.Error{Msg: "SyntaxError: " + jsNoise.ReplaceAllString(se.Message, ""), Err: err}
		e.Line, e.Column = se.File.Position(se.Offset).Line, se.File.Position(se.Offset).Column
		return e
	}
	return err
}

// display renders a value for print().
func (j *jsShell) display(v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if s, ok := v.Export().(string); ok {
		return s
	}
	if o, ok := v.(*goja.Object); ok {
		if cursorOf(o) != nil {
			return "[cursor]"
		}
		if _, isFn := goja.AssertFunction(v); isFn {
			return "[function]"
		}
	}
	b, err := j.toBSON(v)
	if err != nil {
		return v.String()
	}
	return shellLit(b)
}

// ---- conversions ----

func (j *jsShell) mustBSON(v goja.Value) any {
	b, err := j.toBSON(v)
	if err != nil {
		panic(j.r.NewGoError(err))
	}
	return b
}

// toBSON converts a script value: objects keep their key order, integers
// are Int32 (Int64 beyond), Date is a BSON date.
func (j *jsShell) toBSON(v goja.Value) (any, error) {
	if j.depth >= maxValueDepth {
		return nil, errors.New("the value is nested too deeply (does it contain itself?)")
	}
	j.depth++
	defer func() { j.depth-- }()
	if v == nil || goja.IsUndefined(v) {
		return bson.Undefined{}, nil
	}
	if goja.IsNull(v) {
		return nil, nil
	}
	o, isObj := v.(*goja.Object)
	if !isObj {
		switch x := v.Export().(type) {
		case int64:
			return intValue(x), nil
		case float64:
			if x == math.Trunc(x) && math.Abs(x) < 1<<53 && !math.IsInf(x, 0) {
				return intValue(int64(x)), nil
			}
			return x, nil
		case string, bool:
			return x, nil
		case *big.Int:
			if !x.IsInt64() {
				return nil, fmt.Errorf("%s doesn't fit a 64-bit integer", x)
			}
			return x.Int64(), nil
		}
		return v.String(), nil
	}
	if cursorOf(o) != nil {
		return nil, errors.New("a cursor is not a value: call toArray()")
	}
	switch o.ClassName() {
	case "Array":
		return j.arrayToBSON(o, nil)
	case "Object":
		if o.ExportType() == plainObject { // exporting it would copy its whole tree
			return j.objectToBSON(o)
		}
	}
	switch x := o.Export().(type) {
	case *jsBSON:
		return x.V, nil
	case *docDyn:
		return x.toBSON()
	case time.Time:
		return bson.NewDateTimeFromTime(x), nil
	}
	switch o.ClassName() {
	case "Date":
		return nil, errors.New("invalid date")
	case "RegExp":
		return bson.Regex{Pattern: o.Get("source").String(), Options: o.Get("flags").String()}, nil
	case "Function":
		return nil, errors.New("a function is not a value")
	}
	return j.objectToBSON(o)
}

// plainObject is the export type of objects made by scripts.
var plainObject = reflect.TypeFor[map[string]any]()

func (j *jsShell) objectToBSON(o *goja.Object) (any, error) {
	d := bson.D{}
	for _, k := range o.Keys() {
		e, err := j.toBSON(o.Get(k))
		if err != nil {
			return nil, err
		}
		if _, u := e.(bson.Undefined); u {
			// null, like in mongosh: a filter must not lose a condition
			// because its variable isn't set
			e = nil
		}
		d = append(d, bson.E{Key: k, Value: e})
	}
	return d, nil
}

// arrayToBSON converts an array; raw, when not nil, is the stored array it
// was made from, whose unchanged values keep their types.
func (j *jsShell) arrayToBSON(o *goja.Object, raw bson.A) (any, error) {
	n := o.Get("length").ToInteger()
	if n > maxArray {
		return nil, fmt.Errorf("an array of %d values is too big for a document", n)
	}
	a := make(bson.A, n)
	for i := range a {
		v := o.Get(strconv.Itoa(i))
		var e any
		var err error
		if i < len(raw) {
			e, err = j.keepType(v, raw[i])
		} else {
			e, err = j.toBSON(v)
		}
		if err != nil {
			return nil, err
		}
		if _, u := e.(bson.Undefined); u {
			e = nil
		}
		a[i] = e
	}
	return a, nil
}

// keepType converts a value read from a document, with the BSON type of
// the stored one when it is still the same (NumberLong(5) stays a long,
// also in arrays).
func (j *jsShell) keepType(v goja.Value, raw any) (any, error) {
	o, isObj := v.(*goja.Object)
	if !isObj {
		if v != nil && v.SameAs(j.toJS(raw)) {
			return raw, nil
		}
		return j.toBSON(v)
	}
	if arr, ok := raw.(bson.A); ok && o.ClassName() == "Array" {
		if j.depth >= maxValueDepth {
			return j.toBSON(v) // the error
		}
		j.depth++
		defer func() { j.depth-- }()
		return j.arrayToBSON(o, arr)
	}
	return j.toBSON(v)
}

// toJS converts a BSON value for scripts.
func (j *jsShell) toJS(v any) goja.Value {
	r := j.r
	switch x := v.(type) {
	case nil:
		return goja.Null()
	case bson.Undefined:
		return goja.Undefined()
	case bson.D:
		return r.NewDynamicObject(&docDyn{j: j, d: x})
	case bson.A:
		items := make([]any, len(x))
		for i, e := range x {
			items[i] = j.toJS(e)
		}
		return r.NewArray(items...)
	case int32:
		return r.ToValue(int64(x))
	case int64:
		if x > -(1<<53) && x < 1<<53 {
			return r.ToValue(x)
		}
		return r.ToValue(&jsBSON{V: x})
	case float64, string, bool:
		return r.ToValue(x)
	case bson.DateTime:
		d, err := r.New(r.Get("Date"), r.ToValue(int64(x)))
		if err != nil {
			panic(err)
		}
		return d
	case bson.Regex:
		re, err := r.New(r.Get("RegExp"), r.ToValue(x.Pattern), r.ToValue(x.Options))
		if err == nil {
			return re
		}
	}
	return r.ToValue(&jsBSON{V: v})
}

// optionsArg is the position of the options of the methods: an undefined
// option is an absent one (in filters and documents it is null).
var optionsArg = map[string]int{"find": 2, "findOne": 2, "distinct": 2, "updateOne": 2, "updateMany": 2, "update": 2, "replaceOne": 2,
	"findOneAndUpdate": 2, "findOneAndReplace": 2, "findOneAndDelete": 1, "aggregate": 1, "countDocuments": 1, "count": 1,
	"insertOne": 1, "insertMany": 1, "insert": 1, "deleteOne": 1, "deleteMany": 1, "remove": 1, "bulkWrite": 1, "createIndex": 1,
	"createIndexes": 1, "createCollection": 1, "createView": 3}

// args converts the arguments of a method call.
func (j *jsShell) args(method string, call goja.FunctionCall) []any {
	vals := call.Arguments
	// trailing undefined arguments are absent ones
	for len(vals) > 0 && goja.IsUndefined(vals[len(vals)-1]) {
		vals = vals[:len(vals)-1]
	}
	a := make([]any, len(vals))
	for i, v := range vals {
		b := j.mustBSON(v)
		if _, u := b.(bson.Undefined); u {
			b = nil
		}
		if at, ok := optionsArg[method]; ok && i == at {
			if d, ok := b.(bson.D); ok {
				o := v.(*goja.Object)
				b = slices.DeleteFunc(slices.Clone(d), func(e bson.E) bool { return goja.IsUndefined(o.Get(e.Key)) })
			}
		}
		a[i] = b
	}
	return a
}

// ---- operations ----

// gate classifies an operation with its actual arguments: a read-only
// session refuses writes, the session guard decides on the others.
func (j *jsShell) gate(st *statement) error {
	s := j.s
	k := classify(st)
	if !k.Modifies() {
		return nil
	}
	if s.readOnly {
		return fmt.Errorf("read-only session: %s refused (%s)", st.String(), k)
	}
	s.mu.Lock()
	g := s.guard
	s.mu.Unlock()
	if g != nil {
		return g(j.ctx, k, st.String())
	}
	return nil
}

// op checks an operation, then runs it.
func (j *jsShell) op(st *statement) *result {
	s := j.s
	if err := j.gate(st); err != nil {
		panic(j.r.NewGoError(err))
	}
	res, err := s.run(j.ctx, st)
	if err != nil {
		panic(j.r.NewGoError(mapError(err)))
	}
	return res
}

// docs reads every document of a result.
func (j *jsShell) docs(res *result) []bson.D {
	var out []bson.D
	for {
		d, ok, err := res.next(j.ctx)
		if err != nil {
			panic(j.r.NewGoError(mapError(err)))
		}
		if !ok {
			return out
		}
		out = append(out, d)
	}
}

// methods of db (the others are collections).
var jsDBMethods = map[string]bool{
	"getCollectionNames": true, "getCollectionInfos": true, "runCommand": true, "adminCommand": true,
	"createCollection": true, "createView": true, "dropDatabase": true, "stats": true, "serverStatus": true,
	"hello": true, "isMaster": true, "hostInfo": true, "version": true, "currentOp": true, "killOp": true, "aggregate": true,
}

// dbDyn is the db object: methods, getCollection/getSiblingDB, and any
// other property is a collection.
type dbDyn struct {
	j    *jsShell
	name string
}

func (d *dbDyn) Get(key string) goja.Value {
	j := d.j
	switch key {
	case "getName":
		return j.r.ToValue(func() string { return j.s.dbName(d.name) })
	case "getCollection":
		return j.r.ToValue(func(name string) goja.Value { return j.collObject(d.name, name) })
	case "getSiblingDB", "getDB":
		return j.r.ToValue(func(name string) goja.Value { return j.dbObject(name) })
	case "toString":
		return j.r.ToValue(func() string { return j.s.dbName(d.name) })
	}
	if jsDBMethods[key] {
		return j.r.ToValue(func(fc goja.FunctionCall) goja.Value {
			st := &statement{kind: "db", dbName: d.name, calls: []call{{name: key, args: j.args(key, fc)}}}
			return j.value(key, j.op(st))
		})
	}
	return j.collObject(d.name, key)
}

func (d *dbDyn) Set(string, goja.Value) bool { return false }
func (d *dbDyn) Has(string) bool             { return true }
func (d *dbDyn) Delete(string) bool          { return false }
func (d *dbDyn) Keys() []string              { return nil }

func (j *jsShell) dbObject(name string) *goja.Object {
	return j.r.NewDynamicObject(&dbDyn{j: j, name: name})
}

// collDyn is a collection: methods, or a sub-collection (db.a.b).
type collDyn struct {
	j      *jsShell
	db, nm string
}

// jsCollMethods are the collection methods (cursor ones apart).
var jsCollMethods = map[string]bool{
	"findOne": true, "countDocuments": true, "estimatedDocumentCount": true, "count": true, "distinct": true,
	"insertOne": true, "insertMany": true, "insert": true, "updateOne": true, "updateMany": true, "update": true,
	"replaceOne": true, "deleteOne": true, "deleteMany": true, "remove": true, "findOneAndUpdate": true,
	"findOneAndReplace": true, "findOneAndDelete": true, "findAndModify": true, "bulkWrite": true,
	"createIndex": true, "createIndexes": true, "ensureIndex": true, "dropIndex": true, "dropIndexes": true,
	"getIndexes": true, "indexes": true, "drop": true, "renameCollection": true, "stats": true, "validate": true,
}

func (c *collDyn) Get(key string) goja.Value {
	j := c.j
	switch {
	case key == "find" || key == "aggregate":
		return j.r.ToValue(func(fc goja.FunctionCall) goja.Value {
			a := j.args(key, fc)
			if key == "aggregate" && len(a) > 0 {
				if _, isArr := a[0].(bson.A); !isArr {
					a = []any{bson.A(a)} // stages as arguments
				}
			}
			st := &statement{kind: "coll", dbName: c.db, coll: c.nm, calls: []call{{name: key, args: a}}}
			return j.cursorObject(&jsCursor{st: st})
		})
	case key == "getName":
		return j.r.ToValue(func() string { return c.nm })
	case key == "getFullName" || key == "toString":
		return j.r.ToValue(func() string { return j.s.dbName(c.db) + "." + c.nm })
	case jsCollMethods[key]:
		return j.r.ToValue(func(fc goja.FunctionCall) goja.Value {
			st := &statement{kind: "coll", dbName: c.db, coll: c.nm, calls: []call{{name: key, args: j.args(key, fc)}}}
			return j.value(key, j.op(st))
		})
	}
	return j.collObject(c.db, c.nm+"."+key)
}

func (c *collDyn) Set(string, goja.Value) bool { return false }
func (c *collDyn) Has(string) bool             { return true }
func (c *collDyn) Delete(string) bool          { return false }
func (c *collDyn) Keys() []string              { return nil }

func (j *jsShell) collObject(dbName, name string) *goja.Object {
	return j.r.NewDynamicObject(&collDyn{j: j, db: dbName, nm: name})
}

// value converts the result of an operation for scripts.
func (j *jsShell) value(method string, res *result) goja.Value {
	defer res.Close()
	if res.info != nil {
		return j.toJS(res.info)
	}
	if res.noRows {
		return goja.Undefined()
	}
	docs := j.docs(res)
	first := func() any {
		if len(docs) == 0 {
			return nil
		}
		return docs[0]
	}
	switch method {
	case "findOne", "findOneAndUpdate", "findOneAndReplace", "findOneAndDelete", "findAndModify",
		"runCommand", "adminCommand", "stats", "serverStatus", "hello", "isMaster", "hostInfo", "validate":
		return j.toJS(first())
	case "countDocuments", "estimatedDocumentCount", "count":
		if d, ok := first().(bson.D); ok {
			return j.toJS(fieldOr(d, "count"))
		}
		return j.r.ToValue(0)
	case "version":
		if d, ok := first().(bson.D); ok {
			return j.toJS(fieldOr(d, "version"))
		}
	case "distinct":
		a := bson.A{}
		for _, d := range docs {
			if len(d) > 0 {
				a = append(a, d[0].Value)
			}
		}
		return j.toJS(a)
	case "getCollectionNames":
		a := bson.A{}
		for _, d := range docs {
			a = append(a, fieldOr(d, "name"))
		}
		return j.toJS(a)
	}
	a := make(bson.A, len(docs))
	for i, d := range docs {
		a[i] = d
	}
	return j.toJS(a)
}

// cursorObject is the script object of a cursor.
func (j *jsShell) cursorObject(c *jsCursor) goja.Value {
	r := j.r
	o := r.NewObject()
	_ = o.DefineDataPropertySymbol(cursorSym, r.ToValue(c), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	chain := func(name string) func(goja.FunctionCall) goja.Value {
		return func(fc goja.FunctionCall) goja.Value {
			if c.res != nil {
				panic(r.NewTypeError("the cursor is already being read"))
			}
			c.st.calls = append(c.st.calls, call{name: name, args: j.args(name, fc)})
			return o
		}
	}
	for _, m := range []string{"sort", "limit", "skip", "projection", "project", "hint", "collation", "comment", "min", "max",
		"batchSize", "maxTimeMS", "allowDiskUse", "readConcern", "let"} {
		_ = o.Set(m, chain(m))
	}
	_ = o.Set("pretty", func() goja.Value { return o })
	open := func() *result {
		if c.res == nil {
			c.res = j.op(c.st)
			j.track(c.res, nil)
		}
		return c.res
	}
	// read moves the cursor
	read := func() (bson.D, bool, error) {
		res := open()
		before := res.cur
		defer j.track(res, before)
		return res.next(j.ctx)
	}
	if c.st.method() == "aggregate" && classify(c.st).Modifies() {
		open() // $out and $merge run at once, like in mongosh
	}
	next := func() goja.Value {
		d, ok, err := read()
		if err != nil {
			panic(r.NewGoError(mapError(err)))
		}
		if !ok {
			return goja.Null()
		}
		return j.toJS(d)
	}
	_ = o.Set("next", next)
	_ = o.Set("tryNext", next)
	_ = o.Set("hasNext", func() bool {
		res := open()
		before := res.cur
		ok, err := res.hasNext(j.ctx)
		j.track(res, before)
		if err != nil {
			panic(r.NewGoError(mapError(err)))
		}
		return ok
	})
	_ = o.Set("toArray", func() goja.Value {
		res := open()
		before := res.cur
		docs := j.docs(res)
		j.track(res, before)
		items := make([]any, len(docs))
		for i, d := range docs {
			items[i] = j.toJS(d)
		}
		return r.NewArray(items...)
	})
	each := func(fn goja.Value, collect bool) goja.Value {
		f, ok := goja.AssertFunction(fn)
		if !ok {
			panic(r.NewTypeError("a function is needed"))
		}
		open()
		var out []any
		for {
			d, ok, err := read()
			if err != nil {
				panic(r.NewGoError(mapError(err)))
			}
			if !ok {
				break
			}
			v, err := f(goja.Undefined(), j.toJS(d))
			if err != nil {
				panic(err)
			}
			if collect {
				out = append(out, v)
			} else if v != nil && v.Export() == false {
				break // forEach stops when the callback returns false
			}
		}
		if collect {
			return r.NewArray(out...)
		}
		return goja.Undefined()
	}
	_ = o.Set("forEach", func(fn goja.Value) goja.Value { return each(fn, false) })
	_ = o.Set("map", func(fn goja.Value) goja.Value { return each(fn, true) })
	count := func() int64 {
		st := *c.st
		how := "count"
		if st.method() == "aggregate" {
			how = "itcount"
			if c.res != nil {
				// already run (a second $out would write again)
				n := int64(0)
				for {
					if _, ok, err := read(); err != nil {
						panic(r.NewGoError(mapError(err)))
					} else if !ok {
						return n
					}
					n++
				}
			}
		}
		st.calls = append(append([]call{}, c.st.calls...), call{name: how})
		res := j.op(&st)
		defer res.Close()
		if d := j.docs(res); len(d) > 0 {
			n, _ := argInt(fieldOr(d[0], "count"))
			return n
		}
		return 0
	}
	_ = o.Set("count", count)
	_ = o.Set("itcount", count)
	_ = o.Set("size", count)
	_ = o.Set("explain", func(fc goja.FunctionCall) goja.Value {
		st := *c.st
		st.calls = append(append([]call{}, c.st.calls...), call{name: "explain", args: j.args("explain", fc)})
		res := j.op(&st)
		defer res.Close()
		d := j.docs(res)
		if len(d) == 0 {
			return goja.Null()
		}
		return j.toJS(d[0])
	})
	_ = o.Set("close", func() {
		if c.res != nil {
			before := c.res.cur
			c.res.Close()
			j.track(c.res, before)
		}
	})
	return o
}

// toResult turns the value of a script into a console result: a cursor
// streams its documents, documents and arrays are rows, other values one
// "value" row; undefined shows the printed output only.
func (j *jsShell) toResult(ctx context.Context, v goja.Value) (*result, error) {
	if v == nil || goja.IsUndefined(v) {
		return written(-1), nil
	}
	if o, ok := v.(*goja.Object); ok {
		if c := cursorOf(o); c != nil {
			if c.res != nil {
				// partly read: the remaining documents (the cursor is
				// closed with the result)
				if c.res.cur != nil {
					delete(j.open, c.res.cur)
				}
				return cursorRest(ctx, c.res)
			}
			if err := j.gate(c.st); err != nil {
				return nil, err
			}
			return j.s.run(ctx, c.st)
		}
		if _, isFn := goja.AssertFunction(v); isFn {
			return written(-1, "[function]"), nil
		}
	}
	b, err := j.toBSON(v)
	if err != nil {
		return nil, err
	}
	switch x := b.(type) {
	case bson.D:
		return docs([]bson.D{x}), nil
	case bson.A:
		var ds []bson.D
		for _, e := range x {
			d, isDoc := e.(bson.D)
			if !isDoc {
				d = bson.D{{Key: "value", Value: e}}
			}
			ds = append(ds, d)
		}
		return docs(ds), nil
	}
	return docs([]bson.D{{{Key: "value", Value: b}}}), nil
}

// cursorRest is a result over the documents left in a partly read one.
func cursorRest(ctx context.Context, res *result) (*result, error) {
	var ds []bson.D
	for len(ds) < prefetch {
		d, ok, err := res.next(ctx)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		ds = append(ds, d)
	}
	out := docs(ds)
	out.cur, res.cur = res.cur, nil
	return out, nil
}

// ---- documents ----

// docDyn is a document seen by a script: its fields are converted when
// read (forEach and map over large cursors don't build every value) and a
// document left as it came goes back to BSON unchanged, types included.
type docDyn struct {
	j    *jsShell
	d    bson.D
	vals map[string]goja.Value // fields read or assigned
	keys []string              // the keys once a field is added or deleted
}

func (p *docDyn) field(key string) (any, bool) {
	for _, e := range p.d {
		if e.Key == key {
			return e.Value, true
		}
	}
	return nil, false
}

func (p *docDyn) Get(key string) goja.Value {
	if v, ok := p.vals[key]; ok {
		return v
	}
	if p.keys != nil && !slices.Contains(p.keys, key) {
		return nil
	}
	raw, ok := p.field(key)
	if !ok {
		return nil
	}
	v := p.j.toJS(raw)
	if p.vals == nil {
		p.vals = map[string]goja.Value{}
	}
	p.vals[key] = v
	return v
}

func (p *docDyn) Keys() []string {
	if p.keys != nil {
		return slices.Clone(p.keys)
	}
	out := make([]string, 0, len(p.d))
	for _, e := range p.d {
		if !slices.Contains(out, e.Key) {
			out = append(out, e.Key)
		}
	}
	return out
}

func (p *docDyn) Has(key string) bool { return slices.Contains(p.Keys(), key) }

func (p *docDyn) Set(key string, v goja.Value) bool {
	if p.keys == nil {
		p.keys = p.Keys()
	}
	if !slices.Contains(p.keys, key) {
		p.keys = append(p.keys, key)
	}
	if p.vals == nil {
		p.vals = map[string]goja.Value{}
	}
	p.vals[key] = v
	return true
}

func (p *docDyn) Delete(key string) bool {
	p.keys = slices.DeleteFunc(p.Keys(), func(k string) bool { return k == key })
	delete(p.vals, key)
	return true
}

// toBSON returns the document with the fields the script read (they may
// have been changed in place) or assigned converted back.
func (p *docDyn) toBSON() (any, error) {
	if p.vals == nil && p.keys == nil {
		return p.d, nil
	}
	d := bson.D{}
	for _, k := range p.Keys() {
		raw, had := p.field(k)
		if v, ok := p.vals[k]; ok {
			var b any
			var err error
			if had {
				b, err = p.j.keepType(v, raw)
			} else {
				b, err = p.j.toBSON(v)
			}
			if err != nil {
				return nil, err
			}
			if _, u := b.(bson.Undefined); u && !had {
				b = nil
			}
			d = append(d, bson.E{Key: k, Value: b})
			continue
		}
		d = append(d, bson.E{Key: k, Value: raw})
	}
	return d, nil
}
