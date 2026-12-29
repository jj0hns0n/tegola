package cmd

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-spatial/geom"

	"github.com/go-spatial/tegola/provider/ducklake"
	"github.com/go-spatial/tegola/provider/geoparquet"
)

// fileLayer is one layer of a data file named on the command line.
type fileLayer struct {
	provider string // provider name in the generated config
	name     string
}

// fileSource is a data file turned into a provider.
type fileSource struct {
	toml   string // its [[providers]] block
	layers []fileLayer
	bounds *geom.Extent // EPSG:4326, or nil
}

// fileOpeners maps a file extension to the function that builds its provider.
// A provider that is not compiled in (GeoPackage without cgo) is absent.
var fileOpeners = map[string]func(path, name string) (*fileSource, error){
	".parquet":    openGeoParquet,
	".geoparquet": openGeoParquet,
}

// tomlString quotes a string for a TOML document.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// tomlFloat writes a number that TOML reads as a float: a whole number keeps a decimal point.
func tomlFloat(f float64) string {
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

// configName makes a provider or layer name from a file name: letters, digits
// and underscores, since a map layer names its source as provider.layer.
func configName(path string) string {
	base := filepath.Base(path)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	var b strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "data"
	}
	return b.String()
}

func openGeoParquet(path, name string) (*fileSource, error) {
	info, err := geoparquet.Inspect(path)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[[providers]]\nname = %s\ntype = %s\n\n", tomlString(name), tomlString(geoparquet.Name))
	fmt.Fprintf(&b, "  # %d rows in %d row groups, EPSG:%d\n", info.Rows, info.RowGroups, info.SRID)
	fmt.Fprintf(&b, "  [[providers.layers]]\n  name = %s\n  filepath = %s\n", tomlString(name), tomlString(path))
	if len(info.Fields) > 0 {
		quoted := make([]string, len(info.Fields))
		for i, f := range info.Fields {
			quoted[i] = tomlString(f)
		}
		fmt.Fprintf(&b, "  fields = [%s]\n", strings.Join(quoted, ", "))
	}
	// Small lines and polygons are left out of low zoom tiles, which would otherwise hold the whole file.
	fmt.Fprintf(&b, "  %s = 1.0\n", geoparquet.ConfigKeyMinPixels)
	return &fileSource{
		toml:   b.String(),
		layers: []fileLayer{{provider: name, name: name}},
		bounds: info.Bounds,
	}, nil
}

