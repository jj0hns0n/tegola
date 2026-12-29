// Package duckdb serves tables and queries of a DuckDB database as tile layers.
//
// DuckDB runs inside tegola, so the provider needs cgo and links the DuckDB
// library. For that reason it is a Go module of its own and is not part of the
// standard tegola binary: build cmd/tegola-duckdb in this directory to get a
// tegola that has it.
//
// A layer is a table, or a SQL query with a !BBOX! token, as in the PostGIS
// provider. Anything DuckDB can read can be a layer: tables of a database
// file, Parquet and CSV files through read_parquet and read_csv, and the
// tables of a DuckLake attached in the init statements.
package duckdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	duck "github.com/duckdb/duckdb-go/v2"
	"github.com/go-spatial/geom"

	"github.com/go-spatial/tegola"
	"github.com/go-spatial/tegola/basic"
	"github.com/go-spatial/tegola/dict"
	"github.com/go-spatial/tegola/internal/log"
	"github.com/go-spatial/tegola/provider"
	"github.com/go-spatial/tegola/provider/geoparquet"
)

const Name = "duckdb"

// config keys
const (
	ConfigKeyDatabase    = "database"
	ConfigKeyReadOnly    = "read_only"
	ConfigKeyInit        = "init"
	ConfigKeySRID        = "srid"
	ConfigKeyLayers      = "layers"
	ConfigKeyLayerName   = "name"
	ConfigKeyTablename   = "tablename"
	ConfigKeySQL         = "sql"
	ConfigKeyGeomField   = "geometry_fieldname"
	ConfigKeyGeomIDField = "id_fieldname"
	ConfigKeyFields      = "fields"
	ConfigKeyGeomType    = "geometry_type"
)

// tokens a layer's sql may hold
const (
	bboxToken        = "!BBOX!"
	zoomToken        = "!ZOOM!"
	xToken           = "!X!"
	yToken           = "!Y!"
	zToken           = "!Z!"
	pixelWidthToken  = "!PIXEL_WIDTH!"
	pixelHeightToken = "!PIXEL_HEIGHT!"
)

func init() {
	provider.Register(provider.TypeStd.Prefix()+Name, NewTileProvider, Cleanup)
}

// Provider serves the layers of one [[providers]] entry.
type Provider struct {
	db     *sql.DB
	layers map[string]*Layer
}

// Layer is a table or a query.
type Layer struct {
	name     string
	sql      string // with tokens
	geomIdx  int    // position of the geometry column in the result
	idIdx    int    // position of the id column, or -1
	tags     []tag
	srid     uint64
	geomType geom.Geometry
}

// tag is a result column that becomes a tag.
type tag struct {
	name     string
	idx      int
	typeName string // "String", "Number" or "Boolean"
}

func (l *Layer) Name() string            { return l.name }
func (l *Layer) GeomType() geom.Geometry { return l.geomType }
func (l *Layer) SRID() uint64            { return l.srid }

var (
	providersMu sync.Mutex
	providers   []*Provider
)

