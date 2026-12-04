package db

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestParseVector(t *testing.T) {
	for in, want := range map[string]string{"[1, 2.5,-3e-2]": "[1,2.5,-0.03]", " 1,2 ": "[1,2]", "[]": "[]"} {
		got, err := ParseValue(in, KindVector)
		if err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, bad := range []string{"[1,'x']", "[1,2", "[NaN]", "abc", `["1"]`, "[1]); DROP TABLE t; --"} {
		if v, err := ParseValue(bad, KindVector); err == nil {
			t.Errorf("%q accepted as %v", bad, v)
		}
	}
}

func TestVectorFromFloat32LE(t *testing.T) {
	b := make([]byte, 12)
	for i, f := range []float32{1, 0.5, -2.25} {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	if s, ok := VectorFromFloat32LE(b); !ok || s != "[1,0.5,-2.25]" {
		t.Errorf("got %q %v", s, ok)
	}
	if _, ok := VectorFromFloat32LE(b[:5]); ok {
		t.Error("odd length decoded")
	}
	if s := FormatVector([]float32{0.1}); s != "[0.1]" {
		t.Errorf("float32 0.1 rendered %q", s)
	}
}
