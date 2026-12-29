package duckdb

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"

	"github.com/go-spatial/geom"

	"github.com/go-spatial/tegola/provider/geoparquet"
)

// boundsSample is how many rows of a table are read to find its extent.
const boundsSample = 200000

// FileConfig writes the [[providers]] block that serves every table of a
// database file that has a GEOMETRY column, for "tegola serve FILE". It
// returns the layer names and the extent of the data in EPSG:4326, which is
// taken from the first rows of each table and is nil when there are none.
func FileConfig(path, name string) (toml string, layers []string, bounds *geom.Extent, err error) {
	db, err := Open(path, true, nil)
	if err != nil {
		return "", nil, nil, err
	}
	defer db.Close()
	ctx := context.Background()
	tables, err := GeometryTables(ctx, db)
	if err != nil {
		return "", nil, nil, err
	}
	if len(tables) == 0 {
		return "", nil, nil, fmt.Errorf("no table of the database has a GEOMETRY column")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[[providers]]\nname = %q\ntype = %q\n%s = %q\n", name, Name, ConfigKeyDatabase, path)
	for _, t := range tables {
		l, err := newLayer(ctx, db, layerSpec{name: t.Layer, table: t.Ref, geomField: t.GeomField})
		if err != nil {
			fmt.Fprintf(&b, "\n  # %s is left out: %v\n", t.Ref, err)
			continue
		}
		fmt.Fprintf(&b, "\n  [[providers.layers]]\n  name = %q\n  %s = %q\n  %s = %q\n", t.Layer, ConfigKeyTablename, t.Ref, ConfigKeyGeomField, t.GeomField)
		if len(l.tags) > 0 {
			quoted := make([]string, len(l.tags))
			for i, tg := range l.tags {
				quoted[i] = fmt.Sprintf("%q", tg.name)
			}
			fmt.Fprintf(&b, "  fields = [%s]\n", strings.Join(quoted, ", "))
		}
		layers = append(layers, t.Layer)
		if l.srid == 4326 {
			if e := sampleExtent(ctx, db, t); e != nil {
				if bounds == nil {
					bounds = e
				} else {
					bounds.Add(e)
				}
			}
		}
	}
	if len(layers) == 0 {
		return "", nil, nil, fmt.Errorf("none of the tables with a GEOMETRY column can be served")
	}
	return b.String(), layers, bounds, nil
}

// sampleExtent is the extent of the first rows of a table.
func sampleExtent(ctx context.Context, db *sql.DB, t Table) *geom.Extent {
	rows, err := db.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %s LIMIT %d", quote(t.GeomField), t.Ref, boundsSample))
	if err != nil {
		return nil
	}
	defer rows.Close()
	e := [4]float64{math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)}
	for rows.Next() {
		var wkb []byte
		if rows.Scan(&wkb) != nil || wkb == nil {
			continue
		}
		if x, ok, err := geoparquet.WKBExtent(wkb); err == nil && ok {
			e[0], e[1] = math.Min(e[0], x[0]), math.Min(e[1], x[1])
			e[2], e[3] = math.Max(e[2], x[2]), math.Max(e[3], x[3])
		}
	}
	e[0], e[2] = math.Max(e[0], -180), math.Min(e[2], 180)
	e[1], e[3] = math.Max(e[1], -85.0511), math.Min(e[3], 85.0511)
	if !(e[0] <= e[2] && e[1] <= e[3]) {
		return nil
	}
	return &geom.Extent{e[0], e[1], e[2], e[3]}
}
