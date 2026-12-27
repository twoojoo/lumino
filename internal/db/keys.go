package db

import (
	"context"
	"errors"
	"time"
)

// Key-value stores and message brokers: optional interfaces of connections
// (find them with As). The UI shows a view only when the connection
// implements its interface, and knows nothing of the database behind it.

// ErrKeyConflict is returned by ApplyKeyEdit when what an edit started from
// changed meanwhile: nothing was written.
var ErrKeyConflict = errors.New("the key was changed by another client since it was read: nothing was written (reload it)")

// ErrKeyPartial is returned when a command failed after others of the same
// edit were applied, on servers that can't undo them: read the key again.
var ErrKeyPartial = errors.New("the edit was only partly applied")

// ErrKeyNotFound is returned for a key that is gone.
var ErrKeyNotFound = errors.New("the key no longer exists")

// NoTTL is the TTL of keys that don't expire.
const NoTTL = time.Duration(-1)

// KeyInfo describes a key.
type KeyInfo struct {
	Key  string // raw bytes (may not be valid UTF-8)
	Type string
	TTL  time.Duration // NoTTL = doesn't expire
	Size int64         // bytes in memory, -1 = unknown
}

// KeyQuery filters a scan of the keys.
type KeyQuery struct {
	// Pattern as typed: without wildcards it matches anywhere in the key.
	Pattern string
	Type    string // "" = all
}

// KeyPage is a step of a scan.
type KeyPage struct {
	Keys    []KeyInfo
	Cursor  string // continues the scan, "" = finished
	Scanned int64  // keys looked at by this step (estimate)
}

// KeyType describes how the elements of a type are shown and edited.
type KeyType struct {
	Name  string // as reported in KeyInfo.Type
	Label string
	Short string // a few letters for badges
	// Columns of the elements (nil = the content can't be shown).
	Columns []Column
	// EditCols are the columns editable in existing elements.
	EditCols []int
	Single   bool   // one value, not a collection of elements
	Insert   bool   // elements can be added
	Delete   bool   // elements can be deleted
	Creates  bool   // offered when creating a key
	Filter   bool   // the elements can be filtered by the server
	Log      bool   // a MessageLog too
	Hint     string // about new elements ("" = none)
}

// KeyContent is a page of the elements of a key.
type KeyContent struct {
	Info    KeyInfo
	Columns []Column
	Rows    []Row
	Total   int64 // elements, -1 = unknown
	Cursor  string
	// Partial: the value was cut (too big): it can't be edited.
	Partial bool
	Details [][2]string // encoding…
}

// KeyOp changes an element of a key: Old nil = add New, New nil = delete
// Old, both = replace. Old is the row as it was read: the edit is refused
// when it changed meanwhile.
type KeyOp struct{ Old, New Row }

// KeyEdit is a change of one key, applied atomically (or refused with
// nothing written, except for ErrKeyPartial).
type KeyEdit struct {
	DB, Key, Type string
	Create        bool // the key must not exist
	Ops           []KeyOp
	TTL           *time.Duration // NoTTL removes the expiration
	Rename        string         // new name ("" = unchanged); never overwrites
	Delete        bool
}

// KeyBrowser is implemented by connections to key-value stores. db is a
// schema name of the catalog.
type KeyBrowser interface {
	KeySeparator() string // of the parts of a key name (":")
	KeyTypes() []KeyType
	PatternHint() string
	// PrefixPattern is the pattern of the keys starting with prefix.
	PrefixPattern(prefix string) string
	// ScanKeys returns the next keys of a scan (about n; it may return none
	// with a cursor: go on). A key can show up twice.
	ScanKeys(ctx context.Context, db string, q KeyQuery, cursor string, n int) (KeyPage, error)
	// ReadKey reads elements of a key from cursor ("" = first page).
	ReadKey(ctx context.Context, db, key, filter, cursor string, n int) (*KeyContent, error)
	// KeyStatements are the statements an edit runs, for the review.
	KeyStatements(e KeyEdit) ([]string, error)
	ApplyKeyEdit(ctx context.Context, e KeyEdit) error
	// DeleteKeys deletes keys, reporting how many were deleted so far.
	DeleteKeys(ctx context.Context, db string, keys []string, progress func(int64)) (int64, error)
	// DisplayKey is the name of a key for people: printable, quoted when
	// it has other bytes.
	DisplayKey(key string) string
	// ReadStatement reads a key in a console.
	ReadStatement(key, typ string) string
}

// Message is a message of a log or of a live subscription.
type Message struct {
	ID      string // position in the log ("" for live messages)
	Time    time.Time
	Subject string // channel, subject
	Payload any    // string or []byte; for logs of fields, a JSON object
}

