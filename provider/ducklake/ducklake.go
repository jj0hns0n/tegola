// Package ducklake serves the tables of a DuckLake as tile layers.
//
// A DuckLake keeps its tables as Parquet files and describes them in a catalog,
// which is a set of tables in a SQL database. The provider reads the catalog
// once at start up, at its newest snapshot, and makes a layer of every table
// that has a geometry column. A tile is then answered from the Parquet files
// alone, with the geoparquet provider's reader: the catalog's bounding box of
// each file decides which files are opened, and inside a file the row groups
// and rows are chosen as that provider chooses them.
//
// Deleted rows are left out (delete files and the deletes the catalog holds
// itself), a renamed column is found by its field id in files written under
// the old name, and the feature id is the table's row id.
package ducklake

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/go-spatial/geom"

	"github.com/go-spatial/tegola"
	"github.com/go-spatial/tegola/basic"
	"github.com/go-spatial/tegola/dict"
	"github.com/go-spatial/tegola/internal/log"
	"github.com/go-spatial/tegola/provider"
	"github.com/go-spatial/tegola/provider/geoparquet"
)

const Name = "ducklake"

// config keys
const (
	ConfigKeyCatalog       = "catalog"
	ConfigKeyCatalogSchema = "catalog_schema"
	ConfigKeyDataPath      = "data_path"
	ConfigKeySRID          = "srid"
	ConfigKeyMinPixels     = "min_feature_pixels"
	ConfigKeyCacheMB       = "index_cache_mb"
	ConfigKeyMaxOpenFiles  = "max_open_files"
	ConfigKeyLayers        = "layers"
	ConfigKeyLayerName     = "name"
	ConfigKeyTable         = "table"
	ConfigKeyGeomField     = "geom_fieldname"
	ConfigKeyGeomIDField   = "id_fieldname"
	ConfigKeyFields        = "fields"
)

// DefaultMaxOpenFiles is how many Parquet files a provider keeps open.
const DefaultMaxOpenFiles = 128

func init() {
	provider.Register(provider.TypeStd.Prefix()+Name, NewTileProvider, Cleanup)
}

// Provider serves the layers of one [[providers]] entry.
type Provider struct {
	layers   map[string]*Layer
	snapshot int64
	pool     *pool
}

// Layer is one table of the lake.
type Layer struct {
	name      string
	table     *table
	geomCol   column
	idCol     *column
	tags      []column
	srid      uint64
	fileSRID  uint64 // the srid the config gave, passed to files that do not say; 0 when not given
	minPixels float64
	geomType  geom.Geometry
	files     []*file
	cache     *geoparquet.Cache
}

func (l *Layer) Name() string            { return l.name }
func (l *Layer) GeomType() geom.Geometry { return l.geomType }
func (l *Layer) SRID() uint64            { return l.srid }

var (
	providersMu sync.Mutex
	providers   []*Provider
)

