package geoparquet

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-spatial/geom"
	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/deprecated"
	"github.com/parquet-go/parquet-go/format"
)

// Layer is one Parquet file served as a layer.
type Layer struct {
	name     string
	path     string
	file     *parquet.File
	closer   io.Closer
	geomCol  *parquet.Column
	cover    []*parquet.Column // xmin, ymin, xmax, ymax, or nil
	idCol    *parquet.Column   // nil: the row number is the id
	fields   []field
	srid     uint64
	geomType geom.Geometry
	groups   []group
	// minPixels drops lines and polygons whose bounding box is smaller than
	// this many pixels (1/256 of the tile's width) at the tile's zoom.
	minPixels float64
	cache     *Cache
	// bounds is the extent of the data in the layer's CRS, or nil when the file does not give one
	bounds *box
	// deleted holds the rows of the file that a table format has deleted, ascending
	deleted []int64
	// idOffset is added to the row number to make the feature id
	idOffset int64
}

func (l *Layer) Name() string            { return l.name }
func (l *Layer) GeomType() geom.Geometry { return l.geomType }
func (l *Layer) SRID() uint64            { return l.srid }

// field is an attribute column that becomes a tag.
type field struct {
	name     string
	col      *parquet.Column
	typeName string // "String", "Number" or "Boolean", as the other providers name them
	conv     func(parquet.Value) any
}

// group is a row group and what is known about where its rows are.
type group struct {
	rg    parquet.RowGroup
	first int64 // number of rows in the groups before this one
	box   box
	known bool // box is set
}

// openLayer opens the file and reads what the footer says about it.
func openLayer(name, path, geomName, idName string, fieldNames []string, srid uint64, minPixels float64, cache *Cache) (*Layer, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := fh.Stat()
	if err != nil {
		fh.Close()
		return nil, err
	}
	l, err := newLayerOpts(path, fh, st.Size(), Options{Name: name, GeomField: geomName, IDField: idName, Fields: fieldNames, SRID: srid, MinPixels: minPixels, Cache: cache})
	if err != nil {
		fh.Close()
		return nil, err
	}
	l.closer = fh
	return l, nil
}

func newLayer(name, path string, r io.ReaderAt, size int64, geomName, idName string, fieldNames []string, srid uint64, minPixels float64, cache *Cache) (*Layer, error) {
	return newLayerOpts(path, r, size, Options{Name: name, GeomField: geomName, IDField: idName, Fields: fieldNames, SRID: srid, MinPixels: minPixels, Cache: cache})
}

