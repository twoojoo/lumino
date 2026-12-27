package nats

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"strconv"
	"strings"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nuid"

	"github.com/twoojoo/lumino/internal/db"
)

// Object stores (db.BlobStore). A store is a stream OBJ_<store>: the
// content of an object in chunks on $O.<store>.C.<id>, and what is known of
// it on $O.<store>.M.<name in base64>.

var _ db.BlobStore = (*conn)(nil)

const objStream = "OBJ_"

type objectMeta struct {
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	Headers     map[string][]string `json:"headers,omitempty"`
	Metadata    map[string]string   `json:"metadata,omitempty"`
	Options     *objectOptions      `json:"options,omitempty"`
	Bucket      string              `json:"bucket"`
	ID          string              `json:"nuid"`
	Size        uint64              `json:"size"`
	Time        time.Time           `json:"mtime"`
	Chunks      uint32              `json:"chunks"`
	Digest      string              `json:"digest,omitempty"`
	Deleted     bool                `json:"deleted,omitempty"`

	seq uint64
}

type objectOptions struct {
	Link      *objectLink `json:"link,omitempty"`
	ChunkSize uint32      `json:"max_chunk_size,omitempty"`
}

type objectLink struct {
	Bucket string `json:"bucket"`
	Name   string `json:"name,omitempty"`
}

func (m *objectMeta) link() *objectLink {
	if m.Options == nil {
		return nil
	}
	return m.Options.Link
}

func (m *objectMeta) blob() db.Blob {
	b := db.Blob{Name: m.Name, Description: m.Description, Size: int64(m.Size), Time: m.Time.Local(), Digest: m.Digest, Chunks: int64(m.Chunks)}
	if l := m.link(); l != nil {
		if b.Link = l.Bucket; l.Name != "" {
			b.Link += "/" + l.Name
		}
	}
	b.Headers = headerList(m.Headers)
	for _, k := range sortedKeys(m.Metadata) {
		b.Metadata = append(b.Metadata, [2]string{k, m.Metadata[k]})
	}
	return b
}

type store struct {
	name string
	si   *streamInfo
	pre  string // of the subjects: also in a domain, servers only map the ones of buckets
}

func (c *conn) objects(ctx context.Context, name string) (*store, error) {
	if err := checkBucket(name); err != nil {
		return nil, err
	}
	si, err := c.stream(ctx, objStream+name)
	if err != nil {
		if hasCode(err, errStreamNotFound) {
			return nil, &db.Error{Msg: "there is no object store " + name, Err: err}
		}
		return nil, err
	}
	s := &store{name: name, si: si, pre: "$O." + name + "."}
	if m := si.Config.Mirror; m != nil { // the subjects are the origin's
		s.pre = "$O." + strings.TrimPrefix(m.Name, objStream) + "."
	}
	return s, nil
}

func (s *store) meta(name string) string {
	return s.pre + "M." + base64.URLEncoding.EncodeToString([]byte(name))
}

func readMeta(m *stored) (*objectMeta, error) {
	var o objectMeta
	if err := json.Unmarshal(m.Data, &o); err != nil {
		return nil, fmt.Errorf("description of an object (message %d): %w", m.Seq, err)
	}
	o.Time, o.seq = m.Time, m.Seq
	return &o, nil
}

// object reads what is known of an object: nil when it was never there.
func (c *conn) object(ctx context.Context, s *store, name string) (*objectMeta, error) {
	if name == "" {
		return nil, errors.New("the name of the object is missing")
	}
	m, err := c.lastBy(ctx, s.si.Config.Name, s.meta(name))
	if errors.Is(err, errNoMsg) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return readMeta(m)
}

func (c *conn) ListBlobs(ctx context.Context, name string, fn func([]db.Blob) error) error {
	s, err := c.objects(ctx, name)
	if err != nil {
		return err
	}
	var page []db.Blob
	var bad, stop error
	err = c.walk(ctx, s.si, 1, s.pre+"M.>", 0, func(m *stored) bool {
		o, err := readMeta(m)
		if err != nil {
			bad = err
			return true // the others can still be listed
		}
		if !o.Deleted {
			page = append(page, o.blob())
		}
		if len(page) >= 500 {
			if stop = fn(page); stop != nil {
				return false
			}
			page = nil
		}
		return true
	})
	if err == nil && stop == nil && len(page) > 0 {
		err = fn(page)
	}
	if bad != nil {
		bad = fmt.Errorf("some objects are not listed: %w", bad)
	}
	return errors.Join(err, stop, bad)
}