// NewTileProvider reads the catalog and makes the layers.
//
//	[[providers]]
//	name = "lake"
//	type = "ducklake"
//	catalog = "sqlite:metadata.sqlite"   # or postgres:dbname=lake host=db, or a .ducklake file
//	catalog_schema = "lake"              # optional: the schema that holds the ducklake_ tables
//	data_path = "/data/lake/"            # optional: in place of the catalog's own data_path
//	srid = 4326                          # optional: for files that do not say
//	min_feature_pixels = 1.0             # optional: drop lines and polygons smaller than this
//
//	  # optional: every table with a geometry column otherwise
//	  [[providers.layers]]
//	  name = "roads"
//	  table = "main.roads"
//	  geom_fieldname = "geom"            # optional: the table's first geometry column
//	  id_fieldname = "id"                # optional: an integer column; the row id otherwise
//	  fields = ["name", "class"]         # optional: every column that can be a tag otherwise
func NewTileProvider(config dict.Dicter, maps []provider.Map) (provider.Tiler, error) {
	uri, err := config.String(ConfigKeyCatalog, nil)
	if err != nil {
		return nil, fmt.Errorf("ducklake: %w", err)
	}
	empty := ""
	schema, err := config.String(ConfigKeyCatalogSchema, &empty)
	if err != nil {
		return nil, err
	}
	dataPath, err := config.String(ConfigKeyDataPath, &empty)
	if err != nil {
		return nil, err
	}
	mb := uint(geoparquet.DefaultCacheMB)
	if mb, err = config.Uint(ConfigKeyCacheMB, &mb); err != nil {
		return nil, err
	}
	maxOpen := uint(DefaultMaxOpenFiles)
	if maxOpen, err = config.Uint(ConfigKeyMaxOpenFiles, &maxOpen); err != nil {
		return nil, err
	}
	if maxOpen == 0 {
		maxOpen = 1
	}
	def, err := layerSettings(config, settings{})
	if err != nil {
		return nil, err
	}

	lk, err := readLake(uri, schema, dataPath)
	if err != nil {
		return nil, fmt.Errorf("ducklake: %v: %w", uri, err)
	}

	p := &Provider{layers: map[string]*Layer{}, snapshot: lk.snapshot, pool: &pool{max: int(maxOpen), open: map[*file]struct{}{}}}
	cache := geoparquet.NewCache(int64(mb) << 20)

	var layerConfigs []dict.Dicter
	if _, ok := config.Interface(ConfigKeyLayers); ok {
		if layerConfigs, err = config.MapSlice(ConfigKeyLayers); err != nil {
			return nil, err
		}
	}
	if len(layerConfigs) == 0 {
		for _, pick := range defaultLayers(lk) {
			l, err := newLayer(pick.name, pick.table, def, cache)
			if err != nil {
				log.Warnf("ducklake: table %s.%s is left out: %v", pick.table.schema, pick.table.name, err)
				continue
			}
			p.layers[l.name] = l
		}
		if len(p.layers) == 0 {
			return nil, fmt.Errorf("ducklake: %v: no table of the lake has a geometry column", uri)
		}
	}
	for i, lc := range layerConfigs {
		name, err := lc.String(ConfigKeyLayerName, nil)
		if err != nil {
			return nil, fmt.Errorf("ducklake: layer %d: %w", i, err)
		}
		if _, dup := p.layers[name]; dup {
			return nil, fmt.Errorf("ducklake: layer %q is defined twice", name)
		}
		tableName, err := lc.String(ConfigKeyTable, &name)
		if err != nil {
			return nil, fmt.Errorf("ducklake: layer %q: %w", name, err)
		}
		t, err := lk.find(tableName)
		if err != nil {
			return nil, fmt.Errorf("ducklake: layer %q: %w", name, err)
		}
		set, err := layerSettings(lc, def)
		if err != nil {
			return nil, fmt.Errorf("ducklake: layer %q: %w", name, err)
		}
		l, err := newLayer(name, t, set, cache)
		if err != nil {
			return nil, fmt.Errorf("ducklake: layer %q: %w", name, err)
		}
		p.layers[name] = l
	}

	for _, name := range p.names() {
		l := p.layers[name]
		var rows int64
		boxed := 0
		for _, f := range l.files {
			rows += f.df.rows
			if f.known {
				boxed++
			}
		}
		log.Infof("ducklake: layer %q: table %s.%s at snapshot %d, %d rows in %d files (%d with a bounding box in the catalog), EPSG:%d",
			name, l.table.schema, l.table.name, lk.snapshot, rows, len(l.files), boxed, l.srid)
		if l.table.inlined > 0 {
			log.Warnf("ducklake: layer %q: %d rows are held in the catalog and not yet in a Parquet file; they are not served until the lake is flushed (ducklake_flush_inlined_data)", name, l.table.inlined)
		}
	}

	providersMu.Lock()
	providers = append(providers, p)
	providersMu.Unlock()
	return p, nil
}

