package geoparquet

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/go-spatial/geom"
)

// GeoParquet stores geometries as ISO WKB, and files written by PostGIS based
// tools sometimes carry EWKB. Both are read here, and Z and M ordinates are
// dropped, because a vector tile is two dimensional.

const (
	wkbPoint              = 1
	wkbLineString         = 2
	wkbPolygon            = 3
	wkbMultiPoint         = 4
	wkbMultiLineString    = 5
	wkbMultiPolygon       = 6
	wkbGeometryCollection = 7

	ewkbZ    = 0x80000000
	ewkbM    = 0x40000000
	ewkbSRID = 0x20000000

	// wkbMaxDepth bounds the nesting of geometry collections.
	wkbMaxDepth = 32
)

var errWKBShort = errors.New("geoparquet: wkb ends early")

// wkbReader walks a WKB value.
type wkbReader struct {
	b   []byte
	pos int
}

func (r *wkbReader) byte() (byte, error) {
	if r.pos >= len(r.b) {
		return 0, errWKBShort
	}
	v := r.b[r.pos]
	r.pos++
	return v, nil
}

func (r *wkbReader) u32(bo binary.ByteOrder) (uint32, error) {
	if len(r.b)-r.pos < 4 {
		return 0, errWKBShort
	}
	v := bo.Uint32(r.b[r.pos:])
	r.pos += 4
	return v, nil
}

func (r *wkbReader) f64(bo binary.ByteOrder) (float64, error) {
	if len(r.b)-r.pos < 8 {
		return 0, errWKBShort
	}
	v := math.Float64frombits(bo.Uint64(r.b[r.pos:]))
	r.pos += 8
	return v, nil
}

// header reads the byte order and type of the geometry at the cursor. It
// returns the base type (1 to 7) and the number of ordinates in each point.
func (r *wkbReader) header() (bo binary.ByteOrder, typ uint32, dims int, err error) {
	order, err := r.byte()
	if err != nil {
		return nil, 0, 0, err
	}
	switch order {
	case 0:
		bo = binary.BigEndian
	case 1:
		bo = binary.LittleEndian
	default:
		return nil, 0, 0, fmt.Errorf("geoparquet: wkb byte order %d", order)
	}
	code, err := r.u32(bo)
	if err != nil {
		return nil, 0, 0, err
	}
	dims = 2
	if code&(ewkbZ|ewkbM|ewkbSRID) != 0 {
		// EWKB flags
		if code&ewkbZ != 0 {
			dims++
		}
		if code&ewkbM != 0 {
			dims++
		}
		if code&ewkbSRID != 0 {
			if _, err = r.u32(bo); err != nil {
				return nil, 0, 0, err
			}
		}
		typ = code & 0xff
	} else {
		// ISO: 1000 for Z, 2000 for M, 3000 for ZM
		switch code / 1000 {
		case 0:
		case 1, 2:
			dims = 3
		case 3:
			dims = 4
		default:
			return nil, 0, 0, fmt.Errorf("geoparquet: wkb type %d", code)
		}
		typ = code % 1000
	}
	if typ < wkbPoint || typ > wkbGeometryCollection {
		return nil, 0, 0, fmt.Errorf("geoparquet: wkb type %d", code)
	}
	return bo, typ, dims, nil
}

// count reads a count and checks it against the bytes that remain, given the
// least number of bytes one item takes.
func (r *wkbReader) count(bo binary.ByteOrder, least int) (int, error) {
	n, err := r.u32(bo)
	if err != nil {
		return 0, err
	}
	if uint64(n)*uint64(least) > uint64(len(r.b)-r.pos) {
		return 0, errWKBShort
	}
	return int(n), nil
}

func (r *wkbReader) point(bo binary.ByteOrder, dims int) (x, y float64, err error) {
	if len(r.b)-r.pos < 8*dims {
		return 0, 0, errWKBShort
	}
	x = math.Float64frombits(bo.Uint64(r.b[r.pos:]))
	y = math.Float64frombits(bo.Uint64(r.b[r.pos+8:]))
	r.pos += 8 * dims
	return x, y, nil
}

func (r *wkbReader) points(bo binary.ByteOrder, dims int) ([][2]float64, error) {
	n, err := r.count(bo, 8*dims)
	if err != nil {
		return nil, err
	}
	pts := make([][2]float64, n)
	for i := range pts {
		pts[i][0] = math.Float64frombits(bo.Uint64(r.b[r.pos:]))
		pts[i][1] = math.Float64frombits(bo.Uint64(r.b[r.pos+8:]))
		r.pos += 8 * dims
	}
	return pts, nil
}

func (r *wkbReader) rings(bo binary.ByteOrder, dims int) ([][][2]float64, error) {
	n, err := r.count(bo, 4)
	if err != nil {
		return nil, err
	}
	rings := make([][][2]float64, n)
	for i := range rings {
		if rings[i], err = r.points(bo, dims); err != nil {
			return nil, err
		}
	}
	return rings, nil
}

// decodeWKB decodes one WKB value. An empty point decodes to a nil geometry.
func decodeWKB(b []byte) (geom.Geometry, error) {
	r := wkbReader{b: b}
	return r.geometry(0)
}