// configForFiles writes a tegola config that serves the given data files: one
// provider for each file and one map, named "files", with every layer.
func configForFiles(paths []string, port string, dontClean bool) (string, error) {
	var b strings.Builder
	b.WriteString("# Written by tegola for the files named on the command line.\n")
	b.WriteString("# Save it and pass it with --config to change it.\n\n")
	if port != "" {
		fmt.Fprintf(&b, "[webserver]\nport = %s\n\n", tomlString(port))
	}

	used := map[string]int{}
	var layers []fileLayer
	var bounds *geom.Extent
	for _, path := range paths {
		ext := strings.ToLower(filepath.Ext(path))
		open, ok := fileOpeners[ext]
		if isLake := strings.HasPrefix(path, "ducklake:"); isLake || ext == ".ducklake" {
			// a DuckLake catalog: a connection string, or a catalog file
			catalog, name := path, "lake"
			if !isLake {
				abs, err := filepath.Abs(path)
				if err != nil {
					return "", err
				}
				catalog, name = abs, configName(path)
			}
			used[name]++
			if n := used[name]; n > 1 {
				name = fmt.Sprintf("%s_%d", name, n)
			}
			src, err := openDuckLake(catalog, name)
			if err != nil {
				return "", fmt.Errorf("%v: %w", path, err)
			}
			b.WriteString(src.toml)
			b.WriteByte('\n')
			layers = append(layers, src.layers...)
			bounds = addBounds(bounds, src.bounds)
			continue
		}
		if !ok {
			known := make([]string, 0, len(fileOpeners))
			for e := range fileOpeners {
				known = append(known, e)
			}
			return "", fmt.Errorf("%v: files ending in %q cannot be served directly (supported: %v, and a DuckLake catalog as ducklake:... or a .ducklake file)", path, ext, strings.Join(sortedStrings(known), ", "))
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		name := configName(path)
		used[name]++
		if n := used[name]; n > 1 {
			name = fmt.Sprintf("%s_%d", name, n)
		}
		src, err := open(abs, name)
		if err != nil {
			return "", fmt.Errorf("%v: %w", path, err)
		}
		b.WriteString(src.toml)
		b.WriteByte('\n')
		layers = append(layers, src.layers...)
		bounds = addBounds(bounds, src.bounds)
	}
	if len(layers) == 0 {
		return "", fmt.Errorf("the files hold no layers")
	}

	b.WriteString("[[maps]]\nname = \"files\"\n")
	if bounds != nil {
		fmt.Fprintf(&b, "bounds = [%s, %s, %s, %s]\n", tomlFloat(bounds.MinX()), tomlFloat(bounds.MinY()), tomlFloat(bounds.MaxX()), tomlFloat(bounds.MaxY()))
		cx, cy := (bounds.MinX()+bounds.MaxX())/2, (bounds.MinY()+bounds.MaxY())/2
		fmt.Fprintf(&b, "center = [%s, %s, %d.0]\n", tomlFloat(cx), tomlFloat(cy), zoomFor(bounds))
	}
	for _, l := range layers {
		fmt.Fprintf(&b, "\n  [[maps.layers]]\n  provider_layer = %s\n  min_zoom = 0\n  max_zoom = 16\n", tomlString(l.provider+"."+l.name))
		if dontClean {
			b.WriteString("  dont_clean = true\n")
		}
	}
	return b.String(), nil
}

// zoomFor picks the zoom at which the extent about fills a 1024 pixel wide view.
func zoomFor(e *geom.Extent) int {
	span := math.Max(e.MaxX()-e.MinX(), (e.MaxY()-e.MinY())*2)
	if span <= 0 {
		return 12
	}
	z := int(math.Floor(math.Log2(360 / span * 4)))
	return max(0, min(z, 14))
}

func sortedStrings(s []string) []string {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
	return s
}

// addBounds widens an extent, which may be nil, by another, which may be nil.
func addBounds(to, more *geom.Extent) *geom.Extent {
	if more == nil {
		return to
	}
	if to == nil {
		e := *more
		return &e
	}
	to.Add(more)
	return to
}

// openDuckLake writes a provider for a DuckLake catalog, with a layer for
// every table that has a geometry column.
func openDuckLake(catalog, name string) (*fileSource, error) {
	info, err := ducklake.Inspect(catalog)
	if err != nil {
		return nil, err
	}
	if len(info.Layers) == 0 {
		return nil, fmt.Errorf("none of the lake's %d tables has a geometry column", info.Tables)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[[providers]]\nname = %s\ntype = %s\n", tomlString(name), tomlString(ducklake.Name))
	fmt.Fprintf(&b, "# snapshot %d, data in %s\n", info.Snapshot, info.DataPath)
	fmt.Fprintf(&b, "%s = %s\n", ducklake.ConfigKeyCatalog, tomlString(catalog))
	// Small lines and polygons are left out of low zoom tiles, which would otherwise hold whole tables.
	fmt.Fprintf(&b, "%s = 1.0\n", ducklake.ConfigKeyMinPixels)
	src := &fileSource{}
	for _, l := range info.Layers {
		fmt.Fprintf(&b, "\n  # %d rows in %d files\n", l.Rows, l.Files)
		if l.Inlined > 0 {
			fmt.Fprintf(&b, "  # %d more rows are held in the catalog and are not served until the lake is flushed\n", l.Inlined)
		}
		fmt.Fprintf(&b, "  [[providers.layers]]\n  name = %s\n  %s = %s\n", tomlString(l.Name), ducklake.ConfigKeyTable, tomlString(l.Table))
		if len(l.Fields) > 0 {
			quoted := make([]string, len(l.Fields))
			for i, f := range l.Fields {
				quoted[i] = tomlString(f)
			}
			fmt.Fprintf(&b, "  fields = [%s]\n", strings.Join(quoted, ", "))
		}
		src.layers = append(src.layers, fileLayer{provider: name, name: l.Name})
		src.bounds = addBounds(src.bounds, l.Bounds)
	}
	src.toml = b.String()
	return src, nil
}

// FileSource is a data file turned into a provider, for RegisterFileSource.
type FileSource struct {
	// TOML is the [[providers]] block, with the provider named as the opener was told.
	TOML string
	// Layers are the names of the provider's layers.
	Layers []string
	// Bounds is the extent of the data in EPSG:4326, or nil.
	Bounds *geom.Extent
}

// RegisterFileSource lets a provider that is not compiled into every tegola
// (one built in a module of its own) serve its files with "tegola serve FILE".
// ext is the file extension with its dot, in lower case. open is given the
// absolute path and the name the provider must have in the config.
func RegisterFileSource(ext string, open func(path, name string) (*FileSource, error)) {
	fileOpeners[ext] = func(path, name string) (*fileSource, error) {
		src, err := open(path, name)
		if err != nil {
			return nil, err
		}
		out := &fileSource{toml: src.TOML, bounds: src.Bounds}
		for _, l := range src.Layers {
			out.layers = append(out.layers, fileLayer{provider: name, name: l})
		}
		return out, nil
	}
}
