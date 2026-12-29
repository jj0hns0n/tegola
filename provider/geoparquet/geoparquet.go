// Package geoparquet serves GeoParquet files as tile layers.
//
// Each layer is one Parquet file. The geometry column, its coordinate
// reference system and its bounding box columns are taken from the file: the
// GeoParquet "geo" metadata (versions 1.0, 1.1 and 2.0), or the Parquet
// GEOMETRY and GEOGRAPHY types when there is no such metadata.
//
// A tile is answered without a database. Row groups whose bounding box misses
// the tile are skipped from the footer alone. For the others the provider
// keeps the bounding box of every row in memory (16 bytes a row, read once
// from the bounding box columns, or from the geometries when the file has
// none), picks the rows that meet the tile, and reads only the pages of the
// geometry and attribute columns that hold those rows.
package geoparquet

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/go-spatial/geom"
	"github.com/parquet-go/parquet-go"

	"github.com/go-spatial/tegola"
	"github.com/go-spatial/tegola/basic"
	"github.com/go-spatial/tegola/dict"
	"github.com/go-spatial/tegola/internal/log"
	"github.com/go-spatial/tegola/provider"
)

const Name = "geoparquet"

// config keys
const (
	ConfigKeyLayers      = "layers"
	ConfigKeyLayerName   = "name"
	ConfigKeyFilePath    = "filepath"
	ConfigKeyGeomField   = "geom_fieldname"
	ConfigKeyGeomIDField = "id_fieldname"
	ConfigKeyFields      = "fields"
	ConfigKeySRID        = "srid"
	ConfigKeyMinPixels   = "min_feature_pixels"
	ConfigKeyCacheMB     = "index_cache_mb"
)

// DefaultCacheMB is the memory the row bounding boxes may take, for all layers
// of a provider. At 16 bytes a row it covers 16 million rows.
const DefaultCacheMB = 256

func init() {
	provider.Register(provider.TypeStd.Prefix()+Name, NewTileProvider, Cleanup)
}

// Provider serves the layers of one [[providers]] entry.
type Provider struct {
	layers map[string]*Layer
	cache  *Cache
}

var (
	providersMu sync.Mutex
	providers   []*Provider
)

// NewTileProvider reads the config and opens every layer's file.
//
//	[[providers]]
//	name = "overture"
//	type = "geoparquet"
//	index_cache_mb = 256                # optional
//
//	  [[providers.layers]]
//	  name = "buildings"
//	  filepath = "data/buildings.parquet"
//	  geom_fieldname = "geometry"       # optional: the file's primary geometry column
//	  id_fieldname = "fid"              # optional: an integer column; the row number otherwise
//	  fields = ["names.primary", "height"]  # optional: every column that can be a tag otherwise
//	  srid = 4326                       # optional: for a file that does not say
//	  min_feature_pixels = 0.5          # optional: drop lines and polygons smaller than this
func NewTileProvider(config dict.Dicter, maps []provider.Map) (provider.Tiler, error) {
	mb := uint(DefaultCacheMB)
	mb, err := config.Uint(ConfigKeyCacheMB, &mb)
	if err != nil {
		return nil, err
	}
	p := &Provider{
		layers: map[string]*Layer{},
		cache:  newCache(int64(mb) << 20),
	}

	layers, err := config.MapSlice(ConfigKeyLayers)
	if err != nil {
		return nil, err
	}
	if len(layers) == 0 {
		return nil, errors.New("geoparquet: the provider has no layers")
	}
	for i, lc := range layers {
		name, err := lc.String(ConfigKeyLayerName, nil)
		if err != nil {
			p.Close()
			return nil, fmt.Errorf("geoparquet: layer %d: %w", i, err)
		}
		l, err := layerFromConfig(name, lc, p.cache)
		if err != nil {
			p.Close()
			return nil, fmt.Errorf("geoparquet: layer %q: %w", name, err)
		}
		if _, dup := p.layers[name]; dup {
			l.close()
			p.Close()
			return nil, fmt.Errorf("geoparquet: layer %q is defined twice", name)
		}
		p.layers[name] = l
		log.Infof("geoparquet: layer %q: %v, %d rows in %d row groups, EPSG:%d, %s", name, l.path, l.file.NumRows(), len(l.groups), l.srid, l.indexNote())
	}

	providersMu.Lock()
	providers = append(providers, p)
	providersMu.Unlock()
	return p, nil
}