// follow finds the object behind a link.
func (c *conn) follow(ctx context.Context, name, object string) (*store, *objectMeta, error) {
	for range 8 {
		s, err := c.objects(ctx, name)
		if err != nil {
			return nil, nil, err
		}
		o, err := c.object(ctx, s, object)
		if err != nil {
			return nil, nil, err
		}
		if o == nil || o.Deleted {
			return nil, nil, &db.Error{Msg: "there is no object " + object + " in " + name}
		}
		l := o.link()
		if l == nil {
			return s, o, nil
		}
		if l.Name == "" {
			return nil, nil, &db.Error{Msg: object + " is a link to the whole store " + l.Bucket + ": it has no content"}
		}
		name, object = l.Bucket, l.Name
	}
	return nil, nil, errors.New("the links of this object go round in circles")
}

func digest(h hash.Hash) string {
	return "SHA-256=" + base64.URLEncoding.EncodeToString(h.Sum(nil))
}

func (c *conn) ReadBlob(ctx context.Context, name, object string, w io.Writer, progress func(int64)) error {
	s, o, err := c.follow(ctx, name, object)
	if err != nil {
		return err
	}
	if o.Size == 0 {
		return nil
	}
	h := sha256.New()
	size, chunks := uint64(0), uint32(0)
	var bad error
	if !validName(o.ID) {
		return errors.New("the description of the object is damaged")
	}
	err = c.walk(ctx, s.si, 1, s.pre+"C."+o.ID, 0, func(m *stored) bool {
		if _, bad = w.Write(m.Data); bad != nil {
			return false
		}
		h.Write(m.Data)
		size += uint64(len(m.Data))
		chunks++
		if progress != nil {
			progress(int64(size))
		}
		return ctx.Err() == nil
	})
	switch err = errors.Join(err, bad, ctx.Err()); {
	case err != nil:
		return err
	case size != o.Size || chunks != o.Chunks:
		return &db.Error{Msg: fmt.Sprintf("the object is incomplete: %d bytes of %d (it was replaced meanwhile, or the store lost some)", size, o.Size)}
	case o.Digest != "" && strings.TrimRight(o.Digest, "=") != strings.TrimRight(digest(h), "="):
		return &db.Error{Msg: "the content doesn't match its digest: it is damaged"}
	}
	return nil
}

const (
	chunkSize   = 128 << 10
	chunkWindow = 32 // chunks sent and not confirmed
)

// purge removes the messages of a subject.
func (c *conn) purge(ctx context.Context, stream, subject string) error {
	return c.js(ctx, "STREAM.PURGE."+stream, map[string]any{"filter": subject}, nil)
}

func (c *conn) WriteBlob(ctx context.Context, name string, b db.Blob, r io.Reader, replace bool, progress func(int64)) error {
	if c.cfg.ReadOnly {
		return errReadOnly
	}
	s, err := c.objects(ctx, name)
	if err != nil {
		return err
	}
	if s.si.Config.Sealed {
		return errors.New("the store is sealed: it can't change")
	}
	old, err := c.object(ctx, s, b.Name)
	if err != nil {
		return err
	}
	rev := uint64(0)
	if old != nil {
		if rev = old.seq; !old.Deleted && !replace {
			return db.ErrBlobExists
		}
	}
	chunk := chunkSize
	if m := s.si.Config.MaxMsgSize; m > 0 {
		chunk = min(chunk, int(m))
	}
	chunk = min(chunk, int(c.nc.MaxPayload()))
	o := &objectMeta{Name: b.Name, Description: b.Description, Bucket: name, ID: nuid.Next(), Options: &objectOptions{ChunkSize: uint32(chunk)}}
	for _, h := range b.Headers {
		if o.Headers == nil {
			o.Headers = map[string][]string{}
		}
		o.Headers[h[0]] = append(o.Headers[h[0]], h[1])
	}
	for _, m := range b.Metadata {
		if o.Metadata == nil {
			o.Metadata = map[string]string{}
		}
		o.Metadata[m[0]] = m[1]
	}
	err = c.sendChunks(ctx, s, o, r, chunk, progress)
	if err == nil {
		err = c.writeMeta(ctx, s, o, rev)
	}
	if err != nil {
		if errors.Is(err, errUnconfirmed) {
			return err // the object may be there: its content must stay
		}
		// nothing refers to the chunks: the context may be over
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if e := c.purge(pctx, s.si.Config.Name, s.pre+"C."+o.ID); e != nil && o.Chunks > 0 {
			err = fmt.Errorf("%w (the part already sent is still in the store, on the subject %s: %w)", err, s.pre+"C."+o.ID, e)
		}
		return err
	}
	if old != nil && old.ID != "" && old.ID != o.ID && old.Chunks > 0 && validName(old.ID) {
		if err := c.purge(ctx, s.si.Config.Name, s.pre+"C."+old.ID); err != nil {
			return fmt.Errorf("the object was stored, but the content it had before is still in the store: %w", err)
		}
	}
	return nil
}

