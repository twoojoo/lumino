package ui

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

// Applications often store compressed or packed values in binary fields:
// the value panel shows what they hold.

// maxDecoded bounds the size of a decompressed value.
const maxDecoded = 8 << 20

// decodeCache remembers the encoding of the last value looked at.
type decodeCache struct {
	ptr  uintptr
	n    int
	name string
}

// kind names the encoding of a value ("" = none recognized).
func (d *decodeCache) kind(v any) string {
	b, ok := v.([]byte)
	if !ok || len(b) < 2 {
		return ""
	}
	ptr, n, _ := valueRef(b)
	if d.ptr != ptr || d.n != n {
		d.ptr, d.n = ptr, n
		d.name, _, _ = decodeValue(b)
	}
	return d.name
}

// decodeValue recognizes gzip, zlib, zstd and MessagePack values.
func decodeValue(v any) (name, text string, ok bool) {
	b, isBytes := v.([]byte)
	if !isBytes || len(b) < 2 {
		return "", "", false
	}
	var r io.Reader
	var err error
	switch {
	case bytes.HasPrefix(b, []byte{0x1f, 0x8b}):
		name = "gzip"
		r, err = gzip.NewReader(bytes.NewReader(b))
	case bytes.HasPrefix(b, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		name = "zstd"
		var d *zstd.Decoder
		if d, err = zstd.NewReader(bytes.NewReader(b), zstd.WithDecoderMaxMemory(64<<20), zstd.WithDecoderConcurrency(1)); err == nil {
			defer d.Close()
			r = d
		}
	case b[0] == 0x78 && binary.BigEndian.Uint16(b)%31 == 0:
		name = "zlib"
		r, err = zlib.NewReader(bytes.NewReader(b))
	default:
		if s, ok := unpackText(b); ok {
			return "MessagePack", s, true
		}
		return "", "", false
	}
	if err != nil {
		return "", "", false
	}
	out, err := io.ReadAll(io.LimitReader(r, maxDecoded+1))
	if err != nil && !(errors.Is(err, io.ErrUnexpectedEOF) && len(out) > 0) {
		return "", "", false
	}
	note := ""
	if len(out) > maxDecoded {
		out, note = out[:maxDecoded], "\n\n… truncated"
	}
	if s, ok := unpackText(out); ok && note == "" {
		return name, s, true
	}
	var ind bytes.Buffer
	switch {
	case json.Indent(&ind, out, "", "  ") == nil:
		return name, ind.String() + note, true
	case utf8.Valid(out):
		return name, string(out) + note, true
	}
	return name, renderBytes(out), true
}

func renderBytes(b []byte) string {
	s, _ := renderValueCapped(b, textCols("v")[0], 2)
	return s
}

// unpackText renders a MessagePack map or array as JSON. Other values are
// not told apart from any binary data.
func unpackText(b []byte) (string, bool) {
	if len(b) < 2 || !(b[0] >= 0x80 && b[0] <= 0x9f || b[0] >= 0xdc && b[0] <= 0xdf) {
		return "", false
	}
	d := &unpacker{b: b}
	var out strings.Builder
	if !d.value(&out, 0) || len(d.b) != 0 {
		return "", false
	}
	var ind bytes.Buffer
	if json.Indent(&ind, []byte(out.String()), "", "  ") != nil {
		return "", false
	}
	return ind.String(), true
}

type unpacker struct{ b []byte }

func (d *unpacker) take(n int) ([]byte, bool) {
	if n < 0 || n > len(d.b) {
		return nil, false
	}
	out := d.b[:n]
	d.b = d.b[n:]
	return out, true
}

// size reads an n-byte big-endian number.
func (d *unpacker) size(n int) (int, bool) {
	b, ok := d.take(n)
	if !ok {
		return 0, false
	}
	v := 0
	for _, x := range b {
		v = v<<8 | int(x)
	}
	return v, true
}

func (d *unpacker) value(out *strings.Builder, depth int) bool {
	if depth > 100 || out.Len() > maxDecoded {
		return false
	}
	h, ok := d.take(1)
	if !ok {
		return false
	}
	c := h[0]
	str := func(n int, ok bool) bool {
		b, ok2 := d.take(n)
		if !ok || !ok2 || !utf8.Valid(b) {
			return false
		}
		j, _ := json.Marshal(string(b))
		out.Write(j)
		return true
	}
	bin := func(n int, ok bool) bool {
		b, ok2 := d.take(n)
		if !ok || !ok2 {
			return false
		}
		fmt.Fprintf(out, `"0x%x"`, b)
		return true
	}
	list := func(n int, ok, pairs bool) bool {
		if !ok || n > len(d.b) {
			return false
		}
		open, cl := byte('['), byte(']')
		if pairs {
			open, cl = '{', '}'
		}
		out.WriteByte(open)
		for i := range n {
			if i > 0 {
				out.WriteByte(',')
			}
			if pairs {
				var k strings.Builder
				if !d.value(&k, depth+1) {
					return false
				}
				if s := k.String(); strings.HasPrefix(s, `"`) {
					out.WriteString(s)
				} else {
					j, _ := json.Marshal(s) // numbers as keys
					out.Write(j)
				}
				out.WriteByte(':')
			}
			if !d.value(out, depth+1) {
				return false
			}
		}
		out.WriteByte(cl)
		return true
	}
	float := func(f float64) bool {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			fmt.Fprintf(out, `"%v"`, f)
		} else {
			j, _ := json.Marshal(f)
			out.Write(j)
		}
		return true
	}
	ext := func(n int, ok bool) bool {
		t, ok2 := d.take(1)
		b, ok3 := d.take(n)
		if !ok || !ok2 || !ok3 {
			return false
		}
		if t[0] == 0xff { // timestamp
			var at time.Time
			switch n {
			case 4:
				at = time.Unix(int64(binary.BigEndian.Uint32(b)), 0)
			case 8:
				v := binary.BigEndian.Uint64(b)
				at = time.Unix(int64(v&(1<<34-1)), int64(v>>34))
			case 12:
				at = time.Unix(int64(binary.BigEndian.Uint64(b[4:])), int64(binary.BigEndian.Uint32(b)))
			default:
				return false
			}
			fmt.Fprintf(out, "%q", at.UTC().Format(time.RFC3339Nano))
			return true
		}
		fmt.Fprintf(out, `"ext %d 0x%x"`, int8(t[0]), b)
		return true
	}
	switch {
	case c < 0x80:
		fmt.Fprint(out, c)
	case c < 0x90:
		return list(int(c&15), true, true)
	case c < 0xa0:
		return list(int(c&15), true, false)
	case c < 0xc0:
		return str(int(c&31), true)
	case c >= 0xe0:
		fmt.Fprint(out, int8(c))
	case c == 0xc0:
		out.WriteString("null")
	case c == 0xc2:
		out.WriteString("false")
	case c == 0xc3:
		out.WriteString("true")
	case c >= 0xc4 && c <= 0xc6:
		n, ok := d.size(1 << (c - 0xc4))
		return bin(n, ok)
	case c >= 0xc7 && c <= 0xc9:
		n, ok := d.size(1 << (c - 0xc7))
		return ext(n, ok)
	case c == 0xca:
		b, ok := d.take(4)
		return ok && float(float64(math.Float32frombits(binary.BigEndian.Uint32(b))))
	case c == 0xcb:
		b, ok := d.take(8)
		return ok && float(math.Float64frombits(binary.BigEndian.Uint64(b)))
	case c >= 0xcc && c <= 0xcf:
		b, ok := d.take(1 << (c - 0xcc))
		if !ok {
			return false
		}
		var v uint64
		for _, x := range b {
			v = v<<8 | uint64(x)
		}
		fmt.Fprint(out, v)
	case c >= 0xd0 && c <= 0xd3:
		n := 1 << (c - 0xd0)
		b, ok := d.take(n)
		if !ok {
			return false
		}
		var v uint64
		for _, x := range b {
			v = v<<8 | uint64(x)
		}
		s := 64 - 8*n
		fmt.Fprint(out, int64(v<<s)>>s)
	case c >= 0xd4 && c <= 0xd8:
		return ext(1<<(c-0xd4), true)
	case c >= 0xd9 && c <= 0xdb:
		n, ok := d.size(1 << (c - 0xd9))
		return str(n, ok)
	case c == 0xdc || c == 0xdd:
		n, ok := d.size(2 << (c - 0xdc))
		return list(n, ok, false)
	case c == 0xde || c == 0xdf:
		n, ok := d.size(2 << (c - 0xde))
		return list(n, ok, true)
	default:
		return false
	}
	return true
}