func newLayerOpts(path string, r io.ReaderAt, size int64, o Options) (*Layer, error) {
	name, geomName, idName, fieldNames, srid, minPixels, cache := o.Name, o.GeomField, o.IDField, o.Fields, o.SRID, o.MinPixels, o.Cache
	if cache == nil {
		cache = newCache(0)
	}
	f, err := parquet.OpenFile(r, size, parquet.SkipBloomFilters(true))
	if err != nil {
		return nil, fmt.Errorf("opening parquet file: %w", err)
	}
	if o.IDFieldID > 0 {
		if c := columnByID(f.Root(), o.IDFieldID); c != nil {
			idName = c.Name()
		}
	}
	if o.GeomFieldID > 0 {
		if c := columnByID(f.Root(), o.GeomFieldID); c != nil {
			geomName = c.Name()
		}
	}
	d, err := describe(f, geomName)
	if err != nil {
		return nil, err
	}
	l := &Layer{
		name: name, path: path, file: f,
		geomCol: d.column, cover: d.cover,
		srid: d.srid, geomType: d.geomType,
		minPixels: minPixels, cache: cache,
		deleted: o.Deleted, idOffset: o.IDOffset,
	}
	if srid != 0 {
		l.srid = srid
	}
	switch l.srid {
	case 4326, 3857:
	case 0:
		return nil, fmt.Errorf("the coordinate reference system is not known (%s); set %q to 4326 or 3857", d.crsNote, ConfigKeySRID)
	default:
		return nil, fmt.Errorf("EPSG:%d is not supported; the data must be in EPSG:4326 or EPSG:3857", l.srid)
	}

	root := f.Root()
	if idName != "" {
		c := leaf(root, strings.Split(idName, ".")...)
		if c == nil {
			return nil, fmt.Errorf("id field %q is not a column of the file", idName)
		}
		if k := c.Type().Kind(); (k != parquet.Int32 && k != parquet.Int64) || c.MaxRepetitionLevel() != 0 {
			return nil, fmt.Errorf("id field %q is not an integer column", idName)
		}
		l.idCol = c
	}

	skip := map[*parquet.Column]bool{l.geomCol: true}
	if l.idCol != nil {
		skip[l.idCol] = true
	}
	for _, c := range l.cover {
		skip[c] = true
	}
	if o.Columns != nil {
		for _, ref := range o.Columns {
			var c *parquet.Column
			if ref.FieldID > 0 {
				c = columnByID(root, ref.FieldID)
			}
			if c == nil && ref.Source != "" {
				c = root.Column(ref.Source)
			}
			// A file written before the column was added does not have it; its rows go without the tag.
			if c == nil || skip[c] {
				continue
			}
			fd, ok := newField(c)
			if !ok && ref.Text && c.Leaf() && c.MaxRepetitionLevel() == 0 && c.Type().Kind() == parquet.ByteArray {
				// A writer may leave the string annotation off a column its catalog types as text.
				fd = field{col: c, typeName: "String", conv: func(v parquet.Value) any { return string(v.ByteArray()) }}
				ok = true
			}
			if !ok {
				continue
			}
			fd.name = ref.Name
			l.fields = append(l.fields, fd)
		}
	} else if fieldNames == nil {
		// every column that can be a tag
		eachLeaf(root, func(c *parquet.Column) {
			if skip[c] {
				return
			}
			if fd, ok := newField(c); ok {
				l.fields = append(l.fields, fd)
			}
		})
	} else {
		for _, n := range fieldNames {
			c := leaf(root, strings.Split(n, ".")...)
			if c == nil {
				return nil, fmt.Errorf("field %q is not a column of the file", n)
			}
			fd, ok := newField(c)
			if !ok {
				return nil, fmt.Errorf("field %q has a type that cannot be a tag (%s)", n, c.Type())
			}
			l.fields = append(l.fields, fd)
		}
	}

	var first int64
	meta := f.Metadata()
	for i, rg := range f.RowGroups() {
		g := group{rg: rg, first: first}
		first += rg.NumRows()
		if i < len(meta.RowGroups) {
			g.box, g.known = l.groupBox(&meta.RowGroups[i], rg)
		}
		l.groups = append(l.groups, g)
	}
	l.bounds = d.bounds
	if l.bounds != nil && (l.bounds.empty() || anyNaN(*l.bounds)) {
		l.bounds = nil
	}
	if l.bounds == nil && len(l.groups) > 0 {
		// the union of the row group boxes, when every group has one
		u := emptyBox()
		all := true
		for i := range l.groups {
			g := &l.groups[i]
			if !g.known {
				all = false
				break
			}
			u.add(g.box[0], g.box[1])
			u.add(g.box[2], g.box[3])
		}
		if all && !u.empty() {
			l.bounds = &u
		}
	}
	return l, nil
}

// eachLeaf visits the leaf columns in file order.
func eachLeaf(c *parquet.Column, fn func(*parquet.Column)) {
	if c.Leaf() {
		fn(c)
		return
	}
	for _, child := range c.Columns() {
		eachLeaf(child, fn)
	}
}

