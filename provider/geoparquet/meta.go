package geoparquet

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/go-spatial/geom"
	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/format"
)

// geoMetadata is the "geo" entry of the file's key value metadata, as GeoParquet
// 1.0, 1.1 and 2.0 define it.
type geoMetadata struct {
	Version       string               `json:"version"`
	PrimaryColumn string               `json:"primary_column"`
	Columns       map[string]geoColumn `json:"columns"`
}

type geoColumn struct {
	Encoding      string          `json:"encoding"`
	GeometryTypes []string        `json:"geometry_types"`
	CRS           json.RawMessage `json:"crs"`
	BBox          []float64       `json:"bbox"`
	Covering      *struct {
		BBox *struct {
			XMin []string `json:"xmin"`
			YMin []string `json:"ymin"`
			XMax []string `json:"xmax"`
			YMax []string `json:"ymax"`
		} `json:"bbox"`
	} `json:"covering"`
}

// described is what the file says about the geometry column of a layer.
type described struct {
	column   *parquet.Column
	srid     uint64 // 0 when the file does not say, or says something this cannot resolve
	crsNote  string // what the file gave for the CRS, for error messages
	geomType geom.Geometry
	// bounds is the extent the file states for the column, or nil
	bounds *box
	// cover holds the leaf columns for xmin, ymin, xmax and ymax, or nil
	cover []*parquet.Column
}

// leaf finds a leaf column by its path.
func leaf(root *parquet.Column, path ...string) *parquet.Column {
	c := root
	for _, name := range path {
		if c = c.Column(name); c == nil {
			return nil
		}
	}
	if !c.Leaf() {
		return nil
	}
	return c
}

// isNativeGeo reports whether a column has the Parquet GEOMETRY or GEOGRAPHY
// logical type, and its CRS string.
func isNativeGeo(c *parquet.Column) (crs string, ok bool) {
	if !c.Leaf() {
		return "", false
	}
	lt := c.Type().LogicalType()
	if lt == nil {
		return "", false
	}
	switch v := lt.Value.(type) {
	case *format.GeometryType:
		return v.CRS, true
	case *format.GeographyType:
		return v.CRS, true
	}
	return "", false
}

// describe works out the geometry column, its CRS and its bounding box columns.
// name is the geometry column the config asked for, or empty.
func describe(f *parquet.File, name string) (*described, error) {
	root := f.Root()
	var meta geoMetadata
	hasMeta := false
	if raw, ok := f.Lookup("geo"); ok {
		if err := json.Unmarshal([]byte(raw), &meta); err != nil {
			return nil, fmt.Errorf("the \"geo\" metadata is not valid JSON: %w", err)
		}
		hasMeta = true
	}

	if name == "" {
		name = meta.PrimaryColumn
	}
	if name == "" {
		// A file with native geometry types and no "geo" metadata: take the first such column.
		for _, c := range root.Columns() {
			if _, ok := isNativeGeo(c); ok {
				name = c.Name()
				break
			}
		}
	}
	if name == "" {
		return nil, fmt.Errorf("no geometry column: the file has no \"geo\" metadata and no GEOMETRY or GEOGRAPHY column; set %q", ConfigKeyGeomField)
	}

	d := &described{column: leaf(root, name)}
	if d.column == nil {
		return nil, fmt.Errorf("geometry column %q is not a column of the file", name)
	}
	if d.column.Type().Kind() != parquet.ByteArray {
		return nil, fmt.Errorf("geometry column %q is not a byte array", name)
	}
	if d.column.MaxRepetitionLevel() != 0 {
		return nil, fmt.Errorf("geometry column %q is repeated", name)
	}

	nativeCRS, native := isNativeGeo(d.column)
	col, inMeta := meta.Columns[name]
	switch {
	case inMeta:
		if enc := col.Encoding; enc != "" && !strings.EqualFold(enc, "WKB") {
			return nil, fmt.Errorf("geometry column %q uses the %q encoding; only WKB is read", name, enc)
		}
		d.srid, d.crsNote = sridFromJSON(col.CRS)
		d.geomType = geomTypeOf(col.GeometryTypes)
		switch len(col.BBox) {
		case 4:
			d.bounds = &box{col.BBox[0], col.BBox[1], col.BBox[2], col.BBox[3]}
		case 6: // with Z: xmin, ymin, zmin, xmax, ymax, zmax
			d.bounds = &box{col.BBox[0], col.BBox[1], col.BBox[3], col.BBox[4]}
		}
		if b := col.Covering; b != nil && b.BBox != nil {
			cols := []*parquet.Column{
				leaf(root, b.BBox.XMin...), leaf(root, b.BBox.YMin...),
				leaf(root, b.BBox.XMax...), leaf(root, b.BBox.YMax...),
			}
			if usableCover(cols) {
				d.cover = cols
			}
		}
	case native:
		d.srid, d.crsNote = sridFromString(f, nativeCRS)
	case hasMeta:
		return nil, fmt.Errorf("geometry column %q is not described in the \"geo\" metadata", name)
	default:
		// A plain byte array column the config named. Treat it as WKB in an unknown CRS.
		d.crsNote = "no CRS given"
	}

	if d.cover == nil {
		// Files written before GeoParquet 1.1 (older Overture releases among them) often carry a
		// "bbox" struct without declaring it.
		cols := []*parquet.Column{
			leaf(root, "bbox", "xmin"), leaf(root, "bbox", "ymin"),
			leaf(root, "bbox", "xmax"), leaf(root, "bbox", "ymax"),
		}
		if usableCover(cols) {
			d.cover = cols
		}
	}
	return d, nil
}

