package geoparquet

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/go-spatial/geom"
	"github.com/parquet-go/parquet-go"

	"github.com/go-spatial/tegola/dict"
	"github.com/go-spatial/tegola/provider"
)

// The test files are written by the tests, so the repository carries no binary fixtures.

func wkbHeader(buf *bytes.Buffer, typ uint32) {
	buf.WriteByte(1)
	binary.Write(buf, binary.LittleEndian, typ)
}

func wkbPointLE(x, y float64) []byte {
	var buf bytes.Buffer
	wkbHeader(&buf, wkbPoint)
	binary.Write(&buf, binary.LittleEndian, [2]float64{x, y})
	return buf.Bytes()
}

func wkbLineLE(pts ...[2]float64) []byte {
	var buf bytes.Buffer
	wkbHeader(&buf, wkbLineString)
	binary.Write(&buf, binary.LittleEndian, uint32(len(pts)))
	binary.Write(&buf, binary.LittleEndian, pts)
	return buf.Bytes()
}

func wkbSquareLE(x, y, size float64) []byte {
	var buf bytes.Buffer
	wkbHeader(&buf, wkbPolygon)
	binary.Write(&buf, binary.LittleEndian, uint32(1))
	ring := [][2]float64{{x, y}, {x + size, y}, {x + size, y + size}, {x, y + size}, {x, y}}
	binary.Write(&buf, binary.LittleEndian, uint32(len(ring)))
	binary.Write(&buf, binary.LittleEndian, ring)
	return buf.Bytes()
}

type bboxCol struct {
	XMin float32 `parquet:"xmin"`
	YMin float32 `parquet:"ymin"`
	XMax float32 `parquet:"xmax"`
	YMax float32 `parquet:"ymax"`
}

type namesCol struct {
	Primary *string `parquet:"primary,optional"`
}

// coveredRow is a row of a GeoParquet 1.1 file with a bbox covering.
type coveredRow struct {
	FID      int64    `parquet:"fid"`
	Class    string   `parquet:"class,dict"`
	Height   *float64 `parquet:"height,optional"`
	Names    namesCol `parquet:"names"`
	Alt      []string `parquet:"alt,list"`
	Flag     bool     `parquet:"flag"`
	Geometry []byte   `parquet:"geometry,optional"`
	BBox     bboxCol  `parquet:"bbox"`
}

// plainRow is a row of a GeoParquet 1.0 file: no bounding box columns.
type plainRow struct {
	FID      int64  `parquet:"fid"`
	Kind     string `parquet:"kind"`
	Geometry []byte `parquet:"geometry,optional"`
}

// nativeRow is a row of a file with the Parquet GEOMETRY type and no "geo" metadata.
type nativeRow struct {
	FID  int64  `parquet:"fid"`
	Name string `parquet:"name"`
	Geom []byte `parquet:"geom,geometry"`
}

const geoCovered = `{"version":"1.1.0","primary_column":"geometry","columns":{"geometry":{"encoding":"WKB","geometry_types":["Point"],
"covering":{"bbox":{"xmin":["bbox","xmin"],"ymin":["bbox","ymin"],"xmax":["bbox","xmax"],"ymax":["bbox","ymax"]}}}}}`

const geoPlain = `{"version":"1.0.0","primary_column":"geometry","columns":{"geometry":{"encoding":"WKB","geometry_types":["Polygon","LineString"],
"crs":{"type":"GeographicCRS","name":"WGS 84","id":{"authority":"EPSG","code":4326}}}}}`

func writeFile[T any](t testing.TB, name string, rows []T, opts ...parquet.WriterOption) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	fh, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := parquet.NewGenericWriter[T](fh, opts...)
	if _, err := w.Write(rows); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := fh.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// gridPoint places row i on a 100 by 50 grid over the world, in row major order, so
// that consecutive rows (and so row groups) are near each other.
func gridPoint(i int) (x, y float64) {
	return -178.2 + 3.6*float64(i%100), -88.2 + 3.6*float64(i/100)
}