func layerFromConfig(name string, lc dict.Dicter, cache *Cache) (*Layer, error) {
	path, err := lc.String(ConfigKeyFilePath, nil)
	if err != nil {
		return nil, err
	}
	empty := ""
	geomName, err := lc.String(ConfigKeyGeomField, &empty)
	if err != nil {
		return nil, err
	}
	idName, err := lc.String(ConfigKeyGeomIDField, &empty)
	if err != nil {
		return nil, err
	}
	var fields []string
	if _, ok := lc.Interface(ConfigKeyFields); ok {
		if fields, err = lc.StringSlice(ConfigKeyFields); err != nil {
			return nil, err
		}
		if fields == nil {
			fields = []string{}
		}
	}
	zero := uint(0)
	srid, err := lc.Uint(ConfigKeySRID, &zero)
	if err != nil {
		return nil, err
	}
	none := 0.0
	minPixels, err := lc.Float(ConfigKeyMinPixels, &none)
	if err != nil {
		return nil, err
	}
	return openLayer(name, path, geomName, idName, fields, uint64(srid), minPixels, cache)
}

// indexNote says where the layer's bounding boxes come from, for the log.
func (l *Layer) indexNote() string {
	known := 0
	for i := range l.groups {
		if l.groups[i].known {
			known++
		}
	}
	rows := "row boxes from the geometries"
	if l.cover != nil {
		rows = "row boxes from the bounding box columns"
	}
	return fmt.Sprintf("%d of %d row groups have a box in the footer, %s", known, len(l.groups), rows)
}

func (l *Layer) close() {
	if l.closer != nil {
		l.closer.Close()
	}
}

// Close closes the provider's files.
func (p *Provider) Close() error {
	for _, l := range p.layers {
		l.close()
	}
	return nil
}

// Cleanup closes every provider's files.
func Cleanup() {
	providersMu.Lock()
	defer providersMu.Unlock()
	for _, p := range providers {
		p.Close()
	}
	providers = nil
}

// Layers lists the layers.
func (p *Provider) Layers() ([]provider.LayerInfo, error) {
	ls := make([]provider.LayerInfo, 0, len(p.layers))
	for _, l := range p.layers {
		ls = append(ls, l)
	}
	return ls, nil
}

// LayerFields lists a layer's tags and their types, for TileJSON.
func (p *Provider) LayerFields(ctx context.Context, layerName string) (map[string]any, error) {
	l, ok := p.layers[layerName]
	if !ok {
		return nil, fmt.Errorf("geoparquet: layer %q not found", layerName)
	}
	fields := make(map[string]any, len(l.fields))
	for _, f := range l.fields {
		fields[f.name] = f.typeName
	}
	return fields, nil
}

// TileFeatures passes the features that meet the tile to fn.
func (p *Provider) TileFeatures(ctx context.Context, layer string, tile provider.Tile, params provider.Params, fn func(f *provider.Feature) error) error {
	l, ok := p.layers[layer]
	if !ok {
		return fmt.Errorf("geoparquet: layer %q not found", layer)
	}
	return l.Features(ctx, tile, fn)
}