// LogQuery selects messages of a log.
type LogQuery struct {
	From, To string // ids or dates, "" = open end
	Oldest   bool   // oldest first (default: newest first)
	Limit    int
}

// LogConsumer is a group of consumers (or a durable consumer) of a log.
type LogConsumer struct {
	Name      string
	Position  string // last delivered id
	Consumers int64
	Pending   int64 // delivered, not acknowledged
	Lag       int64 // not delivered yet, -1 = unknown
}

// PendingMessage was delivered to a consumer and not acknowledged.
type PendingMessage struct {
	ID, Consumer string
	Idle         time.Duration
	Deliveries   int64
}

// MessageLog is implemented by connections with persistent message logs
// (streams). Reading never consumes messages.
type MessageLog interface {
	ReadLog(ctx context.Context, db, log string, q LogQuery) (msgs []Message, more bool, err error)
	// FollowLog streams the messages added from now on until ctx is done.
	FollowLog(ctx context.Context, db, log string, ready func(), fn func(Message)) error
	LogConsumers(ctx context.Context, db, log string) ([]LogConsumer, error)
	LogPending(ctx context.Context, db, log, consumer string, limit int) ([]PendingMessage, error)
	// LogStatement builds a management statement: publish (field, value…),
	// delete (ids…), trim (max length), createConsumer (name, position),
	// setPosition (name, position), deleteConsumer (name), ack (name, ids…).
	LogStatement(op, log string, args ...string) (string, error)
	PositionHint() string // syntax of LogQuery.From
}

// LiveChannel is a channel with subscribers.
type LiveChannel struct {
	Name        string
	Subscribers int64
}

// LiveMessages is implemented by connections with publish/subscribe.
type LiveMessages interface {
	// Subscribe streams the messages of the subjects (names or patterns)
	// until ctx is done.
	Subscribe(ctx context.Context, db string, subjects []string, ready func(), fn func(Message)) error
	Channels(ctx context.Context) ([]LiveChannel, error)
	PublishStatement(subject, payload string) string
	SubjectHint() string
	// SubjectPresets are subscriptions worth offering: label, subjects.
	SubjectPresets(db string) [][2]string
}

// ServerMonitor reads the activity of a server (document databases
// implement it through DocumentTools).
type ServerMonitor interface {
	ServerStats(ctx context.Context) (*ServerStats, error)
	Operations(ctx context.Context, all bool) ([]Operation, error)
}

// OperationKiller builds the statement ending an operation.
type OperationKiller interface {
	KillStatement(id string) string
}

// Report is a table of facts about a server.
type Report struct {
	Name    string
	Columns []Column
	Rows    []Row
	Note    string
}

// ServerReports is implemented by connections with more to tell about the
// server: slow commands, nodes, configuration…
type ServerReports interface {
	ReportNames() []string
	Report(ctx context.Context, name string) (*Report, error)
}

// SpaceGroup is the space used by the keys sharing a prefix.
type SpaceGroup struct {
	Prefix  string
	Types   string
	Keys    int64
	Bytes   int64
	NoTTL   int64
	Biggest string // key
	BigSize int64
}

// SpaceReport is a sample of the keys of a database.
type SpaceReport struct {
	Sampled, Total int64
	Bytes          int64
	Groups         []SpaceGroup // by bytes
	Biggest        []KeyInfo
}

// SpaceAnalyzer measures the memory used by the keys.
type SpaceAnalyzer interface {
	AnalyzeSpace(ctx context.Context, db string, maxKeys int, progress func(int64)) (*SpaceReport, error)
}

// ArgItem is a completion candidate of an ArgCompleter.
type ArgItem struct{ Label, Detail, Kind, Insert string }

// ArgCompleter is implemented by languages completing by themselves the
// word at a byte offset of a statement: items replace stmt[start:caret].
type ArgCompleter interface {
	CompleteArg(ctx context.Context, schema, stmt string, caret int) (items []ArgItem, start int)
}

// NoSchemaObjects is implemented by catalogs whose schemas are opened as
// a whole (key spaces) instead of listing their objects.
type NoSchemaObjects interface{ OpensSchemas() bool }

// Unwrapper is implemented by connections wrapping another one.
type Unwrapper interface{ Unwrap() Conn }

// As returns the optional interface T of a connection, looking through
// wrappers (SSH tunnels).
func As[T any](c Conn) (T, bool) {
	for c != nil {
		if t, ok := c.(T); ok {
			return t, true
		}
		u, ok := c.(Unwrapper)
		if !ok {
			break
		}
		c = u.Unwrap()
	}
	var zero T
	return zero, false
}