func coveredRows(n int) []coveredRow {
	rows := make([]coveredRow, n)
	for i := range rows {
		x, y := gridPoint(i)
		r := coveredRow{FID: int64(1000 + i), Class: []string{"a", "b", "c"}[i%3], Flag: i%2 == 0, Alt: []string{"x", "y"}}
		if i%4 != 0 {
			h := float64(i) / 2
			r.Height = &h
		}
		if i%5 != 0 {
			s := fmt.Sprintf("name %d", i)
			r.Names.Primary = &s
		}
		if i%97 == 13 {
			// a row without a geometry
			nan := float32(math.NaN())
			r.BBox = bboxCol{nan, nan, nan, nan}
		} else {
			r.Geometry = wkbPointLE(x, y)
			r.BBox = bboxCol{down32(x), down32(y), up32(x), up32(y)}
		}
		rows[i] = r
	}
	return rows
}

func newProvider(t testing.TB, layers ...map[string]interface{}) *Provider {
	t.Helper()
	ls := make([]map[string]interface{}, len(layers))
	copy(ls, layers)
	p, err := NewTileProvider(dict.Dict{ConfigKeyLayers: ls}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(Cleanup)
	return p.(*Provider)
}

func tileFeatures(t testing.TB, p *Provider, layer string, z, x, y uint) []provider.Feature {
	t.Helper()
	var out []provider.Feature
	tile := provider.NewTile(slippyZoom(z), x, y, 64, 3857)
	err := p.TileFeatures(context.Background(), layer, tile, nil, func(f *provider.Feature) error {
		out = append(out, *f)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func ids(fs []provider.Feature) []uint64 {
	out := make([]uint64, len(fs))
	for i := range fs {
		out[i] = fs[i].ID
	}
	return out
}

func TestCoveredFile(t *testing.T) {
	const n = 5000
	rows := coveredRows(n)
	path := writeFile(t, "covered.parquet", rows,
		parquet.KeyValueMetadata("geo", geoCovered),
		parquet.MaxRowsPerRowGroup(500),
		parquet.PageBufferSize(2048),
	)
	p := newProvider(t, map[string]interface{}{
		ConfigKeyLayerName: "pts", ConfigKeyFilePath: path, ConfigKeyGeomIDField: "fid",
	})
	l := p.layers["pts"]

	if l.srid != 4326 {
		t.Errorf("srid: got %d, want 4326", l.srid)
	}
	if _, ok := l.geomType.(geom.Point); !ok {
		t.Errorf("geometry type: got %T, want geom.Point", l.geomType)
	}
	if l.cover == nil {
		t.Fatal("the bbox covering was not found")
	}
	if len(l.groups) != 10 {
		t.Fatalf("row groups: got %d, want 10", len(l.groups))
	}
	for i, g := range l.groups {
		if !g.known {
			t.Errorf("row group %d has no box from the footer", i)
		}
	}

	fields, err := p.LayerFields(context.Background(), "pts")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"class": "String", "height": "Number", "names.primary": "String", "flag": "Boolean"}
	if fmt.Sprint(fields) != fmt.Sprint(want) {
		t.Errorf("fields: got %v, want %v", fields, want)
	}

	// every tile of a few zooms, against a plain scan of the rows
	for _, z := range []uint{0, 2, 4, 5} {
		side := uint(1) << z
		total := 0
		for x := uint(0); x < side; x++ {
			for y := uint(0); y < side; y++ {
				tile := provider.NewTile(slippyZoom(z), x, y, 64, 3857)
				ext, err := l.extent(tile.BufferedExtent())
				if err != nil {
					t.Fatal(err)
				}
				var wantIDs []uint64
				for i := range rows {
					if rows[i].Geometry == nil {
						continue
					}
					px, py := gridPoint(i)
					if px >= ext[0] && px <= ext[2] && py >= ext[1] && py <= ext[3] {
						wantIDs = append(wantIDs, uint64(rows[i].FID))
					}
				}
				got := tileFeatures(t, p, "pts", z, x, y)
				if fmt.Sprint(ids(got)) != fmt.Sprint(wantIDs) {
					t.Fatalf("tile %d/%d/%d: got %d features %v, want %d %v", z, x, y, len(got), ids(got), len(wantIDs), wantIDs)
				}
				total += len(got)
				for _, f := range got {
					i := int(f.ID - 1000)
					r := rows[i]
					px, py := gridPoint(i)
					if pt, ok := f.Geometry.(geom.Point); !ok || pt[0] != px || pt[1] != py {
						t.Fatalf("feature %d: geometry %v, want point %v %v", f.ID, f.Geometry, px, py)
					}
					if f.SRID != 4326 {
						t.Fatalf("feature %d: srid %d", f.ID, f.SRID)
					}
					if f.Tags["class"] != r.Class || f.Tags["flag"] != r.Flag {
						t.Fatalf("feature %d: tags %v, want class %q flag %v", f.ID, f.Tags, r.Class, r.Flag)
					}
					if h, ok := f.Tags["height"]; ok != (r.Height != nil) || (ok && h != *r.Height) {
						t.Fatalf("feature %d: height %v, want %v", f.ID, h, r.Height)
					}
					if s, ok := f.Tags["names.primary"]; ok != (r.Names.Primary != nil) || (ok && s != *r.Names.Primary) {
						t.Fatalf("feature %d: names.primary %v, want %v", f.ID, s, r.Names.Primary)
					}
					if _, ok := f.Tags["alt"]; ok {
						t.Fatalf("feature %d: a repeated column became a tag", f.ID)
					}
				}
			}
		}
		if total == 0 {
			t.Errorf("zoom %d returned no features at all", z)
		}
	}
}

// A tile that meets one row group must load the boxes of that group only.
func TestRowGroupsAreSkipped(t *testing.T) {
	rows := coveredRows(5000)
	path := writeFile(t, "covered.parquet", rows,
		parquet.KeyValueMetadata("geo", geoCovered),
		parquet.MaxRowsPerRowGroup(500),
	)
	p := newProvider(t, map[string]interface{}{ConfigKeyLayerName: "pts", ConfigKeyFilePath: path})
	// zoom 6 tile over 0,0: the grid rows near the equator
	got := tileFeatures(t, p, "pts", 6, 32, 32)
	if len(got) == 0 {
		t.Fatal("the tile has no features")
	}
	if n := len(p.cache.m); n == 0 || n > 2 {
		t.Errorf("row boxes were loaded for %d row groups, want 1 or 2", n)
	}
	// without an id column the id is the row number
	for _, f := range got {
		x, y := gridPoint(int(f.ID))
		if pt := f.Geometry.(geom.Point); pt[0] != x || pt[1] != y {
			t.Fatalf("id %d is not the row number: %v", f.ID, pt)
		}
	}
}

func TestPlainFileAndMinPixels(t *testing.T) {
	// squares of two sizes and a line, with no bounding box columns
	var rows []plainRow
	for i := 0; i < 300; i++ {
		x, y := -30+float64(i%20)*3, -30+float64(i/20)*3
		switch i % 3 {
		case 0:
			rows = append(rows, plainRow{int64(i), "small", wkbSquareLE(x, y, 0.001)})
		case 1:
			rows = append(rows, plainRow{int64(i), "large", wkbSquareLE(x, y, 2)})
		default:
			rows = append(rows, plainRow{int64(i), "line", wkbLineLE([2]float64{x, y}, [2]float64{x + 1, y + 1})})
		}
	}
	rows = append(rows, plainRow{9000, "null", nil})
	path := writeFile(t, "plain.parquet", rows,
		parquet.KeyValueMetadata("geo", geoPlain),
		parquet.MaxRowsPerRowGroup(100),
	)
	p := newProvider(t,
		map[string]interface{}{ConfigKeyLayerName: "all", ConfigKeyFilePath: path, ConfigKeyGeomIDField: "fid", ConfigKeyFields: []string{"kind"}},
		map[string]interface{}{ConfigKeyLayerName: "big", ConfigKeyFilePath: path, ConfigKeyGeomIDField: "fid", ConfigKeyMinPixels: 1.0},
	)
	if p.layers["all"].cover != nil {
		t.Fatal("found bounding box columns in a file without them")
	}
	if p.layers["all"].geomType != nil {
		t.Errorf("a column of mixed types reported the type %T", p.layers["all"].geomType)
	}

	all := tileFeatures(t, p, "all", 0, 0, 0)
	if len(all) != 300 {
		t.Fatalf("zoom 0: got %d features, want 300", len(all))
	}
	for _, f := range all {
		switch f.Tags["kind"] {
		case "small", "large":
			if _, ok := f.Geometry.(geom.Polygon); !ok {
				t.Fatalf("feature %d: %T, want a polygon", f.ID, f.Geometry)
			}
		case "line":
			if _, ok := f.Geometry.(geom.LineString); !ok {
				t.Fatalf("feature %d: %T, want a line", f.ID, f.Geometry)
			}
		default:
			t.Fatalf("feature %d: kind %v", f.ID, f.Tags["kind"])
		}
	}

	// At zoom 0 a pixel is about 1.4 degrees: the 0.001 degree squares and the 1 degree lines go.
	big := tileFeatures(t, p, "big", 0, 0, 0)
	if len(big) != 100 {
		t.Fatalf("min_feature_pixels at zoom 0: got %d features, want the 100 large squares", len(big))
	}
	// At zoom 12 a pixel is about 0.0003 degrees, so the small squares stay.
	// Row 201 is a small square at -27, 0.
	near := tileFeatures(t, p, "big", 12, 1740, 2047)
	found := false
	for _, f := range near {
		if f.ID == 201 {
			found = true
		}
	}
	if !found {
		t.Errorf("min_feature_pixels at zoom 12 dropped the small squares: %v", ids(near))
	}
}

func TestNativeGeometryType(t *testing.T) {
	var rows []nativeRow
	for i := 0; i < 2000; i++ {
		x, y := gridPoint(i)
		rows = append(rows, nativeRow{int64(i), fmt.Sprint("n", i), wkbPointLE(x, y)})
	}
	path := writeFile(t, "native.parquet", rows, parquet.MaxRowsPerRowGroup(400))
	p := newProvider(t, map[string]interface{}{ConfigKeyLayerName: "pts", ConfigKeyFilePath: path, ConfigKeyGeomIDField: "fid"})
	l := p.layers["pts"]
	if l.geomCol.Name() != "geom" {
		t.Fatalf("geometry column: got %q, want geom", l.geomCol.Name())
	}
	if l.srid != 4326 {
		t.Errorf("srid: got %d, want 4326 for the default CRS", l.srid)
	}
	for i, g := range l.groups {
		if !g.known {
			t.Fatalf("row group %d: the geospatial statistics were not read", i)
		}
	}
	// group 0 holds grid rows 0 to 3: y from -88.2 to -77.4
	if b := l.groups[0].box; b[1] > -88 || b[3] < -77.5 || b[3] > -77 {
		t.Errorf("row group 0 box: %v", b)
	}
	got := tileFeatures(t, p, "pts", 3, 4, 4)
	if len(got) == 0 {
		t.Fatal("the tile has no features")
	}
	if len(p.cache.m) > 3 {
		t.Errorf("row boxes were loaded for %d of 5 row groups", len(p.cache.m))
	}
	for _, f := range got {
		if f.Tags["name"] != fmt.Sprint("n", f.ID) {
			t.Fatalf("feature %d: tags %v", f.ID, f.Tags)
		}
	}
}

func TestConfigErrors(t *testing.T) {
	rows := []plainRow{{1, "a", wkbPointLE(1, 2)}}
	unknown := writeFile(t, "unknown.parquet", rows, parquet.KeyValueMetadata("geo",
		`{"version":"1.0.0","primary_column":"geometry","columns":{"geometry":{"encoding":"WKB","geometry_types":[],"crs":null}}}`))
	utm := writeFile(t, "utm.parquet", rows, parquet.KeyValueMetadata("geo",
		`{"version":"1.0.0","primary_column":"geometry","columns":{"geometry":{"encoding":"WKB","geometry_types":[],"crs":{"id":{"authority":"EPSG","code":32633}}}}}`))
	arrow := writeFile(t, "arrow.parquet", rows, parquet.KeyValueMetadata("geo",
		`{"version":"1.1.0","primary_column":"geometry","columns":{"geometry":{"encoding":"point","geometry_types":["Point"]}}}`))
	bare := writeFile(t, "bare.parquet", rows)

	tests := []struct {
		name  string
		layer map[string]interface{}
		want  string // part of the error, or empty for success
	}{
		{"unknown crs", map[string]interface{}{ConfigKeyFilePath: unknown}, "not known"},
		{"unknown crs with srid", map[string]interface{}{ConfigKeyFilePath: unknown, ConfigKeySRID: uint(3857)}, ""},
		{"projected crs", map[string]interface{}{ConfigKeyFilePath: utm}, "EPSG:32633 is not supported"},
		{"geoarrow encoding", map[string]interface{}{ConfigKeyFilePath: arrow}, "only WKB"},
		{"no geo metadata", map[string]interface{}{ConfigKeyFilePath: bare}, "no geometry column"},
		{"no geo metadata, named", map[string]interface{}{ConfigKeyFilePath: bare, ConfigKeyGeomField: "geometry", ConfigKeySRID: uint(4326)}, ""},
		{"missing file", map[string]interface{}{ConfigKeyFilePath: bare + ".none"}, "no such file"},
		{"missing field", map[string]interface{}{ConfigKeyFilePath: unknown, ConfigKeySRID: uint(4326), ConfigKeyFields: []string{"nope"}}, "not a column"},
		{"text id", map[string]interface{}{ConfigKeyFilePath: unknown, ConfigKeySRID: uint(4326), ConfigKeyGeomIDField: "kind"}, "not an integer"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.layer[ConfigKeyLayerName] = "l"
			p, err := NewTileProvider(dict.Dict{ConfigKeyLayers: []map[string]interface{}{tc.layer}}, nil)
			defer Cleanup()
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.want != "" && err == nil:
				t.Fatalf("no error, want one with %q", tc.want)
			case tc.want != "" && !strings.Contains(err.Error(), tc.want):
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
			if err == nil {
				if got := tileFeatures(t, p.(*Provider), "l", 0, 0, 0); len(got) != 1 {
					t.Fatalf("got %d features, want 1", len(got))
				}
			}
		})
	}
}

// The cache must stay within its limit and still answer.
func TestBoxCacheEvicts(t *testing.T) {
	c := newBoxCache(100 * 4)
	l := &Layer{}
	loads := 0
	load := func() ([]float32, error) { loads++; return make([]float32, 40), nil }
	for round := 0; round < 3; round++ {
		for g := 0; g < 5; g++ {
			if b, err := c.get(cacheKey{l, g}, load); err != nil || len(b) != 40 {
				t.Fatalf("get: %v %d", err, len(b))
			}
			if c.held > c.max {
				t.Fatalf("the cache holds %d bytes, over its limit of %d", c.held, c.max)
			}
		}
	}
	if loads <= 5 {
		t.Errorf("nothing was dropped: %d loads", loads)
	}
	// a hit does not load again
	before := loads
	c.get(cacheKey{l, 4}, load)
	if loads != before {
		t.Errorf("a cached entry was loaded again")
	}
}

// A point whose coordinates are not exact in float32 has a row box one float32
// step wide after the outward rounding. min_feature_pixels must still keep it.
func TestSelectRowsKeepsInexactPoints(t *testing.T) {
	x, y := 5.1, 55.3 // neither is exact in float32
	boxes := []float32{
		down32(x), down32(y), up32(x), up32(y), // a point
		5, 55, 5, 55, // a point with exact coordinates
		5, 55, 5.001, 55.001, // a small polygon
		5, 55, 9, 59, // a large polygon
	}
	want := box{0, 50, 10, 60}
	got := selectRows(nil, boxes, &want, 0.5)
	if len(got) != 3 || got[0] != 0 || got[1] != 1 || got[2] != 3 {
		t.Errorf("rows %v, want [0 1 3]", got)
	}
}