// extent converts a Web Mercator extent to the layer's CRS.
func (l *Layer) extent(ext *geom.Extent, srid uint64) (box, error) {
	b := box{ext.MinX(), ext.MinY(), ext.MaxX(), ext.MaxY()}
	if srid == l.srid {
		return b, nil
	}
	if srid != tegola.WebMercator {
		return b, fmt.Errorf("geoparquet: a tile in EPSG:%d cannot be read from a layer in EPSG:%d", srid, l.srid)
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
	return box{p0[0], p0[1], p1[0], p1[1]}, nil
}

// selectRows appends the rows whose box meets the wanted box. A line or polygon
// whose box is smaller than minSize on both sides is left out; points are kept.
func selectRows(rows []int64, boxes []float32, want *box, minSize float64) []int64 {
	// Widen the test by one float32 step, so that the rounding of the wanted box cannot lose a row.
	x0, y0, x1, y1 := down32(want[0]), down32(want[1]), up32(want[2]), up32(want[3])
	for i := 0; i+3 < len(boxes); i += 4 {
		b := boxes[i : i+4 : i+4]
		// A NaN box fails every comparison, so a row without a geometry is never chosen.
		if !(b[0] <= x1 && b[2] >= x0 && b[1] <= y1 && b[3] >= y0) {
			continue
		}
		if minSize > 0 {
			// The boxes are float32 rounded outward, so a point whose coordinates are not
			// exact in float32 has a box one step wide. That is still a point.
			point := b[2] <= math.Nextafter32(b[0], inf32) && b[3] <= math.Nextafter32(b[1], inf32)
			w, h := float64(b[2]-b[0]), float64(b[3]-b[1])
			if !point && w < minSize && h < minSize {
				continue
			}
		}
		rows = append(rows, int64(i/4))
	}
	return rows
}

// emit reads the chosen rows of a row group and passes them to fn.
func (l *Layer) emit(ctx context.Context, g *group, rows []int64, fn func(f *provider.Feature) error) error {
	chunks := g.rg.ColumnChunks()
	feats := make([]provider.Feature, len(rows))
	bad := 0
	err := readRows(ctx, chunks[l.geomCol.Index()], rows, func(k int, v parquet.Value) error {
		if v.IsNull() {
			return nil
		}
		geo, err := decodeWKB(v.ByteArray())
		if err != nil {
			if bad == 0 {
				log.Errorf("geoparquet: layer %q: row %d: %v", l.name, g.first+rows[k], err)
			}
			bad++
			return nil
		}
		feats[k].Geometry = geo
		return nil
	})
	if err != nil {
		return fmt.Errorf("geoparquet: layer %q: reading geometries: %w", l.name, err)
	}
	if bad > 1 {
		log.Errorf("geoparquet: layer %q: %d geometries of this row group could not be read", l.name, bad)
	}

	for k := range feats {
		feats[k].ID = uint64(g.first + rows[k] + l.idOffset)
		feats[k].SRID = l.srid
		feats[k].Tags = make(map[string]interface{}, len(l.fields))
	}
	if l.idCol != nil {
		err := readRows(ctx, chunks[l.idCol.Index()], rows, func(k int, v parquet.Value) error {
			if v.IsNull() {
				return nil
			}
			if v.Kind() == parquet.Int32 {
				feats[k].ID = uint64(v.Int32())
			} else {
				feats[k].ID = uint64(v.Int64())
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("geoparquet: layer %q: reading ids: %w", l.name, err)
		}
	}
	for i := range l.fields {
		fd := &l.fields[i]
		err := readRows(ctx, chunks[fd.col.Index()], rows, func(k int, v parquet.Value) error {
			if feats[k].Geometry == nil || v.IsNull() {
				return nil
			}
			feats[k].Tags[fd.name] = fd.conv(v)
			return nil
		})
		if err != nil {
			return fmt.Errorf("geoparquet: layer %q: reading field %q: %w", l.name, fd.name, err)
		}
	}

	for k := range feats {
		if feats[k].Geometry == nil {
			continue
		}
		if err := fn(&feats[k]); err != nil {
			return err
		}
	}
	return nil
}

// Features passes the features of the file that meet the tile to fn.
func (l *Layer) Features(ctx context.Context, tile provider.Tile, fn func(f *provider.Feature) error) error {
	want, err := l.extent(tile.BufferedExtent())
	if err != nil {
		return err
	}
	var minSize float64
	if l.minPixels > 0 {
		plain, err := l.extent(tile.Extent())
		if err != nil {
			return err
		}
		minSize = l.minPixels * (plain[2] - plain[0]) / 256
	}

	var rows []int64
	for gi := range l.groups {
		if err := ctx.Err(); err != nil {
			return err
		}
		g := &l.groups[gi]
		if g.known && !g.box.intersects(&want) {
			continue
		}
		boxes, err := l.rowBoxes(ctx, gi)
		if err != nil {
			return fmt.Errorf("geoparquet: layer %q: reading the bounding boxes of row group %d: %w", l.name, gi, err)
		}
		rows = selectRows(rows[:0], boxes, &want, minSize)
		rows = dropDeleted(rows, g.first, l.deleted)
		if len(rows) == 0 {
			continue
		}
		if err := l.emit(ctx, g, rows, fn); err != nil {
			return err
		}
	}
	return nil
}

var inf32 = float32(math.Inf(1))
