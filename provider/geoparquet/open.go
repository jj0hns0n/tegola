package geoparquet

import (
	"context"
	"errors"
	"io"
	"os"
	"sort"

	"github.com/go-spatial/geom"
	"github.com/parquet-go/parquet-go"
)

// Options say how a file is opened as a layer. The zero value takes everything
// from the file, as a layer with only a filepath does.
type Options struct {
	Name      string
	GeomField string   // the file's primary geometry column when empty
	IDField   string   // the row number is the id when empty
	Fields    []string // every column that can be a tag when nil
	SRID      uint64   // from the file when 0
	MinPixels float64
	// Cache holds the row bounding boxes; share one between the files of a provider.
	Cache *Cache

	// The rest is for a table format (DuckLake) whose catalog describes the
	// columns and the deleted rows of each file.

	// GeomFieldID is the Parquet field id of the geometry column. It is used when
	// the file has a column with that id, and GeomField otherwise.
	GeomFieldID int
	// IDFieldID is the Parquet field id of the id column, used like GeomFieldID.
	IDFieldID int
	// Columns, when not nil, are the tags to read, in place of Fields. A column
	// the file does not have is left out.
	Columns []Column
	// Deleted are the rows of the file to leave out, in ascending order.
	Deleted []int64
	// IDOffset is added to the row number to make the feature id.
	IDOffset int64
}

// Column is a tag whose column is found by Parquet field id, so that a column
// renamed in the catalog is still found in files written under its old name.
type Column struct {
	FieldID int    // 0: find the column by Source
	Source  string // the column's name in the file, used when no column has FieldID
	Name    string // the tag's name
	Text    bool   // the catalog says the column is text
}

// NewCache returns a cache that holds up to max bytes of row bounding boxes.
func NewCache(max int64) *Cache { return newCache(max) }

// Open opens a Parquet file on disk as a layer.
func Open(path string, o Options) (*Layer, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := fh.Stat()
	if err != nil {
		fh.Close()
		return nil, err
	}
	l, err := newLayerOpts(path, fh, st.Size(), o)
	if err != nil {
		fh.Close()
		return nil, err
	}
	l.closer = fh
	return l, nil
}

// OpenReader opens a Parquet file of the given size as a layer. name is used in
// messages. The reader is not closed by Close unless it is an io.Closer.
func OpenReader(name string, r io.ReaderAt, size int64, o Options) (*Layer, error) {
	l, err := newLayerOpts(name, r, size, o)
	if err != nil {
		return nil, err
	}
	if c, ok := r.(io.Closer); ok {
		l.closer = c
	}
	return l, nil
}

// Close closes the layer's file.
func (l *Layer) Close() { l.close() }

// NumRows is the number of rows in the file, deleted ones included.
func (l *Layer) NumRows() int64 { return l.file.NumRows() }

// columnByID finds a top level column by its Parquet field id.
func columnByID(root *parquet.Column, id int) *parquet.Column {
	for _, c := range root.Columns() {
		if c.ID() == id {
			return c
		}
	}
	return nil
}

// dropDeleted removes from rows (row numbers within a row group that starts at
// first) those the deleted list names.
func dropDeleted(rows []int64, first int64, deleted []int64) []int64 {
	if len(deleted) == 0 || len(rows) == 0 {
		return rows
	}
	i := sort.Search(len(deleted), func(i int) bool { return deleted[i] >= first+rows[0] })
	out := rows[:0]
	for _, r := range rows {
		abs := first + r
		for i < len(deleted) && deleted[i] < abs {
			i++
		}
		if i < len(deleted) && deleted[i] == abs {
			continue
		}
		out = append(out, r)
	}
	return out
}

// ReadDeletes reads a positional delete file: the "pos" column of a Parquet
// file, as DuckLake and Iceberg write them. The result is ascending.
func ReadDeletes(r io.ReaderAt, size int64) ([]int64, error) {
	f, err := parquet.OpenFile(r, size, parquet.SkipBloomFilters(true))
	if err != nil {
		return nil, err
	}
	c := f.Root().Column("pos")
	if c == nil || !c.Leaf() || c.Type().Kind() != parquet.Int64 {
		return nil, errNoPos
	}
	out := make([]int64, 0, f.NumRows())
	for _, rg := range f.RowGroups() {
		err := scanRows(bg, rg.ColumnChunks()[c.Index()], func(_ int64, v parquet.Value) error {
			if !v.IsNull() {
				out = append(out, v.Int64())
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

var (
	bg       = context.Background()
	errNoPos = errors.New("the delete file has no int64 \"pos\" column")
)

// DecodeWKB reads a geometry from well known binary: ISO or EWKB, either byte
// order, with Z and M dropped. Other providers that are handed WKB use it.
func DecodeWKB(b []byte) (geom.Geometry, error) { return decodeWKB(b) }

// WKBExtent returns the bounding box of a WKB geometry as xmin, ymin, xmax,
// ymax, without building the geometry. ok is false for an empty geometry.
func WKBExtent(b []byte) (ext [4]float64, ok bool, err error) {
	bx, err := wkbBox(b)
	if err != nil || bx.empty() {
		return ext, false, err
	}
	return [4]float64(bx), true, nil
}