// newField says whether a column can be a tag and how its values convert.
func newField(c *parquet.Column) (field, bool) {
	if !c.Leaf() || c.MaxRepetitionLevel() != 0 {
		return field{}, false
	}
	fd := field{name: strings.Join(c.Path(), "."), col: c}
	typ := c.Type()
	var logical format.LogicalTypeValue
	if lt := typ.LogicalType(); lt != nil {
		logical = lt.Value
	}
	switch typ.Kind() {
	case parquet.Boolean:
		fd.typeName = "Boolean"
		fd.conv = func(v parquet.Value) any { return v.Boolean() }
	case parquet.Int32:
		fd.typeName = "Number"
		fd.conv = func(v parquet.Value) any { return int64(v.Int32()) }
		switch lt := logical.(type) {
		case *format.IntType:
			if !lt.IsSigned {
				fd.conv = func(v parquet.Value) any { return uint64(v.Uint32()) }
			}
		case *format.DateType:
			fd.typeName = "String"
			fd.conv = func(v parquet.Value) any {
				return time.Unix(int64(v.Int32())*86400, 0).UTC().Format("2006-01-02")
			}
		case *format.DecimalType:
			return field{}, false
		}
	case parquet.Int64:
		fd.typeName = "Number"
		fd.conv = func(v parquet.Value) any { return v.Int64() }
		switch lt := logical.(type) {
		case *format.IntType:
			if !lt.IsSigned {
				fd.conv = func(v parquet.Value) any { return v.Uint64() }
			}
		case *format.TimestampType:
			var unit time.Duration
			switch lt.Unit.Value.(type) {
			case *format.MilliSeconds:
				unit = time.Millisecond
			case *format.MicroSeconds:
				unit = time.Microsecond
			default:
				unit = time.Nanosecond
			}
			fd.typeName = "String"
			fd.conv = func(v parquet.Value) any {
				n := v.Int64()
				per := int64(time.Second / unit)
				sec, rem := n/per, n%per
				if rem < 0 {
					sec, rem = sec-1, rem+per
				}
				return time.Unix(sec, rem*int64(unit)).UTC().Format(time.RFC3339Nano)
			}
		case *format.DecimalType:
			return field{}, false
		}
	case parquet.Float:
		fd.typeName = "Number"
		fd.conv = func(v parquet.Value) any { return float64(v.Float()) }
	case parquet.Double:
		fd.typeName = "Number"
		fd.conv = func(v parquet.Value) any { return v.Double() }
	case parquet.ByteArray:
		text := false
		switch logical.(type) {
		case *format.StringType, *format.EnumType, *format.JsonType:
			text = true
		}
		if ct := typ.ConvertedType(); ct != nil {
			switch *ct {
			case deprecated.UTF8, deprecated.Enum, deprecated.Json:
				text = true
			}
		}
		if !text {
			return field{}, false
		}
		fd.typeName = "String"
		fd.conv = func(v parquet.Value) any { return string(v.ByteArray()) }
	default:
		return field{}, false
	}
	return fd, true
}

// groupBox takes a row group's bounding box from the footer: the geospatial
// statistics of a GEOMETRY or GEOGRAPHY column, or else the minimum and maximum
// of the bounding box columns.
func (l *Layer) groupBox(meta *format.RowGroup, rg parquet.RowGroup) (box, bool) {
	if i := l.geomCol.Index(); i >= 0 && i < len(meta.Columns) {
		gs := &meta.Columns[i].MetaData.GeospatialStatistics
		b := box{gs.BBox.XMin, gs.BBox.YMin, gs.BBox.XMax, gs.BBox.YMax}
		set := len(gs.GeoSpatialTypes) > 0 || b != (box{})
		// A GEOGRAPHY box that crosses the antimeridian has xmin > xmax; read such a group always.
		if set && !b.empty() && !anyNaN(b) {
			return b, true
		}
	}
	if l.cover == nil {
		return box{}, false
	}
	chunks := rg.ColumnChunks()
	var b box
	for k, c := range l.cover {
		i := c.Index()
		if i < 0 || i >= len(chunks) {
			return box{}, false
		}
		bounded, isBounded := chunks[i].(interface {
			Bounds() (min, max parquet.Value, ok bool)
		})
		if !isBounded {
			return box{}, false
		}
		lo, hi, ok := bounded.Bounds()
		if !ok {
			return box{}, false
		}
		if k < 2 {
			b[k] = asFloat(lo)
		} else {
			b[k] = asFloat(hi)
		}
	}
	if b.empty() || anyNaN(b) {
		return box{}, false
	}
	return b, true
}