// NewTileProvider opens the database and makes the layers.
//
//	[[providers]]
//	name = "duck"
//	type = "duckdb"
//	database = "data.duckdb"     # optional: an in-memory database otherwise
//	read_only = true             # optional: the default for a database file
//	init = [                     # optional: statements run once when the database is opened
//	  "ATTACH 'ducklake:postgres:dbname=lake' AS lake (READ_ONLY)",
//	]
//	srid = 4326                  # optional: for geometry columns that do not state a CRS
//
//	  # optional: every table and view with a GEOMETRY column otherwise
//	  [[providers.layers]]
//	  name = "roads"
//	  tablename = "lake.main.roads"      # or sql
//	  sql = "SELECT id, name, geom FROM roads WHERE geom && !BBOX!"
//	  geometry_fieldname = "geom"        # optional: the first GEOMETRY column
//	  id_fieldname = "id"                # optional: an integer column
//	  fields = ["name"]                  # optional, with tablename: every column that can be a tag
//	  geometry_type = "linestring"       # optional: taken from the first row otherwise
func NewTileProvider(config dict.Dicter, maps []provider.Map) (provider.Tiler, error) {
	empty := ""
	database, err := config.String(ConfigKeyDatabase, &empty)
	if err != nil {
		return nil, err
	}
	readOnly := database != ""
	if readOnly, err = config.Bool(ConfigKeyReadOnly, &readOnly); err != nil {
		return nil, err
	}
	var initSQL []string
	if _, ok := config.Interface(ConfigKeyInit); ok {
		if initSQL, err = config.StringSlice(ConfigKeyInit); err != nil {
			return nil, err
		}
	}
	srid := uint(0)
	if srid, err = config.Uint(ConfigKeySRID, &srid); err != nil {
		return nil, err
	}

	db, err := Open(database, readOnly, initSQL)
	if err != nil {
		return nil, fmt.Errorf("duckdb: %w", err)
	}
	p := &Provider{db: db, layers: map[string]*Layer{}}
	ctx := context.Background()

	var layerConfigs []dict.Dicter
	if _, ok := config.Interface(ConfigKeyLayers); ok {
		if layerConfigs, err = config.MapSlice(ConfigKeyLayers); err != nil {
			db.Close()
			return nil, err
		}
	}
	if len(layerConfigs) == 0 {
		tables, err := GeometryTables(ctx, db)
		if err != nil {
			db.Close()
			return nil, fmt.Errorf("duckdb: listing the tables: %w", err)
		}
		for _, t := range tables {
			l, err := newLayer(ctx, db, layerSpec{name: t.Layer, table: t.Ref, geomField: t.GeomField, srid: uint64(srid)})
			if err != nil {
				log.Warnf("duckdb: table %s is left out: %v", t.Ref, err)
				continue
			}
			p.layers[l.name] = l
		}
		if len(p.layers) == 0 {
			db.Close()
			return nil, errors.New("duckdb: no table of the database has a GEOMETRY column")
		}
	}
	for i, lc := range layerConfigs {
		spec, err := specFromConfig(lc, uint64(srid))
		if err != nil {
			db.Close()
			return nil, fmt.Errorf("duckdb: layer %d: %w", i, err)
		}
		if _, dup := p.layers[spec.name]; dup {
			db.Close()
			return nil, fmt.Errorf("duckdb: layer %q is defined twice", spec.name)
		}
		l, err := newLayer(ctx, db, spec)
		if err != nil {
			db.Close()
			return nil, fmt.Errorf("duckdb: layer %q: %w", spec.name, err)
		}
		p.layers[l.name] = l
	}
	for _, n := range p.names() {
		l := p.layers[n]
		log.Infof("duckdb: layer %q: EPSG:%d, %d tags", n, l.srid, len(l.tags))
	}

	providersMu.Lock()
	providers = append(providers, p)
	providersMu.Unlock()
	return p, nil
}