func readLake(uri, schema, dataPath string) (*lake, error) {
	c, err := openCatalog(uri, schema)
	if err != nil {
		return nil, err
	}
	defer c.close()
	return loadLake(context.Background(), c, dataPath)
}

// settings are the layer options that the provider can also give as defaults.
type settings struct {
	srid      uint64
	minPixels float64
	geomName  string
	idName    string
	fields    []string // nil: every column that can be a tag
}

func layerSettings(c dict.Dicter, def settings) (settings, error) {
	s := def
	srid := uint(def.srid)
	srid, err := c.Uint(ConfigKeySRID, &srid)
	if err != nil {
		return s, err
	}
	s.srid = uint64(srid)
	if s.minPixels, err = c.Float(ConfigKeyMinPixels, &def.minPixels); err != nil {
		return s, err
	}
	empty := ""
	if s.geomName, err = c.String(ConfigKeyGeomField, &empty); err != nil {
		return s, err
	}
	if s.idName, err = c.String(ConfigKeyGeomIDField, &empty); err != nil {
		return s, err
	}
	s.fields = nil
	if _, ok := c.Interface(ConfigKeyFields); ok {
		if s.fields, err = c.StringSlice(ConfigKeyFields); err != nil {
			return s, err
		}
		if s.fields == nil {
			s.fields = []string{}
		}
	}
	return s, nil
}