func usableCover(cols []*parquet.Column) bool {
	for _, c := range cols {
		if c == nil || c.MaxRepetitionLevel() != 0 {
			return false
		}
		if k := c.Type().Kind(); k != parquet.Float && k != parquet.Double {
			return false
		}
	}
	return true
}

// sridFromJSON resolves the "crs" member of the "geo" metadata. A missing member
// means OGC:CRS84. An explicit null means the CRS is unknown.
func sridFromJSON(raw json.RawMessage) (uint64, string) {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return 4326, "OGC:CRS84"
	}
	if s == "null" {
		return 0, "crs is null (unknown)"
	}
	var doc struct {
		Name string `json:"name"`
		ID   *struct {
			Authority string          `json:"authority"`
			Code      json.RawMessage `json:"code"`
		} `json:"id"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		// Some writers store a string such as "EPSG:4326".
		var str string
		if json.Unmarshal(raw, &str) == nil {
			return sridFromCode(str)
		}
		return 0, "crs is not PROJJSON"
	}
	if doc.ID != nil {
		code := strings.Trim(string(doc.ID.Code), `"`)
		return sridFromCode(doc.ID.Authority + ":" + code)
	}
	switch strings.ToUpper(strings.TrimSpace(doc.Name)) {
	case "WGS 84", "WGS 84 (CRS84)", "WGS84":
		return 4326, doc.Name
	case "WGS 84 / PSEUDO-MERCATOR":
		return 3857, doc.Name
	}
	return 0, fmt.Sprintf("crs %q has no id", doc.Name)
}

// sridFromString resolves the crs property of a Parquet GEOMETRY or GEOGRAPHY
// type: empty for OGC:CRS84, "srid:N", "projjson:KEY" naming a metadata entry,
// or an authority code.
func sridFromString(f *parquet.File, crs string) (uint64, string) {
	crs = strings.TrimSpace(crs)
	switch {
	case crs == "":
		return 4326, "OGC:CRS84"
	case strings.HasPrefix(strings.ToLower(crs), "srid:"):
		n, err := strconv.ParseUint(strings.TrimSpace(crs[5:]), 10, 32)
		if err != nil {
			return 0, crs
		}
		return n, crs
	case strings.HasPrefix(strings.ToLower(crs), "projjson:"):
		if raw, ok := f.Lookup(strings.TrimSpace(crs[9:])); ok {
			return sridFromJSON(json.RawMessage(raw))
		}
		return 0, crs
	case strings.HasPrefix(crs, "{"):
		return sridFromJSON(json.RawMessage(crs))
	}
	return sridFromCode(crs)
}

func sridFromCode(code string) (uint64, string) {
	up := strings.ToUpper(strings.TrimSpace(code))
	switch up {
	case "OGC:CRS84", "OGC:CRS83", "CRS84", "CRS:84":
		// CRS83 (NAD83) is within about two metres of WGS 84, which is below what a tile shows.
		return 4326, code
	}
	if rest, ok := strings.CutPrefix(up, "EPSG:"); ok {
		if n, err := strconv.ParseUint(rest, 10, 32); err == nil {
			return n, code
		}
	}
	return 0, code
}

// geomTypeOf maps the GeoParquet geometry_types list to a geometry, or nil when
// the column mixes types or does not say.
func geomTypeOf(types []string) geom.Geometry {
	var base string
	multi := false
	for _, t := range types {
		t = strings.TrimSuffix(strings.TrimSpace(t), " Z")
		if rest, ok := strings.CutPrefix(t, "Multi"); ok {
			t, multi = rest, true
		}
		if base != "" && base != t {
			return nil
		}
		base = t
	}
	switch base {
	case "Point":
		if multi {
			return geom.MultiPoint{}
		}
		return geom.Point{}
	case "LineString":
		if multi {
			return geom.MultiLineString{}
		}
		return geom.LineString{}
	case "Polygon":
		if multi {
			return geom.MultiPolygon{}
		}
		return geom.Polygon{}
	}
	return nil
}
