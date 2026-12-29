package geoparquet

import (
	"math"

	"github.com/go-spatial/geom"

	"github.com/go-spatial/tegola"
	"github.com/go-spatial/tegola/basic"
)

// FileInfo is what a file's footer says about its layer.
type FileInfo struct {
	Rows      int64
	RowGroups int
	SRID      uint64
	// GeomType is nil when the column mixes geometry types or does not say.
	GeomType geom.Geometry
	// Bounds is the extent of the data in EPSG:4326, or nil when the file does not give one.
	Bounds *geom.Extent
	// Fields are the columns that become tags by default.
	Fields []string
}

// Inspect opens a file with the default settings and reports what it holds,
// without reading any rows. It returns the same errors a layer of the file
// would give at start up.
func Inspect(path string) (*FileInfo, error) {
	l, err := openLayer("", path, "", "", nil, 0, 0, newBoxCache(0))
	if err != nil {
		return nil, err
	}
	defer l.close()
	info := &FileInfo{
		Rows:      l.file.NumRows(),
		RowGroups: len(l.groups),
		SRID:      l.srid,
		GeomType:  l.geomType,
	}
	for _, f := range l.fields {
		info.Fields = append(info.Fields, f.name)
	}
	if l.bounds != nil {
		b := *l.bounds
		if l.srid == tegola.WebMercator {
			lo, err1 := basic.FromWebMercator(tegola.WGS84, geom.Point{b[0], b[1]})
			hi, err2 := basic.FromWebMercator(tegola.WGS84, geom.Point{b[2], b[3]})
			if err1 != nil || err2 != nil {
				return info, nil
			}
			p0, p1 := lo.(geom.Point), hi.(geom.Point)
			b = box{p0[0], p0[1], p1[0], p1[1]}
		}
		b[0], b[2] = math.Max(b[0], -180), math.Min(b[2], 180)
		b[1], b[3] = math.Max(b[1], -85.0511), math.Min(b[3], 85.0511)
		if !b.empty() {
			info.Bounds = &geom.Extent{b[0], b[1], b[2], b[3]}
		}
	}
	return info, nil
}
