# DuckLake

The DuckLake provider serves the tables of a [DuckLake](https://ducklake.select) as tile layers. A
DuckLake keeps its tables as Parquet files and describes them in a catalog, which is a set of tables in
a SQL database. tegola reads the catalog once at start up and then answers tiles from the Parquet files
with the [GeoParquet provider](../geoparquet/)'s reader. DuckDB is not needed to serve tiles.

With no layers configured, every table that has a geometry column becomes a layer, so a lake can be
served and explored without describing it first:

```sh
tegola serve ducklake:sqlite:metadata.sqlite
tegola serve ducklake:postgres:dbname=lake host=db
tegola serve metadata.ducklake
tegola serve --print-config metadata.ducklake   # the config tegola wrote, to save and edit
```

## What is read

- **The newest snapshot** at the time tegola starts. Restart tegola to pick up later snapshots.
- **Every data file of a table**, as one layer. The catalog records a bounding box for each file's
  geometry column, and a file whose box misses the tile is not opened. Inside a file the row groups and
  rows are chosen as the GeoParquet provider chooses them.
- **Deletes.** Rows named in a table's delete files, and deletes the catalog holds itself, are left out.
- **Renamed and added columns.** A column is found in each file by its field id, so a file written
  before a rename is read under the current name, and a file written before a column was added gives
  features without that tag.
- **Feature ids** are the table's row ids, unless `id_fieldname` names an integer column.

## Catalog databases

| `catalog` | Read with |
|---|---|
| `sqlite:metadata.sqlite` | the SQLite driver (needs a cgo build, as the GeoPackage provider does) |
| `postgres:dbname=lake host=db`, or a `postgres://` URL | the PostgreSQL driver |
| `metadata.ducklake` or `duckdb:metadata.ducklake` (a DuckDB file) | the `duckdb` command, which must be on the `PATH`. It is run a few times at start up and not again |

A leading `ducklake:` is accepted, so the string DuckDB's `ATTACH` takes can be used as it is. A file
with no prefix is recognised as SQLite or DuckDB from its header.

## Data files

Local paths, `http://`, `https://` and `s3://` are read. Remote files are read with range requests, in
1 MiB blocks that are kept in memory (up to 32 MiB a file). S3 uses the usual AWS environment
(credentials, `AWS_REGION`, and `AWS_ENDPOINT_URL` for a store that is not AWS).

A relative `data_path` in the catalog is taken as relative to the catalog file.

## Provider properties

- `name` (string): [Required] the provider name, referenced from map layers.
- `type` (string): [Required] must be `ducklake`.
- `catalog` (string): [Required] the catalog, as above.
- `catalog_schema` (string): [Optional] the schema that holds the `ducklake_` tables, when it is not the
  connection's default.
- `data_path` (string): [Optional] where the data is, in place of the `data_path` the catalog records.
- `srid` (int): [Optional] 4326 or 3857. Defaults to 4326. Files written by DuckDB state their CRS, and a
  file that disagrees with the layer is refused.
- `min_feature_pixels` (float): [Optional] drop lines and polygons smaller than this many pixels, as in
  the GeoParquet provider. Defaults to 0.
- `index_cache_mb` (int): [Optional] memory for the bounding boxes of rows. Defaults to 256.
- `max_open_files` (int): [Optional] how many Parquet files are kept open. Defaults to 128.

## Layer properties

Layers are optional. Without any, each table with a geometry column is a layer named after the table
(`schema_table` outside the schema `main`).

- `name` (string): [Required] the layer name.
- `table` (string): [Optional] `schema.table`, or the table name alone. Defaults to the layer name.
- `geom_fieldname` (string): [Optional] the geometry column. Defaults to the table's first one.
- `id_fieldname` (string): [Optional] an `int32` or `int64` column to use as the feature id.
- `fields` ([]string): [Optional] the columns to add as tags. Defaults to every top level column that is
  a boolean, a number, text, a date or a timestamp.
- `srid`, `min_feature_pixels`: [Optional] as on the provider, for this layer.

## Example

```toml
[[providers]]
name = "lake"
type = "ducklake"
catalog = "postgres:dbname=lake host=db.internal"
min_feature_pixels = 1.0

  [[providers.layers]]
  name = "roads"
  table = "transport.roads"
  fields = ["name", "class"]

[[maps]]
name = "lake"

  [[maps.layers]]
  provider_layer = "lake.roads"
  min_zoom = 6
  max_zoom = 16
```

## Not read yet

- Rows held in the catalog (inlined data) and not yet written to a Parquet file. tegola logs how many
  there are. `CALL ducklake_flush_inlined_data('lake')` in DuckDB writes them out.
- Deletion vectors in the Puffin format (experimental in DuckLake 1.1). A file that has one is refused,
  so that deleted rows are never served.
- Encrypted lakes, a MySQL catalog, and nested columns as tags.
- An older snapshot than the newest.

## Build tag

`-tags noDuckLakeProvider` leaves the provider out of the binary.
