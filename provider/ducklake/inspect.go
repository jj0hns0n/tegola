package ducklake

import (
	"math"

	"github.com/go-spatial/geom"
)

// LayerInfo is what the catalog says about a table that can be a layer.
type LayerInfo struct {
	Name   string // the layer name the provider gives the table by default
	Table  string // schema.table
	Rows   int64  // rows in files, before deletes
	Files  int
	Fields []string
	// GeomType is nil when the column mixes geometry types or the catalog does not say.
	GeomType geom.Geometry
	// Bounds is the extent in the catalog's statistics, taken as EPSG:4326, or nil.
	Bounds *geom.Extent
	// Inlined is the number of rows held in the catalog, which are not served.
	Inlined int64
}

// Info is what a catalog holds at its newest snapshot.
type Info struct {
	Snapshot int64
	DataPath string
	Tables   int // every table, with or without a geometry column
	Layers   []LayerInfo
}

// Inspect reads a catalog and lists the layers a provider with no layers of its
// own would serve. No data file is opened.
func Inspect(catalog string) (*Info, error) {
	lk, err := readLake(catalog, "", "")
	if err != nil {
		return nil, err
	}
	info := &Info{Snapshot: lk.snapshot, DataPath: lk.dataPath, Tables: len(lk.tables)}
	for _, pick := range defaultLayers(lk) {
		l, err := newLayer(pick.name, pick.table, settings{}, nil)
		if err != nil {
			continue
		}
		li := LayerInfo{Name: l.name, Table: l.table.schema + "." + l.table.name, Files: len(l.files), GeomType: l.geomType, Inlined: l.table.inlined}
		for _, f := range l.files {
			li.Rows += f.df.rows
		}
		for _, c := range l.tags {
			li.Fields = append(li.Fields, c.name)
		}
		if s, ok := l.table.stats[l.geomCol.id]; ok && s.known {
			b := s.box
			b[0], b[2] = math.Max(b[0], -180), math.Min(b[2], 180)
			b[1], b[3] = math.Max(b[1], -85.0511), math.Min(b[3], 85.0511)
			if b[0] <= b[2] && b[1] <= b[3] {
				li.Bounds = &geom.Extent{b[0], b[1], b[2], b[3]}
			}
		}
		info.Layers = append(info.Layers, li)
	}
	return info, nil
}