func (r *wkbReader) geometry(depth int) (geom.Geometry, error) {
	if depth > wkbMaxDepth {
		return nil, errors.New("geoparquet: wkb nested too deeply")
	}
	bo, typ, dims, err := r.header()
	if err != nil {
		return nil, err
	}
	switch typ {
	case wkbPoint:
		x, y, err := r.point(bo, dims)
		if err != nil {
			return nil, err
		}
		if math.IsNaN(x) || math.IsNaN(y) {
			return nil, nil
		}
		return geom.Point{x, y}, nil

	case wkbLineString:
		pts, err := r.points(bo, dims)
		if err != nil {
			return nil, err
		}
		return geom.LineString(pts), nil

	case wkbPolygon:
		rings, err := r.rings(bo, dims)
		if err != nil {
			return nil, err
		}
		return geom.Polygon(rings), nil

	case wkbMultiPoint:
		n, err := r.count(bo, 5+8*2)
		if err != nil {
			return nil, err
		}
		mp := make(geom.MultiPoint, 0, n)
		for i := 0; i < n; i++ {
			pbo, ptyp, pdims, err := r.header()
			if err != nil {
				return nil, err
			}
			if ptyp != wkbPoint {
				return nil, fmt.Errorf("geoparquet: wkb multipoint holds type %d", ptyp)
			}
			x, y, err := r.point(pbo, pdims)
			if err != nil {
				return nil, err
			}
			if math.IsNaN(x) || math.IsNaN(y) {
				continue
			}
			mp = append(mp, [2]float64{x, y})
		}
		return mp, nil

	case wkbMultiLineString:
		n, err := r.count(bo, 9)
		if err != nil {
			return nil, err
		}
		ml := make(geom.MultiLineString, 0, n)
		for i := 0; i < n; i++ {
			pbo, ptyp, pdims, err := r.header()
			if err != nil {
				return nil, err
			}
			if ptyp != wkbLineString {
				return nil, fmt.Errorf("geoparquet: wkb multilinestring holds type %d", ptyp)
			}
			pts, err := r.points(pbo, pdims)
			if err != nil {
				return nil, err
			}
			ml = append(ml, pts)
		}
		return ml, nil

	case wkbMultiPolygon:
		n, err := r.count(bo, 9)
		if err != nil {
			return nil, err
		}
		mp := make(geom.MultiPolygon, 0, n)
		for i := 0; i < n; i++ {
			pbo, ptyp, pdims, err := r.header()
			if err != nil {
				return nil, err
			}
			if ptyp != wkbPolygon {
				return nil, fmt.Errorf("geoparquet: wkb multipolygon holds type %d", ptyp)
			}
			rings, err := r.rings(pbo, pdims)
			if err != nil {
				return nil, err
			}
			mp = append(mp, rings)
		}
		return mp, nil

	default: // wkbGeometryCollection
		n, err := r.count(bo, 5)
		if err != nil {
			return nil, err
		}
		c := make(geom.Collection, 0, n)
		for i := 0; i < n; i++ {
			g, err := r.geometry(depth + 1)
			if err != nil {
				return nil, err
			}
			if g != nil {
				c = append(c, g)
			}
		}
		return c, nil
	}
}

// box is a bounding box in the order xmin, ymin, xmax, ymax.
type box [4]float64

func emptyBox() box {
	return box{math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)}
}

func (b *box) empty() bool { return !(b[0] <= b[2] && b[1] <= b[3]) }

func (b *box) add(x, y float64) {
	if math.IsNaN(x) || math.IsNaN(y) {
		return
	}
	if x < b[0] {
		b[0] = x
	}
	if x > b[2] {
		b[2] = x
	}
	if y < b[1] {
		b[1] = y
	}
	if y > b[3] {
		b[3] = y
	}
}

func (b *box) intersects(o *box) bool {
	return b[0] <= o[2] && b[2] >= o[0] && b[1] <= o[3] && b[3] >= o[1]
}

// wkbBox returns the bounding box of a WKB value without building the
// geometry. The box is empty when the geometry has no points.
func wkbBox(b []byte) (box, error) {
	r := wkbReader{b: b}
	bb := emptyBox()
	err := r.extend(&bb, 0)
	return bb, err
}

func (r *wkbReader) extendPoints(bb *box, bo binary.ByteOrder, dims int) error {
	n, err := r.count(bo, 8*dims)
	if err != nil {
		return err
	}
	for i := 0; i < n; i++ {
		bb.add(math.Float64frombits(bo.Uint64(r.b[r.pos:])), math.Float64frombits(bo.Uint64(r.b[r.pos+8:])))
		r.pos += 8 * dims
	}
	return nil
}

func (r *wkbReader) extend(bb *box, depth int) error {
	if depth > wkbMaxDepth {
		return errors.New("geoparquet: wkb nested too deeply")
	}
	bo, typ, dims, err := r.header()
	if err != nil {
		return err
	}
	switch typ {
	case wkbPoint:
		x, y, err := r.point(bo, dims)
		if err != nil {
			return err
		}
		bb.add(x, y)
		return nil
	case wkbLineString:
		return r.extendPoints(bb, bo, dims)
	case wkbPolygon:
		n, err := r.count(bo, 4)
		if err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			if err := r.extendPoints(bb, bo, dims); err != nil {
				return err
			}
		}
		return nil
	default:
		n, err := r.count(bo, 5)
		if err != nil {
			return err
		}
		for i := 0; i < n; i++ {
			if err := r.extend(bb, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
}