func anyNaN(b box) bool {
	return math.IsNaN(b[0]) || math.IsNaN(b[1]) || math.IsNaN(b[2]) || math.IsNaN(b[3])
}

func asFloat(v parquet.Value) float64 {
	switch v.Kind() {
	case parquet.Float:
		return float64(v.Float())
	case parquet.Double:
		return v.Double()
	}
	return math.NaN()
}

// down32 and up32 convert to float32, rounding away from the value so that a
// stored box never shrinks.
func down32(x float64) float32 {
	f := float32(x)
	if float64(f) > x {
		f = math.Nextafter32(f, float32(math.Inf(-1)))
	}
	return f
}

func up32(x float64) float32 {
	f := float32(x)
	if float64(f) < x {
		f = math.Nextafter32(f, float32(math.Inf(1)))
	}
	return f
}

// rowBoxes returns the bounding box of every row of a group as xmin, ymin,
// xmax, ymax in float32, four values a row. A row without a geometry has NaN.
// The boxes come from the bounding box columns when the file has them, and
// from the geometries otherwise. They are kept in the provider's cache.
func (l *Layer) rowBoxes(ctx context.Context, gi int) ([]float32, error) {
	return l.cache.get(cacheKey{l, gi}, func() ([]float32, error) {
		g := &l.groups[gi]
		n := g.rg.NumRows()
		out := make([]float32, 4*n)
		chunks := g.rg.ColumnChunks()
		if l.cover != nil {
			for k, c := range l.cover {
				k := k
				err := scanRows(ctx, chunks[c.Index()], func(row int64, v parquet.Value) error {
					if row >= n {
						return nil
					}
					x := math.NaN()
					if !v.IsNull() {
						x = asFloat(v)
					}
					if k < 2 {
						out[4*row+int64(k)] = down32(x)
					} else {
						out[4*row+int64(k)] = up32(x)
					}
					return nil
				})
				if err != nil {
					return nil, err
				}
			}
			return out, nil
		}
		nan := float32(math.NaN())
		err := scanRows(ctx, chunks[l.geomCol.Index()], func(row int64, v parquet.Value) error {
			if row >= n {
				return nil
			}
			o := out[4*row : 4*row+4]
			o[0], o[1], o[2], o[3] = nan, nan, nan, nan
			if v.IsNull() {
				return nil
			}
			b, err := wkbBox(v.ByteArray())
			if err != nil || b.empty() {
				// A geometry that cannot be read is reported when a tile asks for it; here it has no box.
				if err != nil {
					// keep it findable: give it the whole plane so the tile read reports the error
					o[0], o[1] = float32(math.Inf(-1)), float32(math.Inf(-1))
					o[2], o[3] = float32(math.Inf(1)), float32(math.Inf(1))
				}
				return nil
			}
			o[0], o[1], o[2], o[3] = down32(b[0]), down32(b[1]), up32(b[2]), up32(b[3])
			return nil
		})
		if err != nil {
			return nil, err
		}
		return out, nil
	})
}

// valueBuf is a pool of buffers for reading values out of pages.
var valueBuf = sync.Pool{New: func() any { b := make([]parquet.Value, 1024); return &b }}

// scanRows calls fn with every row's value of a column chunk, in order.
func scanRows(ctx context.Context, chunk parquet.ColumnChunk, fn func(row int64, v parquet.Value) error) error {
	pages := chunk.Pages()
	defer pages.Close()
	bp := valueBuf.Get().(*[]parquet.Value)
	defer valueBuf.Put(bp)
	buf := *bp
	var row int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := pages.ReadPage()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		vr := page.Values()
		for {
			m, rerr := vr.ReadValues(buf)
			for j := 0; j < m; j++ {
				if err := fn(row, buf[j]); err != nil {
					parquet.Release(page)
					return err
				}
				row++
			}
			if rerr == io.EOF || (rerr == nil && m == 0) {
				break
			}
			if rerr != nil {
				parquet.Release(page)
				return rerr
			}
		}
		parquet.Release(page)
	}
}

