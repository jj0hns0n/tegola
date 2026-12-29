package ducklake

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/go-spatial/geom"
	"github.com/go-spatial/geom/slippy"

	"github.com/go-spatial/tegola/dict"
	"github.com/go-spatial/tegola/provider"
)

// The lakes are written by DuckDB itself, so the tests read what a real writer
// produces. They are skipped when the duckdb command, or one of its ducklake,
// sqlite and spatial extensions, is not there.

const lakeSQL = `
USE lake;
CREATE TABLE places (id BIGINT, name VARCHAR, pop INTEGER, geom GEOMETRY);
INSERT INTO places SELECT i, 'p'||i, i*10, ST_Point(-120 + (i%100)*0.1, 30 + (i/100)*0.1) FROM range(5000) t(i);
INSERT INTO places VALUES (9001, 'one', 1, ST_Point(10, 10));
DELETE FROM places WHERE id % 7 = 0;
ALTER TABLE places RENAME COLUMN pop TO population;
INSERT INTO places SELECT i, 'q'||i, i, ST_Point(5 + (i%100)*0.1, 45 + (i/100)*0.1) FROM range(10000,13000) t(i);
ALTER TABLE places ADD COLUMN kind VARCHAR;
INSERT INTO places SELECT i, 'k'||i, i, ST_Point(100 + (i%100)*0.1, -20 + (i%7)*0.1), 'new' FROM range(20000,20500) t(i);
DELETE FROM places WHERE id = 10005;
CREATE SCHEMA geo;
CREATE TABLE geo.areas AS SELECT i AS id, ST_Buffer(ST_Point(i, i), 0.4) AS shape, i::DOUBLE/3 AS score FROM range(40) t(i);
CREATE TABLE plain (a INTEGER);
INSERT INTO plain VALUES (1);
`