// Open opens a database file, or an in-memory database when path is empty, and
// runs the init statements once.
//
// The driver calls its init function for every connection of the pool, and a
// statement such as ATTACH or CREATE VIEW changes the whole database and fails
// the second time. So the statements run in full on the first connection only.
// USE and SET act on one connection, and are run again on each later one.
func Open(path string, readOnly bool, initSQL []string) (*sql.DB, error) {
	dsn := path
	if path != "" && readOnly {
		dsn += "?access_mode=read_only"
	}
	var (
		mu   sync.Mutex
		done bool
	)
	connector, err := duck.NewConnector(dsn, func(execer driver.ExecerContext) error {
		mu.Lock()
		defer mu.Unlock()
		for _, stmt := range initSQL {
			if done && !perConnection(stmt) {
				continue
			}
			if _, err := execer.ExecContext(context.Background(), stmt, nil); err != nil {
				return fmt.Errorf("init statement %q: %w", stmt, err)
			}
		}
		done = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// perConnection reports whether an init statement acts on the connection that
// runs it, and so has to be run on every connection: USE and SET.
func perConnection(stmt string) bool {
	word, _, _ := strings.Cut(strings.TrimSpace(stmt), " ")
	word = strings.ToUpper(word)
	return word == "USE" || word == "SET"
}

// Table is a table or view with a GEOMETRY column.
type Table struct {
	Layer     string // the layer name the provider gives it by default
	Ref       string // the quoted name to put in a query
	GeomField string
}

func quote(ident string) string { return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"` }

// GeometryTables lists the tables and views that have a GEOMETRY column, in
// the database and in everything attached to it. A layer is named after its
// table, with the schema and then the database in front when names collide.
func GeometryTables(ctx context.Context, db *sql.DB) ([]Table, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT table_catalog, table_schema, table_name, column_name
		FROM information_schema.columns
		WHERE upper(data_type) LIKE 'GEOMETRY%' AND table_catalog NOT IN ('system', 'temp')
		ORDER BY table_catalog, table_schema, table_name, ordinal_position`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type found struct{ catalog, schema, table, column string }
	var all []found
	seen := map[string]bool{}
	for rows.Next() {
		var f found
		if err := rows.Scan(&f.catalog, &f.schema, &f.table, &f.column); err != nil {
			return nil, err
		}
		key := f.catalog + "\x00" + f.schema + "\x00" + f.table
		if seen[key] {
			continue // the first geometry column of a table is the layer's
		}
		seen[key] = true
		all = append(all, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	byTable, bySchema := map[string]int{}, map[string]int{}
	for _, f := range all {
		byTable[f.table]++
		bySchema[f.schema+"\x00"+f.table]++
	}
	var out []Table
	for _, f := range all {
		name := f.table
		switch {
		case bySchema[f.schema+"\x00"+f.table] > 1:
			name = f.catalog + "_" + f.schema + "_" + f.table
		case byTable[f.table] > 1:
			name = f.schema + "_" + f.table
		}
		out = append(out, Table{
			Layer:     layerName(name),
			Ref:       quote(f.catalog) + "." + quote(f.schema) + "." + quote(f.table),
			GeomField: f.column,
		})
	}
	return out, nil
}

// layerName keeps letters, digits, underscores and hyphens, because a map
// layer names its source as provider.layer.
func layerName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "table"
	}
	return b.String()
}

type layerSpec struct {
	name      string
	table     string
	sql       string
	geomField string
	idField   string
	fields    []string // nil: every column that can be a tag
	srid      uint64
	geomType  string
}

func specFromConfig(lc dict.Dicter, srid uint64) (layerSpec, error) {
	var s layerSpec
	var err error
	if s.name, err = lc.String(ConfigKeyLayerName, nil); err != nil {
		return s, err
	}
	empty := ""
	if s.table, err = lc.String(ConfigKeyTablename, &empty); err != nil {
		return s, err
	}
	if s.sql, err = lc.String(ConfigKeySQL, &empty); err != nil {
		return s, err
	}
	if s.geomField, err = lc.String(ConfigKeyGeomField, &empty); err != nil {
		return s, err
	}
	if s.idField, err = lc.String(ConfigKeyGeomIDField, &empty); err != nil {
		return s, err
	}
	if s.geomType, err = lc.String(ConfigKeyGeomType, &empty); err != nil {
		return s, err
	}
	if _, ok := lc.Interface(ConfigKeyFields); ok {
		if s.fields, err = lc.StringSlice(ConfigKeyFields); err != nil {
			return s, err
		}
		if s.fields == nil {
			s.fields = []string{}
		}
	}
	u := uint(srid)
	if u, err = lc.Uint(ConfigKeySRID, &u); err != nil {
		return s, err
	}
	s.srid = uint64(u)
	switch {
	case s.table == "" && s.sql == "":
		s.table = quote(s.name)
	case s.table != "" && s.sql != "":
		return s, fmt.Errorf("layer %q: give %q or %q, not both", s.name, ConfigKeyTablename, ConfigKeySQL)
	}
	if s.sql != "" && !strings.Contains(s.sql, bboxToken) {
		return s, fmt.Errorf("layer %q: the sql has no %s token, so every tile would read every row", s.name, bboxToken)
	}
	return s, nil
}

type columnInfo struct{ name, typ string }

// describe lists the columns a query returns.
func describe(ctx context.Context, db *sql.DB, query string) ([]columnInfo, error) {
	rows, err := db.QueryContext(ctx, "SELECT column_name, column_type FROM (DESCRIBE "+query+")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []columnInfo
	for rows.Next() {
		var c columnInfo
		if err := rows.Scan(&c.name, &c.typ); err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}

func isGeometry(typ string) bool { return strings.HasPrefix(strings.ToUpper(typ), "GEOMETRY") }

// tagType gives the TileJSON type of a column that can be a tag, or "".
func tagType(typ string) string {
	t := strings.ToUpper(typ)
	if i := strings.IndexByte(t, '('); i > 0 && !strings.HasSuffix(t, "]") {
		t = t[:i] // DECIMAL(18,3), VARCHAR(10)
	}
	switch t {
	case "BOOLEAN":
		return "Boolean"
	case "TINYINT", "SMALLINT", "INTEGER", "BIGINT", "UTINYINT", "USMALLINT", "UINTEGER", "UBIGINT", "FLOAT", "DOUBLE", "DECIMAL":
		return "Number"
	case "VARCHAR", "DATE", "TIMESTAMP", "TIMESTAMP WITH TIME ZONE", "TIMESTAMP_S", "TIMESTAMP_MS", "TIMESTAMP_NS", "UUID", "HUGEINT", "UHUGEINT", "JSON", "TIME":
		return "String"
	}
	if strings.HasPrefix(t, "ENUM") {
		return "String"
	}
	return ""
}

var crsCode = regexp.MustCompile(`(?i)GEOMETRY\('([^']*)'\)`)

// sridOf reads the CRS of a column type such as GEOMETRY('EPSG:3857'). It is 0
// when the type states none or one that is not recognised.
func sridOf(typ string) uint64 {
	m := crsCode.FindStringSubmatch(typ)
	if m == nil {
		return 0
	}
	code := strings.ToUpper(strings.TrimSpace(m[1]))
	switch code {
	case "OGC:CRS84", "OGC:CRS83", "CRS84":
		return 4326
	}
	if rest, ok := strings.CutPrefix(code, "EPSG:"); ok {
		if n, err := strconv.ParseUint(rest, 10, 32); err == nil {
			return n
		}
	}
	return 0
}

// world stands in for the tokens when a query is described at start up.
var world = tokens{box: [4]float64{-180, -85, 180, 85}, pixel: [2]float64{1, 1}}

func newLayer(ctx context.Context, db *sql.DB, spec layerSpec) (*Layer, error) {
	l := &Layer{name: spec.name, idIdx: -1}
	query := spec.sql
	if query == "" {
		// Find the columns of the table first, then select only the ones the layer uses.
		cols, err := describe(ctx, db, "SELECT * FROM "+spec.table)
		if err != nil {
			return nil, err
		}
		geomField := spec.geomField
		if geomField == "" {
			for _, c := range cols {
				if isGeometry(c.typ) {
					geomField = c.name
					break
				}
			}
		}
		if geomField == "" {
			return nil, errors.New("the table has no GEOMETRY column")
		}
		sel := []string{quote(geomField)}
		have := map[string]bool{geomField: true}
		add := func(name string) {
			if !have[name] {
				have[name] = true
				sel = append(sel, quote(name))
			}
		}
		if spec.idField != "" {
			add(spec.idField)
		}
		if spec.fields == nil {
			for _, c := range cols {
				if tagType(c.typ) != "" {
					add(c.name)
				}
			}
		} else {
			for _, f := range spec.fields {
				add(f)
			}
		}
		spec.geomField = geomField
		query = "SELECT " + strings.Join(sel, ", ") + " FROM " + spec.table + " WHERE " + quote(geomField) + " && " + bboxToken
	}
	l.sql = query

	cols, err := describe(ctx, db, world.replace(query))
	if err != nil {
		return nil, err
	}
	l.geomIdx = -1
	for i, c := range cols {
		if (spec.geomField == "" && isGeometry(c.typ)) || (spec.geomField != "" && c.name == spec.geomField) {
			l.geomIdx = i
			break
		}
	}
	if l.geomIdx < 0 {
		if spec.geomField != "" {
			return nil, fmt.Errorf("the query returns no column %q", spec.geomField)
		}
		return nil, fmt.Errorf("the query returns no GEOMETRY column; set %q", ConfigKeyGeomField)
	}
	if t := strings.ToUpper(cols[l.geomIdx].typ); !isGeometry(t) && t != "BLOB" {
		return nil, fmt.Errorf("column %q is %s; a geometry column must be GEOMETRY, or a BLOB of WKB", cols[l.geomIdx].name, cols[l.geomIdx].typ)
	}

	l.srid = spec.srid
	if l.srid == 0 {
		if l.srid = sridOf(cols[l.geomIdx].typ); l.srid == 0 {
			l.srid = tegola.WGS84
		}
	}
	if l.srid != tegola.WGS84 && l.srid != tegola.WebMercator {
		return nil, fmt.Errorf("EPSG:%d is not supported; the data must be in EPSG:4326 or EPSG:3857 (ST_Transform it in the sql)", l.srid)
	}

	if spec.idField != "" {
		for i, c := range cols {
			if c.name != spec.idField {
				continue
			}
			switch strings.ToUpper(c.typ) {
			case "TINYINT", "SMALLINT", "INTEGER", "BIGINT", "UTINYINT", "USMALLINT", "UINTEGER", "UBIGINT":
				l.idIdx = i
			default:
				return nil, fmt.Errorf("id field %q is %s, not an integer", c.name, c.typ)
			}
		}
		if l.idIdx < 0 {
			return nil, fmt.Errorf("id field %q is not a column of the result", spec.idField)
		}
	}

	want := map[string]bool{}
	for _, f := range spec.fields {
		want[f] = true
	}
	for i, c := range cols {
		if i == l.geomIdx || i == l.idIdx {
			continue
		}
		tt := tagType(c.typ)
		if spec.fields != nil && spec.sql == "" {
			if !want[c.name] {
				continue
			}
			if tt == "" {
				return nil, fmt.Errorf("field %q has a type that cannot be a tag (%s)", c.name, c.typ)
			}
		}
		if tt == "" {
			continue
		}
		delete(want, c.name)
		l.tags = append(l.tags, tag{name: c.name, idx: i, typeName: tt})
	}
	if spec.sql == "" {
		for f := range want {
			return nil, fmt.Errorf("field %q is not a column of the table", f)
		}
	}

	if spec.geomType != "" {
		if l.geomType = geomTypeNamed(spec.geomType); l.geomType == nil {
			return nil, fmt.Errorf("geometry_type %q is not known", spec.geomType)
		}
	} else {
		l.geomType = sampleType(ctx, db, world.replace(query), l.geomIdx, len(cols))
	}
	return l, nil
}

func geomTypeNamed(s string) geom.Geometry {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "point":
		return geom.Point{}
	case "multipoint":
		return geom.MultiPoint{}
	case "linestring":
		return geom.LineString{}
	case "multilinestring":
		return geom.MultiLineString{}
	case "polygon":
		return geom.Polygon{}
	case "multipolygon":
		return geom.MultiPolygon{}
	}
	return nil
}

// sampleType takes the geometry type from the first row of the layer, or nil.
func sampleType(ctx context.Context, db *sql.DB, query string, geomIdx, ncols int) geom.Geometry {
	rows, err := db.QueryContext(ctx, "SELECT * FROM ("+query+") LIMIT 1")
	if err != nil {
		return nil
	}
	defer rows.Close()
	if !rows.Next() {
		return nil
	}
	vals := make([]any, ncols)
	ptrs := make([]any, ncols)
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if rows.Scan(ptrs...) != nil {
		return nil
	}
	wkb, _ := vals[geomIdx].([]byte)
	g, err := geoparquet.DecodeWKB(wkb)
	if err != nil {
		return nil
	}
	switch g.(type) {
	case geom.Point:
		return geom.Point{}
	case geom.MultiPoint:
		return geom.MultiPoint{}
	case geom.LineString:
		return geom.LineString{}
	case geom.MultiLineString:
		return geom.MultiLineString{}
	case geom.Polygon:
		return geom.Polygon{}
	case geom.MultiPolygon:
		return geom.MultiPolygon{}
	}
	return nil
}

// tokens are the values of one tile.
type tokens struct {
	box     [4]float64 // the buffered extent in the layer's CRS
	pixel   [2]float64 // width and height of a pixel in the layer's CRS
	z, x, y uint
}

func num(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func (t tokens) replace(query string) string {
	b := t.box
	// The envelope is written as a literal so that the core && operator works without the spatial extension.
	env := fmt.Sprintf("'POLYGON((%s %s, %s %s, %s %s, %s %s, %s %s))'::GEOMETRY",
		num(b[0]), num(b[1]), num(b[2]), num(b[1]), num(b[2]), num(b[3]), num(b[0]), num(b[3]), num(b[0]), num(b[1]))
	return strings.NewReplacer(
		bboxToken, env,
		zoomToken, strconv.FormatUint(uint64(t.z), 10),
		zToken, strconv.FormatUint(uint64(t.z), 10),
		xToken, strconv.FormatUint(uint64(t.x), 10),
		yToken, strconv.FormatUint(uint64(t.y), 10),
		pixelWidthToken, num(t.pixel[0]),
		pixelHeightToken, num(t.pixel[1]),
	).Replace(query)
}

func (p *Provider) names() []string {
	names := make([]string, 0, len(p.layers))
	for n := range p.layers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Layers lists the layers.
func (p *Provider) Layers() ([]provider.LayerInfo, error) {
	ls := make([]provider.LayerInfo, 0, len(p.layers))
	for _, n := range p.names() {
		ls = append(ls, p.layers[n])
	}
	return ls, nil
}

// LayerFields lists a layer's tags and their types, for TileJSON.
func (p *Provider) LayerFields(ctx context.Context, layerName string) (map[string]any, error) {
	l, ok := p.layers[layerName]
	if !ok {
		return nil, fmt.Errorf("duckdb: layer %q not found", layerName)
	}
	fields := make(map[string]any, len(l.tags))
	for _, t := range l.tags {
		fields[t.name] = t.typeName
	}
	return fields, nil
}

// extent converts a Web Mercator extent to the layer's CRS.
func (l *Layer) extent(ext *geom.Extent, srid uint64) ([4]float64, error) {
	b := [4]float64{ext.MinX(), ext.MinY(), ext.MaxX(), ext.MaxY()}
	if srid == l.srid {
		return b, nil
	}
	if srid != tegola.WebMercator {
		return b, fmt.Errorf("duckdb: a tile in EPSG:%d cannot be read from a layer in EPSG:%d", srid, l.srid)
	}
	lo, err := basic.FromWebMercator(l.srid, geom.Point{b[0], b[1]})
	if err != nil {
		return b, err
	}
	hi, err := basic.FromWebMercator(l.srid, geom.Point{b[2], b[3]})
	if err != nil {
		return b, err
	}
	p0, p1 := lo.(geom.Point), hi.(geom.Point)
	return [4]float64{p0[0], p0[1], p1[0], p1[1]}, nil
}

// TileFeatures runs the layer's query for the tile and passes the rows to fn.
func (p *Provider) TileFeatures(ctx context.Context, layer string, tile provider.Tile, params provider.Params, fn func(f *provider.Feature) error) error {
	l, ok := p.layers[layer]
	if !ok {
		return fmt.Errorf("duckdb: layer %q not found", layer)
	}
	var tk tokens
	var err error
	if tk.box, err = l.extent(tile.BufferedExtent()); err != nil {
		return err
	}
	plain, err := l.extent(tile.Extent())
	if err != nil {
		return err
	}
	tk.pixel = [2]float64{(plain[2] - plain[0]) / 256, (plain[3] - plain[1]) / 256}
	z, x, y := tile.ZXY()
	tk.z, tk.x, tk.y = uint(z), x, y

	rows, err := p.db.QueryContext(ctx, tk.replace(l.sql))
	if err != nil {
		return fmt.Errorf("duckdb: layer %q: %w", layer, err)
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return err
	}
	vals := make([]any, len(names))
	ptrs := make([]any, len(names))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var n uint64
	bad := 0
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return fmt.Errorf("duckdb: layer %q: %w", layer, err)
		}
		n++
		wkb, _ := vals[l.geomIdx].([]byte)
		if wkb == nil {
			continue
		}
		g, err := geoparquet.DecodeWKB(wkb)
		if err != nil {
			if bad == 0 {
				log.Errorf("duckdb: layer %q: a geometry could not be read: %v", layer, err)
			}
			bad++
			continue
		}
		f := provider.Feature{ID: n, Geometry: g, SRID: l.srid, Tags: make(map[string]any, len(l.tags))}
		if l.idIdx >= 0 {
			if id, ok := asUint(vals[l.idIdx]); ok {
				f.ID = id
			}
		}
		for _, t := range l.tags {
			if v, ok := tagValue(vals[t.idx]); ok {
				f.Tags[t.name] = v
			}
		}
		if err := fn(&f); err != nil {
			return err
		}
	}
	return rows.Err()
}

func asUint(v any) (uint64, bool) {
	switch x := v.(type) {
	case int8:
		return uint64(x), true
	case int16:
		return uint64(x), true
	case int32:
		return uint64(x), true
	case int64:
		return uint64(x), true
	case uint8:
		return uint64(x), true
	case uint16:
		return uint64(x), true
	case uint32:
		return uint64(x), true
	case uint64:
		return x, true
	}
	return 0, false
}

// tagValue converts a scanned value to one a vector tile can hold.
func tagValue(v any) (any, bool) {
	switch x := v.(type) {
	case nil:
		return nil, false
	case bool, string, int64, uint64, float64:
		return x, true
	case int8:
		return int64(x), true
	case int16:
		return int64(x), true
	case int32:
		return int64(x), true
	case uint8:
		return uint64(x), true
	case uint16:
		return uint64(x), true
	case uint32:
		return uint64(x), true
	case float32:
		return float64(x), true
	case time.Time:
		if x.Hour() == 0 && x.Minute() == 0 && x.Second() == 0 && x.Nanosecond() == 0 {
			return x.Format("2006-01-02"), true
		}
		return x.UTC().Format(time.RFC3339Nano), true
	case duck.Decimal:
		return x.Float64(), true
	case *big.Int:
		return x.String(), true
	case []byte:
		if len(x) == 16 { // a UUID
			return fmt.Sprintf("%x-%x-%x-%x-%x", x[0:4], x[4:6], x[6:8], x[8:10], x[10:16]), true
		}
		return nil, false
	case fmt.Stringer:
		return x.String(), true
	}
	return nil, false
}

// Close closes the database.
func (p *Provider) Close() error { return p.db.Close() }

// Cleanup closes every provider's database.
func Cleanup() {
	providersMu.Lock()
	defer providersMu.Unlock()
	for _, p := range providers {
		p.Close()
	}
	providers = nil
}
