package ducklake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-spatial/geom"
)

// lake is what the catalog says at one snapshot.
type lake struct {
	snapshot int64
	dataPath string
	tables   []*table
}

type table struct {
	id      int64
	schema  string
	name    string
	dir     string // where the table's files are, ending in a separator
	columns []column
	files   []*dataFile
	// stats holds the table wide statistics of the geometry columns, by column id
	stats map[int64]geoStats
	// inlined is the number of live rows held in the catalog and not in a file
	inlined int64
}

type column struct {
	id   int64
	name string
	typ  string
}

type dataFile struct {
	id         int64
	path       string
	format     string
	rows       int64
	rowIDStart int64
	// deletePath and deleteFormat name the file's delete file, when it has one
	deletePath   string
	deleteFormat string
	// deleted are the rows the catalog itself lists as deleted (inlined deletes)
	deleted []int64
	// stats holds the statistics of the file's geometry columns, by column id
	stats map[int64]geoStats
}

// geoStats is the extra_stats JSON of a geometry column.
type geoStats struct {
	box   [4]float64 // xmin, ymin, xmax, ymax
	known bool
	types []string
}

func parseGeoStats(raw string) (geoStats, bool) {
	var doc struct {
		BBox *struct {
			XMin, XMax, YMin, YMax *float64
		} `json:"bbox"`
		Types []string `json:"types"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil || (doc.BBox == nil && doc.Types == nil) {
		return geoStats{}, false
	}
	s := geoStats{types: doc.Types}
	if b := doc.BBox; b != nil && b.XMin != nil && b.XMax != nil && b.YMin != nil && b.YMax != nil {
		s.box = [4]float64{*b.XMin, *b.YMin, *b.XMax, *b.YMax}
		s.known = s.box[0] <= s.box[2] && s.box[1] <= s.box[3] &&
			!math.IsNaN(s.box[0]) && !math.IsNaN(s.box[1]) && !math.IsNaN(s.box[2]) && !math.IsNaN(s.box[3])
	}
	return s, true
}

// geomTypeOf maps the "types" of the statistics to a geometry, or nil when the
// column mixes kinds or the statistics do not say.
func geomTypeOf(types []string) geom.Geometry {
	base, multi := "", false
	for _, t := range types {
		t = strings.ToLower(strings.TrimSpace(t))
		for _, suffix := range []string{"_zm", "_z", "_m", " zm", " z", " m"} {
			t = strings.TrimSuffix(t, suffix)
		}
		if rest, ok := strings.CutPrefix(t, "multi"); ok {
			t, multi = rest, true
		}
		if base != "" && base != t {
			return nil
		}
		base = t
	}
	switch base {
	case "point":
		if multi {
			return geom.MultiPoint{}
		}
		return geom.Point{}
	case "linestring":
		if multi {
			return geom.MultiLineString{}
		}
		return geom.LineString{}
	case "polygon":
		if multi {
			return geom.MultiPolygon{}
		}
		return geom.Polygon{}
	}
	return nil
}

func isGeometry(typ string) bool {
	t := strings.ToLower(typ)
	return t == "geometry" || strings.HasPrefix(t, "geometry(") || t == "geography" || strings.HasPrefix(t, "geography(")
}

// tagType gives the TileJSON type of a column that can be a tag, or "".
func tagType(typ string) string {
	switch t := strings.ToLower(typ); t {
	case "boolean":
		return "Boolean"
	case "int8", "int16", "int32", "int64", "uint8", "uint16", "uint32", "uint64", "float32", "float64":
		return "Number"
	case "varchar", "date", "timestamp", "timestamptz", "timestamp_s", "timestamp_ms", "timestamp_ns", "json":
		return "String"
	}
	return ""
}

// isRemote reports whether a path names something other than a local file.
func isRemote(p string) bool {
	i := strings.Index(p, "://")
	return i > 0 && !strings.ContainsAny(p[:i], `/\`)
}

// join adds a relative path to a base that ends in a separator.
func join(base, p string, relative bool) string {
	if !relative {
		return p
	}
	return base + p
}

// asDir makes a path end in a separator.
func asDir(p string) string {
	if p == "" || strings.HasSuffix(p, "/") || strings.HasSuffix(p, string(filepath.Separator)) {
		return p
	}
	return p + "/"
}

// loadLake reads the catalog at its newest snapshot. dataPath, when set,
// replaces the data_path the catalog records.
func loadLake(ctx context.Context, c catalog, dataPath string) (*lake, error) {
	rows, err := c.query(ctx, "ducklake_snapshot", []string{"max(snapshot_id)"}, "")
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 || !rows[0][0].Valid {
		return nil, errors.New("the catalog has no snapshot")
	}
	lk := &lake{snapshot: asInt(rows[0][0])}
	live := fmt.Sprintf("begin_snapshot <= %d AND (end_snapshot IS NULL OR end_snapshot > %d)", lk.snapshot, lk.snapshot)

	if dataPath == "" {
		rows, err = c.query(ctx, "ducklake_metadata", []string{"value"}, "key = 'data_path' AND scope IS NULL")
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return nil, errors.New("the catalog has no data_path; set data_path in the provider")
		}
		dataPath = rows[0][0].String
	}
	if !isRemote(dataPath) && !filepath.IsAbs(dataPath) {
		// DuckDB records the path as it was given, which may be relative to where the lake was made.
		// Next to the catalog file is the usual place.
		if d := c.dir(); d != "" {
			dataPath = filepath.Join(d, dataPath)
		}
	}
	lk.dataPath = asDir(dataPath)

	type schema struct{ name, dir string }
	schemas := map[int64]schema{}
	rows, err = c.query(ctx, "ducklake_schema", []string{"schema_id", "schema_name", "path", "path_is_relative"}, live)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		schemas[asInt(r[0])] = schema{r[1].String, asDir(join(lk.dataPath, r[2].String, asBool(r[3])))}
	}

	byID := map[int64]*table{}
	rows, err = c.query(ctx, "ducklake_table", []string{"table_id", "schema_id", "table_name", "path", "path_is_relative"}, live)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		s, ok := schemas[asInt(r[1])]
		if !ok {
			continue
		}
		t := &table{id: asInt(r[0]), schema: s.name, name: r[2].String, stats: map[int64]geoStats{}}
		t.dir = asDir(join(s.dir, r[3].String, asBool(r[4])))
		byID[t.id] = t
		lk.tables = append(lk.tables, t)
	}
	sort.Slice(lk.tables, func(i, j int) bool { return lk.tables[i].id < lk.tables[j].id })

	type ordered struct {
		column
		table, order int64
	}
	var cols []ordered
	rows, err = c.query(ctx, "ducklake_column", []string{"table_id", "column_id", "column_order", "column_name", "column_type"}, "parent_column IS NULL AND "+live)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		cols = append(cols, ordered{column{asInt(r[1]), r[3].String, r[4].String}, asInt(r[0]), asInt(r[2])})
	}
	sort.Slice(cols, func(i, j int) bool { return cols[i].order < cols[j].order })
	for _, col := range cols {
		if t := byID[col.table]; t != nil {
			t.columns = append(t.columns, col.column)
		}
	}

	// Only the tables with a geometry column matter from here on.
	geo := map[int64]bool{}
	for _, t := range lk.tables {
		for _, col := range t.columns {
			if isGeometry(col.typ) {
				geo[t.id] = true
			}
		}
	}
	if len(geo) == 0 {
		return lk, nil
	}
	ids := make([]string, 0, len(geo))
	for id := range geo {
		ids = append(ids, fmt.Sprint(id))
	}
	sort.Strings(ids)
	in := "table_id IN (" + strings.Join(ids, ", ") + ")"

	files := map[int64]*dataFile{}
	type orderedFile struct {
		*dataFile
		table int64
		order int64
	}
	var ofs []orderedFile
	rows, err = c.query(ctx, "ducklake_data_file", []string{"data_file_id", "table_id", "file_order", "path", "path_is_relative", "file_format", "record_count", "row_id_start"}, in+" AND "+live)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		t := byID[asInt(r[1])]
		if t == nil {
			continue
		}
		f := &dataFile{
			id: asInt(r[0]), path: join(t.dir, r[3].String, asBool(r[4])), format: strings.ToLower(r[5].String),
			rows: asInt(r[6]), rowIDStart: asInt(r[7]), stats: map[int64]geoStats{},
		}
		order := f.id
		if r[2].Valid {
			order = asInt(r[2])
		}
		files[f.id] = f
		ofs = append(ofs, orderedFile{f, t.id, order})
	}
	sort.Slice(ofs, func(i, j int) bool {
		if ofs[i].order != ofs[j].order {
			return ofs[i].order < ofs[j].order
		}
		return ofs[i].id < ofs[j].id
	})
	for _, f := range ofs {
		byID[f.table].files = append(byID[f.table].files, f.dataFile)
	}

	rows, err = c.query(ctx, "ducklake_delete_file", []string{"data_file_id", "table_id", "path", "path_is_relative", "format"}, in+" AND "+live)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		f, t := files[asInt(r[0])], byID[asInt(r[1])]
		if f == nil || t == nil {
			continue
		}
		f.deletePath = join(t.dir, r[2].String, asBool(r[3]))
		f.deleteFormat = strings.ToLower(r[4].String)
	}

	rows, err = c.query(ctx, "ducklake_file_column_stats", []string{"data_file_id", "column_id", "extra_stats"}, in+" AND extra_stats IS NOT NULL")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if f := files[asInt(r[0])]; f != nil {
			if s, ok := parseGeoStats(r[2].String); ok {
				f.stats[asInt(r[1])] = s
			}
		}
	}

	rows, err = c.query(ctx, "ducklake_table_column_stats", []string{"table_id", "column_id", "extra_stats"}, in+" AND extra_stats IS NOT NULL")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if t := byID[asInt(r[0])]; t != nil {
			if s, ok := parseGeoStats(r[2].String); ok {
				t.stats[asInt(r[1])] = s
			}
		}
	}

	// Rows deleted without a delete file are listed in a table of the catalog
	// named for the data table. It exists only once such a delete has happened.
	for _, t := range lk.tables {
		if !geo[t.id] {
			continue
		}
		rows, err := c.query(ctx, fmt.Sprintf("ducklake_inlined_delete_%d", t.id), []string{"file_id", "row_id"}, fmt.Sprintf("begin_snapshot <= %d", lk.snapshot))
		if err != nil {
			continue
		}
		for _, r := range rows {
			if f := files[asInt(r[0])]; f != nil {
				f.deleted = append(f.deleted, asInt(r[1]))
			}
		}
	}

	// Small inserts may be held in the catalog until they are flushed to a file.
	rows, err = c.query(ctx, "ducklake_inlined_data_tables", []string{"table_id", "table_name"}, in)
	if err == nil {
		for _, r := range rows {
			t := byID[asInt(r[0])]
			name := r[1].String
			if t == nil || !plainName(name) {
				continue
			}
			n, err := c.query(ctx, name, []string{"count(*)"}, live)
			if err == nil && len(n) == 1 {
				t.inlined += asInt(n[0][0])
			}
		}
	}
	return lk, nil
}

// plainName reports whether a table name read from the catalog is safe to put in a query.
func plainName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}
