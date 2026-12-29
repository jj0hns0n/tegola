# DuckDB

The DuckDB provider serves tables and SQL queries of a [DuckDB](https://duckdb.org) database as tile
layers. DuckDB runs inside tegola, so anything DuckDB can read can be a layer: the tables of a database
file, Parquet and CSV files through `read_parquet` and `read_csv`, and the tables of a DuckLake attached
in the `init` statements.

## Building

The provider links the DuckDB library through cgo, and the Go driver carries that library as static
archives for five platforms (about 740 MB of source dependencies). To keep that out of tegola's `vendor/`
directory and out of the standard binary, the provider is a Go module of its own in this directory, with a
command that is tegola plus this provider:

```sh
cd provider/duckdb
go build -o tegola-duckdb ./cmd/tegola-duckdb
go test .
```

`tegola-duckdb` takes the same commands, flags and config as `tegola`. It needs a C toolchain to build
and is about 70 MB larger.

## Serving a database with no config

```sh
tegola-duckdb serve data.duckdb
tegola-duckdb serve --print-config data.duckdb
```

Every table and view with a `GEOMETRY` column becomes a layer.

## Provider properties

- `name` (string): [Required] the provider name, referenced from map layers.
- `type` (string): [Required] must be `duckdb`.
- `database` (string): [Optional] a database file. An in-memory database is used when it is not set.
- `read_only` (bool): [Optional] open the file read only. Defaults to true for a file.
- `init` ([]string): [Optional] statements run once when the database is opened: `ATTACH`, `LOAD`,
  `CREATE VIEW`. `USE` and `SET` statements are run again on every connection the provider opens.
- `srid` (int): [Optional] 4326 or 3857, for geometry columns that do not state a CRS. Defaults to 4326.

## Layer properties

Layers are optional. Without any, each table and view with a `GEOMETRY` column is a layer named after
it, with the schema (and then the database) in front when two have the same name.

- `name` (string): [Required] the layer name.
- `tablename` (string): [Optional] a table, view or table function, as it would follow `FROM`. Defaults
  to the layer name.
- `sql` (string): [Optional] a query, in place of `tablename`. It must hold the `!BBOX!` token.
- `geometry_fieldname` (string): [Optional] the geometry column. Defaults to the first `GEOMETRY` column.
  A `BLOB` column of WKB can be named too.
- `id_fieldname` (string): [Optional] an integer column to use as the feature id. Without one the
  features of a tile are numbered from 1.
- `fields` ([]string): [Optional] with `tablename`, the columns to add as tags. Defaults to every
  column that is a boolean, a number, text, a date, a timestamp or a UUID. With `sql`, every such column
  of the result is a tag.
- `geometry_type` (string): [Optional] `point`, `linestring`, `polygon` or their `multi` forms. Taken
  from the first row otherwise.
- `srid` (int): [Optional] as on the provider, for this layer.

## SQL tokens

- `!BBOX!`: the tile's extent with its buffer, as a `GEOMETRY` in the layer's CRS. Use it as
  `geom && !BBOX!`. The `&&` operator is part of DuckDB itself and the spatial extension is not needed.
- `!ZOOM!`, `!Z!`, `!X!`, `!Y!`: the tile's coordinates.
- `!PIXEL_WIDTH!`, `!PIXEL_HEIGHT!`: the size of a pixel (1/256 of the tile) in the layer's CRS.

## Example

```toml
[[providers]]
name = "duck"
type = "duckdb"
init = [
  "ATTACH 'ducklake:postgres:dbname=lake host=db.internal' AS lake (READ_ONLY)",
  "CREATE VIEW areas AS SELECT id, names.primary AS name, geometry FROM read_parquet('/data/overture/division_area/*.parquet')",
]

  [[providers.layers]]
  name = "roads"
  sql = "SELECT id, name, class, geom FROM lake.transport.roads WHERE geom && !BBOX! AND (!ZOOM! >= 10 OR class = 'motorway')"
  id_fieldname = "id"

  [[providers.layers]]
  name = "areas"

[[maps]]
name = "duck"

  [[maps.layers]]
  provider_layer = "duck.roads"

  [[maps.layers]]
  provider_layer = "duck.areas"
  dont_clean = true
```

## DuckLake through DuckDB, and the DuckLake provider

A lake can be served by either provider. The [DuckLake provider](../ducklake/) is in the standard
tegola binary, needs no cgo for a PostgreSQL catalog, and reads the Parquet files itself. Attaching the
lake here goes through DuckDB's own reader, so it also covers what that provider does not read yet
(inlined rows, deletion vectors, encrypted lakes), follows new snapshots without a restart, and lets a
layer be any SQL over the lake.

## Notes

- The data must be in EPSG:4326 or EPSG:3857. Reproject other data in the `sql` with `ST_Transform`,
  which needs `LOAD spatial` in `init`.
- DuckDB downloads an extension the first time a statement needs one (`ducklake`, `sqlite`, `postgres`,
  `httpfs`, `spatial`). On a host without network access, install them beforehand.
- The driver version fixes the DuckDB version (`go.mod`). A database file written by a newer DuckDB
  than that may not open.
- `go.mod` asks for a newer `github.com/SAP/go-hdb` than tegola's own `go.mod`, because the DuckDB
  driver brings a newer `golang.org/x/exp` that tegola's version of the HANA driver does not compile
  against.