func duckdb(t *testing.T, dir, sql string) string {
	t.Helper()
	cmd := exec.Command("duckdb", "-csv", "-noheader", "-c", sql)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Skipf("duckdb could not run the statement (%v): %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// makeLake writes a lake with the given ATTACH target and returns its directory.
func makeLake(t *testing.T, attach string) string {
	t.Helper()
	if _, err := exec.LookPath("duckdb"); err != nil {
		t.Skip("the duckdb command is not on the PATH")
	}
	dir := t.TempDir()
	writeLake(t, dir, attach, "files/")
	return dir
}

// writeLake writes the test lake with DuckDB, run in dir.
func writeLake(t *testing.T, dir, attach, dataPath string) {
	t.Helper()
	if _, err := exec.LookPath("duckdb"); err != nil {
		t.Skip("the duckdb command is not on the PATH")
	}
	duckdb(t, dir, "LOAD spatial; ATTACH '"+attach+"' AS lake (DATA_PATH '"+dataPath+"');"+lakeSQL)
}

type feat struct {
	name string
	tags map[string]any
	x, y float64
}

func tileFeatures(t *testing.T, p *Provider, layer string, z, x, y uint) map[uint64]feat {
	t.Helper()
	out := map[uint64]feat{}
	tile := provider.NewTile(slippy.Zoom(z), x, y, 64, 3857)
	err := p.TileFeatures(context.Background(), layer, tile, nil, func(f *provider.Feature) error {
		if _, dup := out[f.ID]; dup {
			t.Errorf("feature id %d came twice", f.ID)
		}
		ft := feat{tags: f.Tags}
		ft.name, _ = f.Tags["name"].(string)
		if pt, ok := f.Geometry.(geom.Point); ok {
			ft.x, ft.y = pt[0], pt[1]
		}
		out[f.ID] = ft
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func openFiles(p *Provider) int {
	p.pool.mu.Lock()
	defer p.pool.mu.Unlock()
	return len(p.pool.open)
}

func testLake(t *testing.T, attach, catalog string) {
	dir := makeLake(t, attach)
	checkLake(t, dir, attach, strings.Replace(catalog, "DIR", dir, 1))
}

// checkLake compares what the provider serves from the catalog at uri with
// what DuckDB, run in dir, reads from the same lake.
func checkLake(t *testing.T, dir, attach, uri string) {
	tp, err := NewTileProvider(dict.Dict{ConfigKeyCatalog: uri}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := tp.(*Provider)
	defer p.Close()

	// the layers: every table with a geometry column, and no other
	ls, _ := p.Layers()
	var names []string
	for _, l := range ls {
		names = append(names, l.Name())
	}
	if got := strings.Join(names, " "); got != "geo_areas places" {
		t.Fatalf("layers: %q", got)
	}
	if _, ok := p.layers["places"].GeomType().(geom.Point); !ok {
		t.Errorf("places geometry type: %T", p.layers["places"].GeomType())
	}
	if _, ok := p.layers["geo_areas"].GeomType().(geom.Polygon); !ok {
		t.Errorf("areas geometry type: %T", p.layers["geo_areas"].GeomType())
	}
	fields, _ := p.LayerFields(context.Background(), "places")
	if len(fields) != 4 || fields["id"] != "Number" || fields["name"] != "String" || fields["population"] != "Number" || fields["kind"] != "String" {
		t.Errorf("fields: %v", fields)
	}

	// Every row DuckDB returns, and no deleted row, with DuckDB's row id as the feature id.
	want := map[uint64][]string{}
	for _, line := range strings.Split(duckdb(t, dir, "ATTACH '"+attach+"' AS lake; SELECT rowid, id, name, population, coalesce(kind, '') FROM lake.places"), "\n") {
		rec := strings.Split(line, ",")
		id, err := strconv.ParseUint(rec[0], 10, 64)
		if err != nil || len(rec) != 5 {
			t.Fatalf("unexpected duckdb row %q", line)
		}
		want[id] = rec[1:]
	}
	if len(want) < 7000 {
		t.Fatalf("the lake has only %d rows", len(want))
	}
	got := tileFeatures(t, p, "places", 0, 0, 0)
	if len(got) != len(want) {
		t.Errorf("places: %d features, DuckDB has %d rows", len(got), len(want))
	}
	for id, rec := range want {
		f, ok := got[id]
		if !ok {
			t.Errorf("row id %d (%v) is missing", id, rec)
			continue
		}
		kind, _ := f.tags["kind"].(string)
		if strconv.FormatInt(f.tags["id"].(int64), 10) != rec[0] || f.name != rec[1] ||
			strconv.FormatInt(f.tags["population"].(int64), 10) != rec[2] || kind != rec[3] {
			t.Errorf("row id %d: tags %v, DuckDB has %v", id, f.tags, rec)
		}
	}

	// A tile over Europe needs one of the files of places. Counting the open
	// files shows the catalog's boxes kept the others closed.
	p.pool.closeAll()
	europe := tileFeatures(t, p, "places", 4, 8, 5)
	if len(europe) == 0 {
		t.Error("no feature in the tile over Europe")
	}
	for id, f := range europe {
		if !strings.HasPrefix(f.name, "q") {
			t.Errorf("row id %d (%s) is not from the European file", id, f.name)
		}
	}
	if n := openFiles(p); n != 1 {
		t.Errorf("%d files open after one tile over Europe, want 1", n)
	}

	areas := tileFeatures(t, p, "geo_areas", 0, 0, 0)
	if len(areas) != 40 {
		t.Errorf("areas: %d features, want 40", len(areas))
	}

	// configured layers: a table by name, chosen fields and an id column
	tp, err = NewTileProvider(dict.Dict{ConfigKeyCatalog: uri, ConfigKeyLayers: []map[string]any{{
		ConfigKeyLayerName: "pl", ConfigKeyTable: "main.places", ConfigKeyGeomIDField: "id", ConfigKeyFields: []string{"population"},
	}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p2 := tp.(*Provider)
	defer p2.Close()
	byID := tileFeatures(t, p2, "pl", 0, 0, 0)
	if len(byID) != len(want) {
		t.Errorf("pl: %d features, want %d", len(byID), len(want))
	}
	if f, ok := byID[9001]; !ok || len(f.tags) != 1 || f.tags["population"] != int64(1) {
		t.Errorf("pl: feature 9001: %v %v", ok, f.tags)
	}

	// the pool closes files beyond its limit
	tp, err = NewTileProvider(dict.Dict{ConfigKeyCatalog: uri, ConfigKeyMaxOpenFiles: uint(1)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p3 := tp.(*Provider)
	defer p3.Close()
	if n := len(tileFeatures(t, p3, "places", 0, 0, 0)); n != len(want) {
		t.Errorf("with one open file: %d features, want %d", n, len(want))
	}
	if n := openFiles(p3); n != 1 {
		t.Errorf("%d files open, want 1", n)
	}

	info, err := Inspect(uri)
	if err != nil {
		t.Fatal(err)
	}
	if info.Tables != 3 || len(info.Layers) != 2 || info.Layers[0].Name != "places" || info.Layers[0].Bounds == nil || info.Layers[0].Files < 4 {
		t.Errorf("inspect: %+v", info)
	}
}

func TestSQLiteCatalog(t *testing.T) {
	testLake(t, "ducklake:sqlite:lake.sqlite", "sqlite:DIR/lake.sqlite")
}

func TestDuckDBCatalog(t *testing.T) {
	testLake(t, "ducklake:lake.ducklake", "DIR/lake.ducklake")
}

// TestPostgresCatalog needs a PostgreSQL server, named by DUCKLAKE_TEST_POSTGRES
// as connection keywords without a dbname ("host=127.0.0.1 port=5432 user=lake").
// It makes a database for the lake's catalog and drops it afterwards.
func TestPostgresCatalog(t *testing.T) {
	conn := os.Getenv("DUCKLAKE_TEST_POSTGRES")
	if conn == "" {
		t.Skip("DUCKLAKE_TEST_POSTGRES is not set")
	}
	db, err := sql.Open("pgx", conn+" dbname=postgres")
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("ducklake_test_%d", time.Now().UnixNano())
	if _, err := db.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec("DROP DATABASE " + name + " WITH (FORCE)"); err != nil {
			t.Errorf("dropping the test database: %v", err)
		}
		db.Close()
	})
	dir := t.TempDir()
	lake := "postgres:dbname=" + name + " " + conn
	// a catalog in a server has no directory of its own, so the data path is absolute
	writeLake(t, dir, "ducklake:"+lake, filepath.Join(dir, "files")+"/")
	checkLake(t, dir, "ducklake:"+lake, lake)
}

// TestS3Data needs a bucket, named by DUCKLAKE_TEST_S3 as s3://bucket or
// s3://bucket/prefix, and the usual AWS environment (AWS_ENDPOINT_URL for a
// store that is not AWS). It copies the files of a lake there, reads the lake
// with that data path, and removes the copies.
func TestS3Data(t *testing.T) {
	target := strings.TrimSuffix(os.Getenv("DUCKLAKE_TEST_S3"), "/")
	if target == "" {
		t.Skip("DUCKLAKE_TEST_S3 is not set")
	}
	bucket, prefix, _ := strings.Cut(strings.TrimPrefix(target, "s3://"), "/")
	if prefix != "" {
		prefix += "/"
	}
	prefix += fmt.Sprintf("ducklake-test-%d/", time.Now().UnixNano())

	dir := makeLake(t, "ducklake:sqlite:lake.sqlite")
	api, err := s3API()
	if err != nil {
		t.Fatal(err)
	}
	files := filepath.Join(dir, "files")
	var keys []string
	t.Cleanup(func() {
		for _, key := range keys {
			if _, err := api.DeleteObject(&s3.DeleteObjectInput{Bucket: &bucket, Key: aws.String(key)}); err != nil {
				t.Errorf("removing %v: %v", key, err)
			}
		}
	})
	err = filepath.Walk(files, func(path string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(files, path)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		key := prefix + filepath.ToSlash(rel)
		if _, err := api.PutObject(&s3.PutObjectInput{Bucket: &bucket, Key: &key, Body: bytes.NewReader(data)}); err != nil {
			return err
		}
		keys = append(keys, key)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	catalog := filepath.Join(dir, "lake.sqlite")
	open := func(dataPath string) *Provider {
		cfg := dict.Dict{ConfigKeyCatalog: catalog}
		if dataPath != "" {
			cfg[ConfigKeyDataPath] = dataPath
		}
		tp, err := NewTileProvider(cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		p := tp.(*Provider)
		t.Cleanup(func() { p.Close() })
		return p
	}
	local, remote := open(""), open("s3://"+bucket+"/"+prefix)
	for _, layer := range []string{"places", "geo_areas"} {
		want, got := tileFeatures(t, local, layer, 0, 0, 0), tileFeatures(t, remote, layer, 0, 0, 0)
		if len(want) == 0 || len(got) != len(want) {
			t.Errorf("%s: %d features from the bucket, %d from local files", layer, len(got), len(want))
		}
		for id, w := range want {
			if g, ok := got[id]; !ok || g.name != w.name || len(g.tags) != len(w.tags) {
				t.Errorf("%s: feature %d from the bucket is %v, want %v", layer, id, g, w)
				break
			}
		}
	}
	// a tile over Europe reads one file of places, by range requests
	if n := len(tileFeatures(t, remote, "places", 4, 8, 5)); n == 0 {
		t.Error("no feature in the tile over Europe")
	}
}

func TestCatalogErrors(t *testing.T) {
	dir := t.TempDir()
	junk := filepath.Join(dir, "junk")
	os.WriteFile(junk, []byte("not a database at all"), 0o644)
	for _, uri := range []string{"", "mysql:db=x", filepath.Join(dir, "absent.ducklake"), junk} {
		if _, err := NewTileProvider(dict.Dict{ConfigKeyCatalog: uri}, nil); err == nil {
			t.Errorf("catalog %q: no error", uri)
		}
	}
}

func TestGeoStats(t *testing.T) {
	s, ok := parseGeoStats(`{"bbox": {"xmin": 0.0, "xmax": 5.0, "ymin": 1.0, "ymax": 6.0, "zmin": null, "zmax": null, "mmin": null, "mmax": null}, "types": ["point", "multipoint"]}`)
	if !ok || !s.known || s.box != [4]float64{0, 1, 5, 6} {
		t.Errorf("stats: %+v %v", s, ok)
	}
	if _, isMulti := geomTypeOf(s.types).(geom.MultiPoint); !isMulti {
		t.Errorf("type: %T", geomTypeOf(s.types))
	}
	if geomTypeOf([]string{"point", "polygon"}) != nil {
		t.Error("mixed types should give nil")
	}
	if s, _ := parseGeoStats(`{"bbox": {"xmin": null, "xmax": null, "ymin": null, "ymax": null}, "types": []}`); s.known {
		t.Error("a null box is not known")
	}
}

// TestHTTPData serves the lake's files over HTTP and reads them with range requests.
func TestHTTPData(t *testing.T) {
	dir := makeLake(t, "ducklake:sqlite:lake.sqlite")
	var requests atomic.Int64
	files := http.FileServer(http.Dir(filepath.Join(dir, "files")))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		files.ServeHTTP(w, r)
	}))
	defer srv.Close()

	tp, err := NewTileProvider(dict.Dict{ConfigKeyCatalog: filepath.Join(dir, "lake.sqlite"), ConfigKeyDataPath: srv.URL + "/"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := tp.(*Provider)
	defer p.Close()
	want, _ := strconv.Atoi(duckdb(t, dir, "ATTACH 'ducklake:sqlite:lake.sqlite' AS lake; SELECT count(*) FROM lake.places"))
	if got := len(tileFeatures(t, p, "places", 0, 0, 0)); got != want {
		t.Errorf("%d features over HTTP, DuckDB has %d rows", got, want)
	}
	first := requests.Load()
	if first == 0 {
		t.Error("no request reached the server")
	}
	// A second read comes from the blocks already held.
	tileFeatures(t, p, "places", 0, 0, 0)
	if again := requests.Load(); again != first {
		t.Errorf("the second read made %d more requests", again-first)
	}
}

func TestBlockReader(t *testing.T) {
	data := make([]byte, 5*blockSize/2)
	for i := range data {
		data[i] = byte(i * 7)
	}
	fetches := 0
	r := &blockReader{size: int64(len(data)), blocks: map[int64]*block{}, fetch: func(off, n int64) ([]byte, error) {
		fetches++
		return data[off : off+n], nil
	}}
	for _, c := range []struct{ off, n int }{{0, 10}, {blockSize - 5, 10}, {2*blockSize + 100, blockSize/2 - 100}, {len(data) - 3, 3}} {
		buf := make([]byte, c.n)
		if n, err := r.ReadAt(buf, int64(c.off)); err != nil || n != c.n || !bytes.Equal(buf, data[c.off:c.off+c.n]) {
			t.Errorf("read %d at %d: n=%d err=%v", c.n, c.off, n, err)
		}
	}
	if fetches != 3 {
		t.Errorf("%d fetches, want 3", fetches)
	}
	buf := make([]byte, 10)
	if n, err := r.ReadAt(buf, int64(len(data)-4)); n != 4 || err != io.EOF {
		t.Errorf("read past the end: n=%d err=%v", n, err)
	}
}