// readRows calls fn with the value of each of the given rows of a column chunk.
// rows are row numbers within the row group, ascending. With an offset index
// only the pages that hold a wanted row are read.
func readRows(ctx context.Context, chunk parquet.ColumnChunk, rows []int64, fn func(k int, v parquet.Value) error) error {
	if len(rows) == 0 {
		return nil
	}
	pages := chunk.Pages()
	defer pages.Close()
	var oi parquet.OffsetIndex
	if x, err := chunk.OffsetIndex(); err == nil && x != nil && x.NumPages() > 0 {
		oi = x
	}
	bp := valueBuf.Get().(*[]parquet.Value)
	defer valueBuf.Put(bp)
	buf := *bp

	var pos int64 // the first row of the page the next read returns
	k := 0
	for k < len(rows) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if oi != nil {
			want := rows[k]
			p := sort.Search(oi.NumPages(), func(i int) bool { return oi.FirstRowIndex(i) > want }) - 1
			if p < 0 {
				return fmt.Errorf("row %d is before the first page", want)
			}
			if start := oi.FirstRowIndex(p); start != pos {
				if err := pages.SeekToRow(start); err != nil {
					return err
				}
				pos = start
			}
		}
		page, err := pages.ReadPage()
		if err == io.EOF {
			return fmt.Errorf("row %d is past the end of the column", rows[k])
		}
		if err != nil {
			return err
		}
		end := pos + page.NumRows()
		if rows[k] < end {
			vr := page.Values()
			row := pos
			for k < len(rows) && rows[k] < end {
				m, rerr := vr.ReadValues(buf)
				for j := 0; j < m; j++ {
					if k < len(rows) && rows[k] == row {
						if err := fn(k, buf[j]); err != nil {
							parquet.Release(page)
							return err
						}
						k++
					}
					row++
				}
				if rerr == io.EOF || (rerr == nil && m == 0) {
					break
				}
				if rerr != nil {
					parquet.Release(page)
					return rerr
				}
			}
			// rows the page should have held but did not
			for k < len(rows) && rows[k] < end {
				k++
			}
		}
		parquet.Release(page)
		pos = end
	}
	return nil
}

// cacheKey names the row boxes of one row group of one layer.
type cacheKey struct {
	layer *Layer
	group int
}

type cacheEntry struct {
	once  sync.Once
	boxes []float32
	err   error
	used  int64
	size  int64
}

// Cache keeps row boxes up to a number of bytes, dropping the least recently
// used first.
type Cache struct {
	mu   sync.Mutex
	max  int64
	held int64
	tick int64
	m    map[cacheKey]*cacheEntry
}

func newCache(max int64) *Cache {
	return &Cache{max: max, m: map[cacheKey]*cacheEntry{}}
}

func (c *Cache) get(key cacheKey, load func() ([]float32, error)) ([]float32, error) {
	c.mu.Lock()
	e := c.m[key]
	if e == nil {
		e = &cacheEntry{}
		c.m[key] = e
	}
	c.tick++
	e.used = c.tick
	c.mu.Unlock()

	e.once.Do(func() {
		e.boxes, e.err = load()
		c.mu.Lock()
		defer c.mu.Unlock()
		if e.err != nil {
			if c.m[key] == e {
				delete(c.m, key)
			}
			return
		}
		e.size = int64(len(e.boxes)) * 4
		c.held += e.size
		for c.held > c.max {
			var oldKey cacheKey
			var old *cacheEntry
			for k, x := range c.m {
				if x == e || x.size == 0 {
					continue
				}
				if old == nil || x.used < old.used {
					oldKey, old = k, x
				}
			}
			if old == nil {
				break
			}
			delete(c.m, oldKey)
			c.held -= old.size
		}
	})
	return e.boxes, e.err
}