// find looks a table up by "schema.table", or by "table" alone when one schema has it.
func (lk *lake) find(name string) (*table, error) {
	var found []*table
	for _, t := range lk.tables {
		if t.schema+"."+t.name == name || t.name == name {
			found = append(found, t)
		}
	}
	for _, t := range found {
		if t.schema+"."+t.name == name {
			return t, nil
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("the lake has no table %q", name)
	case 1:
		return found[0], nil
	}
	return nil, fmt.Errorf("more than one schema has a table %q; name it as schema.table", name)
}

type pick struct {
	name  string
	table *table
}

// defaultLayers names a layer for every table with a geometry column: the
// table's name in the schema "main", and schema_table elsewhere.
func defaultLayers(lk *lake) []pick {
	var picks []pick
	used := map[string]int{}
	for _, t := range lk.tables {
		has := false
		for _, c := range t.columns {
			has = has || isGeometry(c.typ)
		}
		if !has {
			continue
		}
		name := t.name
		if t.schema != "main" {
			name = t.schema + "_" + t.name
		}
		name = layerName(name)
		used[name]++
		if n := used[name]; n > 1 {
			name = fmt.Sprintf("%s_%d", name, n)
		}
		picks = append(picks, pick{name, t})
	}
	return picks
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

func newLayer(name string, t *table, set settings, cache *geoparquet.Cache) (*Layer, error) {
	l := &Layer{name: name, table: t, srid: tegola.WGS84, fileSRID: set.srid, minPixels: set.minPixels, cache: cache}
	switch set.srid {
	case 0:
	case tegola.WGS84, tegola.WebMercator:
		l.srid = set.srid
	default:
		return nil, fmt.Errorf("EPSG:%d is not supported; the data must be in EPSG:4326 or EPSG:3857", set.srid)
	}

	found := false
	for _, c := range t.columns {
		if !isGeometry(c.typ) {
			continue
		}
		if set.geomName == "" || set.geomName == c.name {
			l.geomCol, found = c, true
			break
		}
	}
	if !found {
		if set.geomName != "" {
			return nil, fmt.Errorf("the table has no geometry column %q", set.geomName)
		}
		return nil, errors.New("the table has no geometry column")
	}
	if set.idName != "" {
		for i, c := range t.columns {
			if c.name != set.idName {
				continue
			}
			switch strings.ToLower(c.typ) {
			case "int32", "int64":
				l.idCol = &t.columns[i]
			default:
				return nil, fmt.Errorf("id field %q is not an int32 or int64 column", set.idName)
			}
		}
		if l.idCol == nil {
			return nil, fmt.Errorf("id field %q is not a column of the table", set.idName)
		}
	}
	if set.fields == nil {
		for _, c := range t.columns {
			if c.id == l.geomCol.id || (l.idCol != nil && c.id == l.idCol.id) || tagType(c.typ) == "" {
				continue
			}
			l.tags = append(l.tags, c)
		}
	} else {
		for _, want := range set.fields {
			ok := false
			for _, c := range t.columns {
				if c.name != want {
					continue
				}
				if tagType(c.typ) == "" {
					return nil, fmt.Errorf("field %q has a type that cannot be a tag (%s)", want, c.typ)
				}
				l.tags = append(l.tags, c)
				ok = true
			}
			if !ok {
				return nil, fmt.Errorf("field %q is not a column of the table", want)
			}
		}
	}

	if s, ok := t.stats[l.geomCol.id]; ok {
		l.geomType = geomTypeOf(s.types)
	}
	for _, df := range t.files {
		f := &file{df: df, layer: l}
		if s, ok := df.stats[l.geomCol.id]; ok && s.known {
			f.box, f.known = s.box, true
		}
		l.files = append(l.files, f)
	}
	return l, nil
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
		return nil, fmt.Errorf("ducklake: layer %q not found", layerName)
	}
	fields := make(map[string]any, len(l.tags))
	for _, c := range l.tags {
		fields[c.name] = tagType(c.typ)
	}
	return fields, nil
}

// TileFeatures passes the features that meet the tile to fn.
func (p *Provider) TileFeatures(ctx context.Context, layer string, tile provider.Tile, params provider.Params, fn func(f *provider.Feature) error) error {
	l, ok := p.layers[layer]
	if !ok {
		return fmt.Errorf("ducklake: layer %q not found", layer)
	}
	want, err := l.extent(tile.BufferedExtent())
	if err != nil {
		return err
	}
	for _, f := range l.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.df.rows == 0 {
			continue
		}
		if f.known && (f.box[0] > want[2] || f.box[2] < want[0] || f.box[1] > want[3] || f.box[3] < want[1]) {
			continue
		}
		gl, err := p.pool.acquire(f)
		if err != nil {
			return fmt.Errorf("ducklake: layer %q: %v: %w", layer, f.df.path, err)
		}
		err = gl.Features(ctx, tile, fn)
		p.pool.release(f)
		if err != nil {
			return err
		}
	}
	return nil
}

