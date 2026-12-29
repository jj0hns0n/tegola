package geoparquet

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"testing"

	"github.com/go-spatial/geom"
	"github.com/go-spatial/geom/slippy"
)

func slippyZoom(z uint) slippy.Zoom { return slippy.Zoom(z) }

func mustHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDecodeWKB(t *testing.T) {
	// big endian point 1 2
	var be bytes.Buffer
	be.WriteByte(0)
	binary.Write(&be, binary.BigEndian, uint32(1))
	binary.Write(&be, binary.BigEndian, [2]float64{1, 2})

	// ISO point Z 1 2 3
	var isoZ bytes.Buffer
	wkbHeader(&isoZ, 1001)
	binary.Write(&isoZ, binary.LittleEndian, [3]float64{1, 2, 3})

	// EWKB line ZM with an SRID
	var ewkb bytes.Buffer
	wkbHeader(&ewkb, wkbLineString|ewkbZ|ewkbM|ewkbSRID)
	binary.Write(&ewkb, binary.LittleEndian, uint32(4326))
	binary.Write(&ewkb, binary.LittleEndian, uint32(2))
	binary.Write(&ewkb, binary.LittleEndian, [8]float64{1, 2, 9, 9, 3, 4, 9, 9})

	// multipolygon of two squares, the second in ISO ZM
	var mp bytes.Buffer
	wkbHeader(&mp, wkbMultiPolygon)
	binary.Write(&mp, binary.LittleEndian, uint32(2))
	mp.Write(wkbSquareLE(0, 0, 1))
	wkbHeader(&mp, 3003)
	binary.Write(&mp, binary.LittleEndian, uint32(1))
	binary.Write(&mp, binary.LittleEndian, uint32(4))
	binary.Write(&mp, binary.LittleEndian, [16]float64{5, 5, 7, 7, 6, 5, 7, 7, 6, 6, 7, 7, 5, 5, 7, 7})

	// multipoint, multilinestring and a collection holding both
	var mpt bytes.Buffer
	wkbHeader(&mpt, wkbMultiPoint)
	binary.Write(&mpt, binary.LittleEndian, uint32(2))
	mpt.Write(wkbPointLE(1, 2))
	mpt.Write(wkbPointLE(3, 4))
	var ml bytes.Buffer
	wkbHeader(&ml, wkbMultiLineString)
	binary.Write(&ml, binary.LittleEndian, uint32(1))
	ml.Write(wkbLineLE([2]float64{0, 0}, [2]float64{1, 1}))
	var gc bytes.Buffer
	wkbHeader(&gc, wkbGeometryCollection)
	binary.Write(&gc, binary.LittleEndian, uint32(3))
	gc.Write(mpt.Bytes())
	gc.Write(ml.Bytes())
	gc.Write(wkbPointLE(math.NaN(), math.NaN()))

	tests := []struct {
		name string
		wkb  []byte
		want geom.Geometry
		box  box
	}{
		{"point", wkbPointLE(1, 2), geom.Point{1, 2}, box{1, 2, 1, 2}},
		{"point big endian", be.Bytes(), geom.Point{1, 2}, box{1, 2, 1, 2}},
		{"point iso z", isoZ.Bytes(), geom.Point{1, 2}, box{1, 2, 1, 2}},
		{"line ewkb zm srid", ewkb.Bytes(), geom.LineString{{1, 2}, {3, 4}}, box{1, 2, 3, 4}},
		{"polygon", wkbSquareLE(1, 2, 3), geom.Polygon{{{1, 2}, {4, 2}, {4, 5}, {1, 5}, {1, 2}}}, box{1, 2, 4, 5}},
		{"multipolygon", mp.Bytes(), geom.MultiPolygon{
			{{{0, 0}, {1, 0}, {1, 1}, {0, 1}, {0, 0}}},
			{{{5, 5}, {6, 5}, {6, 6}, {5, 5}}},
		}, box{0, 0, 6, 6}},
		{"multipoint", mpt.Bytes(), geom.MultiPoint{{1, 2}, {3, 4}}, box{1, 2, 3, 4}},
		{"multilinestring", ml.Bytes(), geom.MultiLineString{{{0, 0}, {1, 1}}}, box{0, 0, 1, 1}},
		{"collection", gc.Bytes(), geom.Collection{
			geom.MultiPoint{{1, 2}, {3, 4}}, geom.MultiLineString{{{0, 0}, {1, 1}}},
		}, box{0, 0, 3, 4}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeWKB(tc.wkb)
			if err != nil {
				t.Fatal(err)
			}
			if fmt.Sprintf("%T %v", got, got) != fmt.Sprintf("%T %v", tc.want, tc.want) {
				t.Errorf("geometry: got %T %v, want %T %v", got, got, tc.want, tc.want)
			}
			b, err := wkbBox(tc.wkb)
			if err != nil {
				t.Fatal(err)
			}
			if b != tc.box {
				t.Errorf("box: got %v, want %v", b, tc.box)
			}
			// every truncation is an error, never a panic
			for n := 0; n < len(tc.wkb); n++ {
				if _, err := decodeWKB(tc.wkb[:n]); err == nil {
					t.Fatalf("decoding the first %d of %d bytes gave no error", n, len(tc.wkb))
				}
				if _, err := wkbBox(tc.wkb[:n]); err == nil {
					t.Fatalf("the box of the first %d of %d bytes gave no error", n, len(tc.wkb))
				}
			}
		})
	}
}

func TestDecodeWKBEmptyAndBad(t *testing.T) {
	g, err := decodeWKB(wkbPointLE(math.NaN(), math.NaN()))
	if err != nil || g != nil {
		t.Errorf("empty point: got %v %v, want nil nil", g, err)
	}
	if b, err := wkbBox(wkbPointLE(math.NaN(), math.NaN())); err != nil || !b.empty() {
		t.Errorf("empty point box: got %v %v", b, err)
	}
	for _, s := range []string{
		"",
		"02",                 // byte order
		"0108000000",         // type 8
		"01a00f0000",         // type 4000
		"0102000000ffffffff", // a count far past the data
		"0106000000010000000101000000000000000000f03f0000000000000040", // a point inside a multipolygon
	} {
		if _, err := decodeWKB(mustHex(t, s)); err == nil {
			t.Errorf("%q decoded without an error", s)
		}
		if _, err := wkbBox(mustHex(t, s)); err == nil && s != "0106000000010000000101000000000000000000f03f0000000000000040" {
			t.Errorf("%q gave a box without an error", s)
		}
	}
}

func FuzzWKB(f *testing.F) {
	f.Add(wkbPointLE(1, 2))
	f.Add(wkbSquareLE(0, 0, 1))
	f.Add(wkbLineLE([2]float64{0, 0}, [2]float64{1, 1}))
	f.Add([]byte{1, 7, 0, 0, 0, 1, 0, 0, 0, 1, 7, 0, 0, 0, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, b []byte) {
		g, err := decodeWKB(b)
		bb, berr := wkbBox(b)
		if err == nil && berr != nil {
			t.Fatalf("decoded to %v but the box failed: %v", g, berr)
		}
		_ = bb
	})
}
