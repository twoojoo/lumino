package mongo

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"github.com/twoojoo/lumino/internal/db"
)

var _ db.ChangeApplier = (*session)(nil)

// keyFilter is the filter identifying the document of a change.
func keyFilter(key []db.ColValue) (bson.D, error) {
	if len(key) == 0 {
		return nil, errors.New("no key: the document can't be identified")
	}
	f := bson.D{}
	for _, cv := range key {
		v, err := toBSON(cv.Value, cv.Kind, nil)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", cv.Column, err)
		}
		f = append(f, bson.E{Key: cv.Column, Value: v})
	}
	return f, nil
}

// resolveKey is keyFilter with the values whose BSON type the grid can't
// tell (the text of a mixed column, binaries) looked up in the
// collection: a "123" must not become the document 123.
func resolveKey(ctx context.Context, coll *mongo.Collection, key []db.ColValue) (bson.D, error) {
	f, err := keyFilter(key)
	if err != nil {
		return nil, err
	}
	for i, cv := range key {
		in := candidates(cv.Value, cv.Kind)
		if len(in) == 0 {
			continue
		}
		cur, err := coll.Find(ctx, bson.D{{Key: cv.Column, Value: bson.D{{Key: "$in", Value: bson.A(in)}}}},
			options.Find().SetProjection(bson.D{{Key: cv.Column, Value: 1}}).SetLimit(100))
		if err != nil {
			return nil, mapError(err)
		}
		var ds []bson.D
		if err := cur.All(ctx, &ds); err != nil {
			return nil, mapError(err)
		}
		found := map[string]any{}
		for _, d := range ds {
			// 123 matches the decimal of the text "123": compare as shown
			if v, ok := lookup(d, cv.Column); ok && reflect.DeepEqual(cell(v), cv.Value) {
				found[shellLit(v)] = v
			}
		}
		if len(found) > 1 {
			return nil, fmt.Errorf("several documents have the %s %v with different types: edit it as a document", cv.Column, cv.Value)
		}
		for _, v := range found {
			f[i].Value = v
		}
		if len(found) == 0 {
			f[i].Value = in[0] // no document: reported by the caller
		}
	}
	return f, nil
}

// ApplyChanges applies grid edits: one insertOne / updateOne ($set) /
// deleteOne per change, in a transaction when the server has them.
// Updated values keep the BSON type of the stored value (an int stays an
// int, a long a long). Updates and deletes must match exactly one
// document.
func (s *session) ApplyChanges(ctx context.Context, ref db.ObjectRef, changes []db.Change) ([]db.ApplyResult, error) {
	s.closeCursor()
	if s.readOnly {
		return nil, errors.New("read-only session: changes are refused")
	}
	dbName := ref.Schema
	if dbName == "" {
		dbName = s.database
	}
	// the documents are re-read from the primary before they change
	coll := s.c.cl.Database(dbName).Collection(ref.Name, options.Collection().SetReadPreference(readpref.Primary()))
	own := false
	if s.c.caps.Transactions && !s.TxActive() {
		if err := s.Begin(ctx); err != nil {
			return nil, err
		}
		own = true
	}
	inTx := s.TxActive()
	s.mu.Lock()
	ms := s.ms
	s.mu.Unlock()
	octx := ctx
	if ms != nil {
		octx = mongo.NewSessionContext(ctx, ms)
	}
	var out []db.ApplyResult
	fail := func(err error) ([]db.ApplyResult, error) {
		switch {
		case own:
			_ = s.Rollback(ctx)
		case inTx && errors.As(err, new(mongo.ServerError)):
			err = fmt.Errorf("%w (the server ended your open transaction: roll it back)", err)
		case inTx:
			err = fmt.Errorf("%w (earlier documents of this batch are still in your open transaction)", err)
		default:
			return out, err // no transactions: the earlier changes stay applied
		}
		return nil, err
	}
	lang := s.c.lang
	for i, ch := range changes {
		text := lang.RenderChange(ref, ch)
		var n int64
		switch ch.Op {
		case db.OpInsert:
			// an empty cell is a missing field; dotted columns are paths
			doc, err := insertDoc(ch.Values, noLike)
			if err != nil {
				return fail(fmt.Errorf("insert row %d, %w", i+1, err))
			}
			if _, has := field(doc, "_id"); !has {
				doc = append(bson.D{{Key: "_id", Value: bson.NewObjectID()}}, doc...)
			}
			if _, err := coll.InsertOne(octx, doc); err != nil {
				return fail(fmt.Errorf("insert row %d: %w", i+1, mapError(err)))
			}
			n = 1
		case db.OpUpdate:
			f, err := resolveKey(octx, coll, ch.Key)
			if err != nil {
				return fail(err)
			}
			// the stored values give the BSON types to keep
			// (quoted names can't be projected: the whole document is read)
			proj := bson.D{}
			for _, cv := range ch.Values {
				if !db.PlainFieldPath(cv.Column) {
					proj = nil
					break
				}
				proj = append(proj, bson.E{Key: cv.Column, Value: 1})
			}
			fo := options.FindOne()
			if proj != nil {
				fo.SetProjection(proj)
			}
			var cur bson.D
			err = coll.FindOne(octx, f, fo).Decode(&cur)
			if errors.Is(err, mongo.ErrNoDocuments) {
				return fail(fmt.Errorf("update row %d: no document matched (it was changed or deleted by someone else); nothing was saved", i+1))
			}
			if err != nil {
				return fail(fmt.Errorf("update row %d: %w", i+1, mapError(err)))
			}
			upd, err := updateDoc(ch.Values, func(path string) any {
				v, _ := lookup(cur, path)
				return v
			})
			if err != nil {
				return fail(fmt.Errorf("update row %d, %w", i+1, err))
			}
			if len(ch.Values) == 0 {
				continue
			}
			r, err := coll.UpdateOne(octx, f, upd)
			if err != nil {
				return fail(fmt.Errorf("update row %d: %w", i+1, mapError(err)))
			}
			if r.MatchedCount != 1 {
				return fail(fmt.Errorf("update row %d: %d documents matched the key; nothing was saved", i+1, r.MatchedCount))
			}
			n = r.ModifiedCount
		case db.OpDelete:
			f, err := resolveKey(octx, coll, ch.Key)
			if err != nil {
				return fail(err)
			}
			r, err := coll.DeleteOne(octx, f)
			if err != nil {
				return fail(fmt.Errorf("delete row %d: %w", i+1, mapError(err)))
			}
			if r.DeletedCount != 1 {
				return fail(fmt.Errorf("delete row %d: no document matched (it was changed or deleted by someone else); nothing was saved", i+1))
			}
			n = 1
		}
		out = append(out, db.ApplyResult{Change: i, Affected: n, SQL: text})
	}
	if own {
		if err := s.Commit(ctx); err != nil {
			return nil, err
		}
	}
	return out, nil
}