// extent converts a Web Mercator extent to the layer's CRS.
func (l *Layer) extent(ext *geom.Extent, srid uint64) ([4]float64, error) {
	b := [4]float64{ext.MinX(), ext.MinY(), ext.MaxX(), ext.MaxY()}
	if srid == l.srid {
		return b, nil
	}
	if srid != tegola.WebMercator {
		return b, fmt.Errorf("ducklake: a tile in EPSG:%d cannot be read from a layer in EPSG:%d", srid, l.srid)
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

// file is one data file of a layer, opened when a tile first needs it.
type file struct {
	df    *dataFile
	layer *Layer
	box   [4]float64
	known bool

	openMu sync.Mutex // held while the file is being opened
	// deletes are read once and kept, so that a file closed to make room opens quickly again
	deletes     []int64
	deletesRead bool

	// the pool's lock guards these
	gl   *geoparquet.Layer
	refs int
	used int64
}

// openData opens a data or delete file for reading at any offset.
func openData(path string) (io.ReaderAt, int64, io.Closer, error) {
	if isRemote(path) {
		return openRemote(path)
	}
	fh, err := os.Open(path)
	if err != nil {
		return nil, 0, nil, err
	}
	st, err := fh.Stat()
	if err != nil {
		fh.Close()
		return nil, 0, nil, err
	}
	return fh, st.Size(), fh, nil
}

func (f *file) open() (*geoparquet.Layer, error) {
	df, l := f.df, f.layer
	if df.format != "" && df.format != "parquet" {
		return nil, fmt.Errorf("the file format %q is not read", df.format)
	}
	if !f.deletesRead {
		deleted := append([]int64(nil), df.deleted...)
		if df.deletePath != "" {
			if df.deleteFormat != "" && df.deleteFormat != "parquet" {
				return nil, fmt.Errorf("its delete file is in the %q format, which is not read", df.deleteFormat)
			}
			r, size, closer, err := openData(df.deletePath)
			if err != nil {
				return nil, fmt.Errorf("delete file: %w", err)
			}
			more, err := geoparquet.ReadDeletes(r, size)
			closer.Close()
			if err != nil {
				return nil, fmt.Errorf("delete file %v: %w", df.deletePath, err)
			}
			deleted = append(deleted, more...)
		}
		sort.Slice(deleted, func(i, j int) bool { return deleted[i] < deleted[j] })
		f.deletes, f.deletesRead = deleted, true
	}

	o := geoparquet.Options{
		Name:        l.name,
		GeomField:   l.geomCol.name,
		GeomFieldID: int(l.geomCol.id),
		SRID:        l.fileSRID,
		MinPixels:   l.minPixels,
		Cache:       l.cache,
		Columns:     make([]geoparquet.Column, 0, len(l.tags)),
		Deleted:     f.deletes,
		IDOffset:    df.rowIDStart,
	}
	if l.idCol != nil {
		o.IDField, o.IDFieldID = l.idCol.name, int(l.idCol.id)
	}
	for _, c := range l.tags {
		o.Columns = append(o.Columns, geoparquet.Column{FieldID: int(c.id), Source: c.name, Name: c.name, Text: tagType(c.typ) == "String"})
	}
	r, size, closer, err := openData(df.path)
	if err != nil {
		return nil, err
	}
	gl, err := geoparquet.OpenReader(df.path, readerCloser{r, closer}, size, o)
	if err != nil {
		closer.Close()
		return nil, err
	}
	if gl.SRID() != l.srid {
		gl.Close()
		return nil, fmt.Errorf("the file is in EPSG:%d and the layer in EPSG:%d; set %q on the layer", gl.SRID(), l.srid, ConfigKeySRID)
	}
	return gl, nil
}

type readerCloser struct {
	io.ReaderAt
	io.Closer
}

// pool keeps a bounded number of files open, closing the one used longest ago
// that no tile is reading.
type pool struct {
	mu   sync.Mutex
	max  int
	tick int64
	open map[*file]struct{}
}

func (p *pool) take(f *file) *geoparquet.Layer {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f.gl == nil {
		return nil
	}
	p.tick++
	f.used = p.tick
	f.refs++
	return f.gl
}

func (p *pool) acquire(f *file) (*geoparquet.Layer, error) {
	if gl := p.take(f); gl != nil {
		return gl, nil
	}
	f.openMu.Lock()
	defer f.openMu.Unlock()
	if gl := p.take(f); gl != nil {
		return gl, nil
	}
	gl, err := f.open()
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tick++
	f.gl, f.refs, f.used = gl, 1, p.tick
	p.open[f] = struct{}{}
	for len(p.open) > p.max {
		var old *file
		for x := range p.open {
			if x.refs == 0 && (old == nil || x.used < old.used) {
				old = x
			}
		}
		if old == nil {
			break
		}
		old.gl.Close()
		old.gl = nil
		delete(p.open, old)
	}
	return gl, nil
}

func (p *pool) release(f *file) {
	p.mu.Lock()
	f.refs--
	p.mu.Unlock()
}

func (p *pool) closeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for f := range p.open {
		f.gl.Close()
		f.gl = nil
		delete(p.open, f)
	}
}

// Close closes the provider's files.
func (p *Provider) Close() error {
	p.pool.closeAll()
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