// sendChunks stores the content, some chunks at a time and in order.
func (c *conn) sendChunks(ctx context.Context, s *store, o *objectMeta, r io.Reader, chunk int, progress func(int64)) error {
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	subject := s.pre + "C." + o.ID
	w := c.wait(subject, fail)
	defer c.unwait(w)
	inbox := c.nc.NewInbox()
	sub, err := c.nc.SubscribeSync(inbox)
	if err != nil {
		return c.mapError(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	open := 0
	confirm := func() error {
		actx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		m, err := sub.NextMsgWithContext(actx)
		if err == nil {
			open--
		}
		if err != nil {
			var de *db.Error
			if errors.As(context.Cause(ctx), &de) {
				return de
			}
			return c.mapError(err)
		}
		var a pubAck
		if err := json.Unmarshal(m.Data, &a); err != nil {
			return errors.New("the store did not confirm a chunk")
		}
		if a.Error != nil {
			return c.apiErr(a.Error)
		}
		return nil
	}
	// a chunk on its way would be stored after the ones of a failed upload
	// are removed
	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		for ; open > 0; open-- {
			if _, err := sub.NextMsgWithContext(dctx); err != nil {
				return
			}
		}
	}()
	h := sha256.New()
	for {
		buf := make([]byte, chunk)
		n, rerr := io.ReadFull(r, buf)
		if n > 0 {
			if open >= chunkWindow {
				if err := confirm(); err != nil {
					return err
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := c.nc.PublishRequest(subject, inbox, buf[:n]); err != nil {
				return c.mapError(err)
			}
			open++
			h.Write(buf[:n])
			o.Size += uint64(n)
			o.Chunks++
			if progress != nil {
				progress(int64(o.Size))
			}
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	for open > 0 {
		if err := confirm(); err != nil {
			return err
		}
	}
	o.Digest = digest(h)
	return nil
}

// writeMeta makes an object visible, if its description is still at rev.
func (c *conn) writeMeta(ctx context.Context, s *store, o *objectMeta, rev uint64) error {
	data, err := json.Marshal(o)
	if err != nil {
		return err
	}
	_, err = c.store(ctx, &natsgo.Msg{Subject: s.meta(o.Name), Data: data,
		Header: natsgo.Header{hdrRollup: {"sub"}, hdrExpected: {strconv.FormatUint(rev, 10)}}})
	switch {
	case conflict(err):
		return &db.Error{Msg: "the object was changed by another client meanwhile: nothing was written", Err: err}
	case errors.Is(err, errUnconfirmed):
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if now, e := c.object(rctx, s, o.Name); e == nil && now != nil && now.seq > rev && now.ID == o.ID && now.Deleted == o.Deleted {
			return nil
		}
	}
	return err
}

func (*conn) DeleteBlobStatement(store, name string) string {
	if strings.HasPrefix(name, "-") {
		return command("object", "del", "--", store, name)
	}
	return command("object", "del", store, name)
}

// deleteObject leaves a mark of the deletion and removes the content.
func (c *conn) deleteObject(ctx context.Context, name, object string) error {
	s, err := c.objects(ctx, name)
	if err != nil {
		return err
	}
	o, err := c.object(ctx, s, object)
	if err != nil {
		return err
	}
	if o == nil || o.Deleted {
		return &db.Error{Msg: "there is no object " + object + " in " + name}
	}
	id, chunks := o.ID, o.Chunks
	o.Deleted, o.Size, o.Chunks, o.Digest, o.Time = true, 0, 0, "", time.Time{}
	if err := c.writeMeta(ctx, s, o, o.seq); err != nil {
		return err
	}
	if chunks > 0 && validName(id) {
		return c.purge(ctx, s.si.Config.Name, s.pre+"C."+id)
	}
	return nil
}
