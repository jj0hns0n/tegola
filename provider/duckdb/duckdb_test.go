package duckdb

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-spatial/geom"
	"github.com/go-spatial/geom/slippy"

	"github.com/go-spatial/tegola/dict"
	"github.com/go-spatial/tegola/provider"
)

// makeDB writes a database file with DuckDB itself and returns its path.
func makeDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.duckdb")
	db, err := Open(path, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		// 5000 points on a grid from 0,0 to 9.9,4.9
		`CREATE TABLE places AS SELECT i AS id, 'p' || i AS name, (i * 1.5)::DECIMAL(12,2) AS price, i % 2 = 0 AS even,
			DATE '2020-01-01' + (i % 30)::INTEGER AS seen, [i, i] AS pair,
			('POINT(' || (i % 100) * 0.1 || ' ' || (i // 100) * 0.1 || ')')::GEOMETRY AS geom
			FROM range(5000) t(i)`,
		`CREATE TABLE roads AS SELECT i AS id, 'r' || i AS name,
			('LINESTRING(' || i || ' ' || i || ', ' || i + 1 || ' ' || i + 0.5 || ')')::GEOMETRY AS shape
			FROM range(-40, 40) t(i)`,
		`CREATE SCHEMA other`,
		`CREATE TABLE other.places AS SELECT i AS n, ('POINT(' || -i || ' ' || -i || ')')::GEOMETRY AS geom FROM range(10) t(i)`,
		`CREATE TABLE plain (a INTEGER)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%v\n%s", err, stmt)
		}
	}
	return path
}

func features(t *testing.T, p provider.Tiler, layer string, z, x, y uint) []provider.Feature {
	t.Helper()
	var out []provider.Feature
	tile := provider.NewTile(slippy.Zoom(z), x, y, 64, 3857)
	err := p.TileFeatures(context.Background(), layer, tile, nil, func(f *provider.Feature) error {
		out = append(out, *f)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func count(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTables(t *testing.T) {
	path := makeDB(t)
	tp, err := NewTileProvider(dict.Dict{ConfigKeyDatabase: path}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := tp.(*Provider)
	defer p.Close()

	// Every table with a geometry column, the two named "places" told apart by schema.
	ls, _ := p.Layers()
	var names []string
	for _, l := range ls {
		names = append(names, l.Name())
	}
	if got := strings.Join(names, " "); got != "main_places other_places roads" {
		t.Fatalf("layers: %q", got)
	}
	if _, ok := p.layers["main_places"].GeomType().(geom.Point); !ok {
		t.Errorf("places geometry type: %T", p.layers["main_places"].GeomType())
	}
	if _, ok := p.layers["roads"].GeomType().(geom.LineString); !ok {
		t.Errorf("roads geometry type: %T", p.layers["roads"].GeomType())
	}
	fields, _ := p.LayerFields(context.Background(), "main_places")
	if len(fields) != 5 || fields["id"] != "Number" || fields["name"] != "String" || fields["price"] != "Number" || fields["even"] != "Boolean" || fields["seen"] != "String" {
		t.Errorf("fields: %v", fields)
	}

	all := features(t, p, "main_places", 0, 0, 0)
	if len(all) != 5000 {
		t.Fatalf("%d features in the world tile, want 5000", len(all))
	}
	for _, f := range all {
		if f.Tags["id"] == int64(7) {
			pt, _ := f.Geometry.(geom.Point)
			if f.Tags["name"] != "p7" || f.Tags["price"] != 10.5 || f.Tags["even"] != false || f.Tags["seen"] != "2020-01-08" || pt != (geom.Point{0.7, 0}) {
				t.Errorf("feature 7: %v %v", f.Tags, f.Geometry)
			}
		}
	}

	// A tile is the rows whose box meets the buffered tile: compare with a count made in SQL.
	// Tile 6/32/31 covers 0..5.625 east and 0..5.6 north; the buffer of 64/4096 adds 1/64 of that.
	got := len(features(t, p, "main_places", 6, 32, 31))
	b := 5.625 / 64
	want := count(t, p.db, "SELECT count(*) FROM places WHERE (id % 100) * 0.1 <= 5.625 + "+num(b))
	if got != want || got == 5000 {
		t.Errorf("tile 6/32/31: %d features, SQL counts %d", got, want)
	}
	if n := len(features(t, p, "roads", 0, 0, 0)); n != 80 {
		t.Errorf("roads: %d features, want 80", n)
	}
	if n := len(features(t, p, "main_places", 6, 10, 10)); n != 0 {
		t.Errorf("a tile far from the data has %d features", n)
	}
}

func TestConfiguredLayers(t *testing.T) {
	path := makeDB(t)
	tp, err := NewTileProvider(dict.Dict{ConfigKeyDatabase: path, ConfigKeyLayers: []map[string]any{
		{ConfigKeyLayerName: "byid", ConfigKeyTablename: "places", ConfigKeyGeomIDField: "id", ConfigKeyFields: []string{"name"}},
		{ConfigKeyLayerName: "q", ConfigKeySQL: "SELECT id, name, !ZOOM! AS zoom, !PIXEL_WIDTH! AS px, ST_AsWKB(shape) AS wkb FROM roads WHERE shape && !BBOX! AND id >= 0",
			ConfigKeyGeomField: "wkb", ConfigKeyGeomIDField: "id", ConfigKeyGeomType: "linestring"},
		{ConfigKeyLayerName: "other", ConfigKeyTablename: "other.places"},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := tp.(*Provider)
	defer p.Close()

	for _, f := range features(t, p, "byid", 0, 0, 0) {
		if len(f.Tags) != 1 || f.Tags["name"] != "p"+num(float64(f.ID)) {
			t.Fatalf("byid: feature %d has tags %v", f.ID, f.Tags)
		}
	}
	q := features(t, p, "q", 4, 8, 7)
	if len(q) == 0 || len(q) >= 40 {
		t.Fatalf("q: %d features", len(q))
	}
	for _, f := range q {
		if _, ok := f.Geometry.(geom.LineString); !ok || f.Tags["zoom"] != int64(4) || f.Tags["name"] != "r"+num(float64(f.ID)) {
			t.Errorf("q: feature %d: %T %v", f.ID, f.Geometry, f.Tags)
		}
		if px, _ := f.Tags["px"].(float64); px < 0.087 || px > 0.089 { // 22.5 degrees over 256 pixels
			t.Errorf("q: pixel width %v", f.Tags["px"])
		}
	}
	if n := len(features(t, p, "other", 0, 0, 0)); n != 10 {
		t.Errorf("other: %d features, want 10", n)
	}

	for name, layer := range map[string]map[string]any{
		"no bbox":       {ConfigKeyLayerName: "x", ConfigKeySQL: "SELECT * FROM roads"},
		"both":          {ConfigKeyLayerName: "x", ConfigKeySQL: "SELECT * FROM roads WHERE shape && !BBOX!", ConfigKeyTablename: "roads"},
		"no table":      {ConfigKeyLayerName: "absent"},
		"no geometry":   {ConfigKeyLayerName: "plain"},
		"bad field":     {ConfigKeyLayerName: "x", ConfigKeyTablename: "places", ConfigKeyFields: []string{"nope"}},
		"list field":    {ConfigKeyLayerName: "x", ConfigKeyTablename: "places", ConfigKeyFields: []string{"pair"}},
		"text id":       {ConfigKeyLayerName: "x", ConfigKeyTablename: "places", ConfigKeyGeomIDField: "name"},
		"bad geom type": {ConfigKeyLayerName: "x", ConfigKeyTablename: "places", ConfigKeyGeomType: "blob"},
		"bad srid":      {ConfigKeyLayerName: "x", ConfigKeyTablename: "places", ConfigKeySRID: uint(2263)},
	} {
		if tp, err := NewTileProvider(dict.Dict{ConfigKeyDatabase: path, ConfigKeyLayers: []map[string]any{layer}}, nil); err == nil {
			tp.(*Provider).Close()
			t.Errorf("%s: no error", name)
		}
	}
}

// An in-memory database with init statements can serve files DuckDB reads directly.
func TestInitAndParquet(t *testing.T) {
	file := filepath.Join(t.TempDir(), "pts.parquet")
	tp, err := NewTileProvider(dict.Dict{
		ConfigKeyInit: []string{
			"COPY (SELECT i AS id, ('POINT(' || i || ' ' || i || ')')::GEOMETRY AS geom FROM range(50) t(i)) TO '" + file + "' (FORMAT parquet)",
			"CREATE VIEW pts AS SELECT * FROM read_parquet('" + file + "')",
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := tp.(*Provider)
	defer p.Close()
	if n := len(features(t, p, "pts", 0, 0, 0)); n != 50 {
		t.Errorf("%d features from the Parquet view, want 50", n)
	}
	if n := len(features(t, p, "pts", 4, 8, 7)); n == 0 || n >= 50 {
		t.Errorf("%d features in tile 4/8/7", n)
	}
}

// The driver opens a connection for each concurrent query and runs the init
// function on each. Statements that change the database must run once only,
// and USE must hold on every connection.
func TestInitOnEveryConnection(t *testing.T) {
	other := filepath.Join(t.TempDir(), "other.duckdb")
	db, err := Open("", false, []string{
		"ATTACH '" + other + "' AS other",
		"CREATE TABLE other.pts AS SELECT i AS id FROM range(7) t(i)",
		"CREATE VIEW v AS SELECT * FROM other.pts",
		"USE other",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	var conns []*sql.Conn
	for i := 0; i < 4; i++ {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("connection %d: %v", i, err)
		}
		conns = append(conns, c)
	}
	for i, c := range conns {
		var n int
		// pts is found without its database name only where USE was run
		if err := c.QueryRowContext(ctx, "SELECT count(*) FROM pts").Scan(&n); err != nil || n != 7 {
			t.Errorf("connection %d: %d rows, %v", i, n, err)
		}
		c.Close()
	}
}

func TestFileConfig(t *testing.T) {
	path := makeDB(t)
	toml, layers, bounds, err := FileConfig(path, "db")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(layers, " ") != "main_places roads other_places" {
		t.Errorf("layers: %v", layers)
	}
	if bounds == nil || bounds.MinX() != -40 || bounds.MaxX() != 40 || bounds.MinY() != -40 || bounds.MaxY() != 39.5 {
		t.Errorf("bounds: %v", bounds)
	}
	for _, want := range []string{`type = "duckdb"`, `name = "roads"`, `geometry_fieldname = "shape"`, `fields = ["id", "name", "price", "even", "seen"]`} {
		if !strings.Contains(toml, want) {
			t.Errorf("the config lacks %q:\n%s", want, toml)
		}
	}
}

func TestSRIDOf(t *testing.T) {
	for typ, want := range map[string]uint64{"GEOMETRY": 0, "GEOMETRY('OGC:CRS84')": 4326, "GEOMETRY('EPSG:3857')": 3857, "GEOMETRY('ESRI:102100')": 0} {
		if got := sridOf(typ); got != want {
			t.Errorf("%s: %d, want %d", typ, got, want)
		}
	}
}
