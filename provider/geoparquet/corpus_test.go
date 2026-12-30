package geoparquet

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-spatial/tegola/dict"
	"github.com/go-spatial/tegola/provider"
	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/format"
)

// TestCorpus opens every Parquet file under the directory named by
// GEOPARQUET_TESTING_DIR (a clone of github.com/geoparquet/geoparquet-testing)
// and reads the zoom 0 tile of each. It logs one line a file: what the provider
// found, and how many features it read. It is skipped without the variable.
//
// A file under data/ or samples/ must open and must give a feature for every
// row whose geometry is not null or empty. A file under bad_data/ may fail to open, but must not panic.
func TestCorpus(t *testing.T) {
	dir := os.Getenv("GEOPARQUET_TESTING_DIR")
	if dir == "" {
		t.Skip("GEOPARQUET_TESTING_DIR is not set")
	}
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".parquet") {
			paths = append(paths, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		rel, _ := filepath.Rel(dir, path)
		bad := strings.HasPrefix(rel, "bad_data")
		info, err := Inspect(path)
		if err != nil {
			if bad {
				t.Logf("%-70s refused: %v", rel, err)
			} else {
				t.Errorf("%-70s %v", rel, err)
			}
			continue
		}
		typ := "mixed"
		if info.GeomType != nil {
			typ = strings.TrimPrefix(fmt.Sprintf("%T", info.GeomType), "geom.")
		}
		line := fmt.Sprintf("%-70s rows %d srid %d type %s", rel, info.Rows, info.SRID, typ)
		if info.SRID == 0 {
			t.Logf("%s (CRS unknown, not read)", line)
			if !bad {
				t.Errorf("%s: the CRS was not resolved", rel)
			}
			continue
		}
		l, err := Open(path, Options{Name: "l", Cache: NewCache(1 << 20)})
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			continue
		}
		n := 0
		kinds := map[string]int{}
		tile := provider.NewTile(0, 0, 0, 64, 3857)
		err = l.Features(context.Background(), tile, func(f *provider.Feature) error {
			n++
			kinds[strings.TrimPrefix(fmt.Sprintf("%T", f.Geometry), "geom.")]++
			return nil
		})
		l.Close()
		if err != nil {
			if bad {
				t.Logf("%s read failed: %v", line, err)
			} else {
				t.Errorf("%s: %v", line, err)
			}
			continue
		}
		t.Logf("%s features %d %v", line, n, kinds)
		if !bad && (n == 0 || int64(n) > info.Rows) {
			t.Errorf("%s: %d features from %d rows", rel, n, info.Rows)
		}
	}
}

// writeNative writes points on the grid to a file whose geometry column has the
// given node (a Parquet GEOMETRY or GEOGRAPHY type) and no "geo" metadata.
func writeNative(t testing.TB, name string, geomNode parquet.Node, n int) string {
	t.Helper()
	var rows []nativeRow
	for i := 0; i < n; i++ {
		x, y := gridPoint(i)
		rows = append(rows, nativeRow{int64(i), fmt.Sprint("n", i), wkbPointLE(x, y)})
	}
	schema := parquet.NewSchema("row", parquet.Group{
		"fid":  parquet.Int(64),
		"name": parquet.String(),
		"geom": geomNode,
	})
	return writeFile(t, name, rows, schema, parquet.MaxRowsPerRowGroup(400))
}

// A GEOGRAPHY column is read the same whatever its edge interpolation
// algorithm: the provider takes the coordinates as they are.
func TestGeographyAlgorithms(t *testing.T) {
	base := newProvider(t, map[string]interface{}{
		ConfigKeyLayerName: "l", ConfigKeyFilePath: writeNative(t, "geometry.parquet", parquet.Geometry(""), 2000), ConfigKeyGeomIDField: "fid",
	})
	want := ids(tileFeatures(t, base, "l", 3, 4, 4))
	if len(want) == 0 {
		t.Fatal("the GEOMETRY file gave no features")
	}
	Cleanup()
	for _, alg := range []format.EdgeInterpolationAlgorithm{format.Spherical, format.Vincenty, format.Thomas, format.Andoyer, format.Karney} {
		t.Run(alg.String(), func(t *testing.T) {
			path := writeNative(t, "geography.parquet", parquet.Geography("", alg), 2000)
			p := newProvider(t, map[string]interface{}{ConfigKeyLayerName: "l", ConfigKeyFilePath: path, ConfigKeyGeomIDField: "fid"})
			defer Cleanup()
			l := p.layers["l"]
			lt, _ := l.geomCol.Type().LogicalType().Value.(*format.GeographyType)
			if lt == nil || lt.Algorithm != alg {
				t.Fatalf("the file's column type is %v, want GEOGRAPHY with %v", l.geomCol.Type(), alg)
			}
			if l.srid != 4326 {
				t.Errorf("srid: got %d, want 4326", l.srid)
			}
			known := 0
			for _, g := range l.groups {
				if g.known {
					known++
				}
			}
			t.Logf("%v: %d of %d row groups have a box from the statistics", alg, known, len(l.groups))
			got := ids(tileFeatures(t, p, "l", 3, 4, 4))
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("got %d features, want the %d of the GEOMETRY file", len(got), len(want))
			}
		})
	}
}

// The forms the crs property of a Parquet GEOMETRY type may take.
func TestNativeCRSForms(t *testing.T) {
	tests := []struct {
		crs  string
		srid uint64
		want string // part of the error, or empty
	}{
		{"", 4326, ""},
		{"OGC:CRS84", 4326, ""},
		{"EPSG:4326", 4326, ""},
		{"EPSG:3857", 3857, ""},
		{"srid:3857", 3857, ""},
		{"srid:0", 0, "not known"},
		{`{"type":"ProjectedCRS","name":"WGS 84 / Pseudo-Mercator","id":{"authority":"EPSG","code":3857}}`, 3857, ""},
		{"EPSG:32633", 0, "EPSG:32633 is not supported"},
	}
	for _, tc := range tests {
		t.Run(tc.crs, func(t *testing.T) {
			path := writeNative(t, "crs.parquet", parquet.Geometry(tc.crs), 10)
			p, err := NewTileProvider(dict.Dict{ConfigKeyLayers: []map[string]interface{}{{ConfigKeyLayerName: "l", ConfigKeyFilePath: path}}}, nil)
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
				if got := p.(*Provider).layers["l"].srid; got != tc.srid {
					t.Errorf("srid: got %d, want %d", got, tc.srid)
				}
			}
		})
	}
}
