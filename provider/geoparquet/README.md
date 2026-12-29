# GeoParquet

This provider serves [GeoParquet](https://geoparquet.org) files as tile layers, without a database. Each
layer is one Parquet file on local disk.

```toml
[[providers]]
name = "overture"
type = "geoparquet"

  [[providers.layers]]
  name = "areas"
  filepath = "/data/division_area.parquet"
```

## What is read from the file

- **GeoParquet 1.0, 1.1 and 2.0**: the `geo` key value metadata names the geometry column, its
  coordinate reference system, its geometry types and (from 1.1) its bounding box columns.
- **Parquet `GEOMETRY` and `GEOGRAPHY` columns without `geo` metadata**: the first such column is the
  geometry, its CRS is the type's `crs` property, and the row group bounding boxes come from the
  column's geospatial statistics.
- Geometries are WKB (ISO or EWKB). Z and M ordinates are dropped. The GeoArrow encodings of
  GeoParquet 1.1 (`point`, `linestring`, ...) are not read.
- The data must be in EPSG:4326 (which includes OGC:CRS84, the default) or EPSG:3857.

## How a tile is answered

1. Row groups whose bounding box misses the tile are skipped. The box comes from the file's footer: the
   geospatial statistics of a `GEOMETRY` column, or the minimum and maximum of the bounding box columns.
2. For each remaining row group the provider holds the bounding box of every row in memory, 16 bytes a
   row. They are read once, on the first tile that needs the group, from the bounding box columns, or
   from the geometries when the file has none.
3. Only the pages of the geometry and attribute columns that hold a matching row are read, using the
   file's offset index.

A file that is sorted spatially (Hilbert or similar) and has bounding box columns gets the most from
steps 1 and 3. A file with neither still works: its geometries are scanned once for step 2.

At low zooms a tile meets most of a file. Use the map layer's `min_zoom`, or `min_feature_pixels`
below, to keep such tiles small.

## Provider properties

- `name` (string): [Required] the provider name, referenced from map layers.
- `type` (string): [Required] must be `geoparquet`.
- `index_cache_mb` (int): [Optional] the memory the row bounding boxes of all layers may take, in MiB.
  The least recently used row groups are dropped first. Defaults to 256, which holds 16 million rows.

## Provider layer properties

- `name` (string): [Required] the layer name, referenced from map layers.
- `filepath` (string): [Required] the path of the Parquet file.
- `geom_fieldname` (string): [Optional] the geometry column. Defaults to the file's primary geometry
  column.
- `id_fieldname` (string): [Optional] an integer column to use as the feature id. Defaults to the row
  number.
- `fields` ([]string): [Optional] the columns to include as tags. A column inside a struct is named with
  dots, such as `names.primary`. Defaults to every column that can be a tag: booleans, integers,
  floats, strings, dates and timestamps that are not repeated. Lists, maps and binary columns are left
  out.
- `srid` (int): [Optional] 4326 or 3857, for a file that does not state its CRS or states it in a way
  that is not recognised.
- `min_feature_pixels` (float): [Optional] drop lines and polygons whose bounding box is smaller than
  this many pixels on both sides at the tile's zoom, where a pixel is 1/256 of the tile's width. They
  are dropped from the bounding boxes, before their geometry is read. Points are always kept. Defaults
  to 0, which keeps everything.

## Example

An [Overture Maps](https://overturemaps.org) division area file with a few of its columns:

```toml
[[providers]]
name = "overture"
type = "geoparquet"

  [[providers.layers]]
  name = "areas"
  filepath = "/data/overture/division_area.parquet"
  fields = ["names.primary", "subtype", "class", "country", "admin_level"]
  min_feature_pixels = 1.0

[[maps]]
name = "overture"

  [[maps.layers]]
  provider_layer = "overture.areas"
  min_zoom = 4
  max_zoom = 16
```

## Testing

The tests write their own Parquet files. To time the provider on a file of your own:

```sh
GEOPARQUET_FILE=/data/division_area.parquet go test -run TestRealFile -v ./provider/geoparquet/
```
