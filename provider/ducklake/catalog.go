package ducklake

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	_ "github.com/jackc/pgx/v5/stdlib" // the "pgx" database/sql driver, for a PostgreSQL catalog
)

// catalog runs the few queries a lake is read with. Every value comes back as
// text, so that the three kinds of catalog database need one reader.
type catalog interface {
	// query returns the rows of SELECT exprs FROM table [WHERE where].
	query(ctx context.Context, table string, exprs []string, where string) ([][]sql.NullString, error)
	// dir is the directory a relative data_path is resolved against, or empty.
	dir() string
	close() error
}

// sqliteOpen is set when the SQLite driver is compiled in (it needs cgo).
var sqliteOpen func(path string) (*sql.DB, error)

// openCatalog opens the catalog a connection string names. The forms are the
// ones DuckDB's ATTACH takes, with or without the leading "ducklake:":
//
//	sqlite:metadata.sqlite
//	postgres:dbname=lake host=db        (or a postgres:// URL)
//	duckdb:metadata.ducklake            (read through the duckdb command)
//	metadata.ducklake                   (a file: SQLite or DuckDB, told apart by its header)
func openCatalog(uri, schema string) (catalog, error) {
	uri = strings.TrimPrefix(strings.TrimSpace(uri), "ducklake:")
	switch {
	case uri == "":
		return nil, errors.New("the catalog is not set")
	case strings.HasPrefix(uri, "postgres://"), strings.HasPrefix(uri, "postgresql://"):
		return openSQL("pgx", uri, schema, "")
	case strings.HasPrefix(uri, "postgres:"):
		return openSQL("pgx", strings.TrimPrefix(uri, "postgres:"), schema, "")
	case strings.HasPrefix(uri, "sqlite:"):
		return openSQLite(strings.TrimPrefix(uri, "sqlite:"), schema)
	case strings.HasPrefix(uri, "duckdb:"):
		return openDuckDB(strings.TrimPrefix(uri, "duckdb:"), schema)
	case strings.HasPrefix(uri, "mysql:"):
		return nil, errors.New("a MySQL catalog is not supported")
	}
	// a file
	fh, err := os.Open(uri)
	if err != nil {
		return nil, err
	}
	head := make([]byte, 16)
	n, _ := fh.Read(head)
	fh.Close()
	head = head[:n]
	switch {
	case bytes.HasPrefix(head, []byte("SQLite format 3\x00")):
		return openSQLite(uri, schema)
	case len(head) >= 12 && string(head[8:12]) == "DUCK":
		return openDuckDB(uri, schema)
	}
	return nil, fmt.Errorf("%v is neither a SQLite nor a DuckDB file", uri)
}

func openSQLite(path, schema string) (catalog, error) {
	if sqliteOpen == nil {
		return nil, errors.New("this tegola was built without cgo, which the SQLite catalog needs")
	}
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sqliteOpen(path)
	if err != nil {
		return nil, err
	}
	return &sqlCatalog{db: db, schema: schema, base: filepath.Dir(path)}, nil
}

func openSQL(driver, dsn, schema, base string) (catalog, error) {
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	return &sqlCatalog{db: db, schema: schema, base: base}, nil
}

func selectSQL(schema, table string, exprs []string, where string) string {
	var b strings.Builder
	b.WriteString("SELECT ")
	for i, e := range exprs {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s AS c%d", e, i)
	}
	b.WriteString(" FROM ")
	if schema != "" {
		b.WriteString(`"` + strings.ReplaceAll(schema, `"`, `""`) + `".`)
	}
	b.WriteString(table)
	if where != "" {
		b.WriteString(" WHERE " + where)
	}
	return b.String()
}

type sqlCatalog struct {
	db     *sql.DB
	schema string
	base   string
}

func (c *sqlCatalog) dir() string  { return c.base }
func (c *sqlCatalog) close() error { return c.db.Close() }

func (c *sqlCatalog) query(ctx context.Context, table string, exprs []string, where string) ([][]sql.NullString, error) {
	rows, err := c.db.QueryContext(ctx, selectSQL(c.schema, table, exprs, where))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", table, err)
	}
	defer rows.Close()
	var out [][]sql.NullString
	for rows.Next() {
		rec := make([]sql.NullString, len(exprs))
		ptrs := make([]any, len(exprs))
		for i := range rec {
			ptrs[i] = &rec[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("%s: %w", table, err)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// duckCatalog reads a catalog kept in a DuckDB file by running the duckdb
// command, because reading that file in process needs the DuckDB library. The
// catalog is read once at start up, so the cost is a few short runs.
type duckCatalog struct {
	bin    string
	path   string
	schema string
}

func openDuckDB(path, schema string) (catalog, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	bin, err := exec.LookPath("duckdb")
	if err != nil {
		return nil, fmt.Errorf("%v is a DuckDB file, which is read with the duckdb command, and that is not on the PATH; install it, or keep the catalog in SQLite or PostgreSQL", path)
	}
	return &duckCatalog{bin: bin, path: path, schema: schema}, nil
}

func (c *duckCatalog) dir() string  { return filepath.Dir(c.path) }
func (c *duckCatalog) close() error { return nil }

func (c *duckCatalog) query(ctx context.Context, table string, exprs []string, where string) ([][]sql.NullString, error) {
	cmd := exec.CommandContext(ctx, c.bin, "-readonly", "-json", c.path, "-c", selectSQL(c.schema, table, exprs, where))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s: duckdb: %v: %s", table, err, strings.TrimSpace(stderr.String()))
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var recs []map[string]any
	if err := dec.Decode(&recs); err != nil {
		return nil, fmt.Errorf("%s: reading the duckdb output: %w", table, err)
	}
	out := make([][]sql.NullString, len(recs))
	for r, rec := range recs {
		row := make([]sql.NullString, len(exprs))
		for i := range exprs {
			switch v := rec["c"+strconv.Itoa(i)].(type) {
			case nil:
			case string:
				row[i] = sql.NullString{String: v, Valid: true}
			case json.Number:
				row[i] = sql.NullString{String: v.String(), Valid: true}
			case bool:
				row[i] = sql.NullString{String: strconv.FormatBool(v), Valid: true}
			default:
				b, _ := json.Marshal(v)
				row[i] = sql.NullString{String: string(b), Valid: true}
			}
		}
		out[r] = row
	}
	return out, nil
}

func asInt(v sql.NullString) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(v.String), 10, 64)
	return n
}

func asBool(v sql.NullString) bool {
	switch strings.ToLower(strings.TrimSpace(v.String)) {
	case "1", "t", "true":
		return true
	}
	return false
}
