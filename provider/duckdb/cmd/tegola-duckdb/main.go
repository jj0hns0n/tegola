// Command tegola-duckdb is tegola with the DuckDB provider compiled in.
//
// It is the standard tegola command in every other respect. The DuckDB
// provider links the DuckDB library through cgo, so it is built from this
// module and not from tegola's own.
package main

import (
	"fmt"
	"os"

	"github.com/go-spatial/tegola/cmd/tegola/cmd"
	"github.com/go-spatial/tegola/provider/duckdb"
)

func main() {
	open := func(path, name string) (*cmd.FileSource, error) {
		toml, layers, bounds, err := duckdb.FileConfig(path, name)
		if err != nil {
			return nil, err
		}
		return &cmd.FileSource{TOML: toml, Layers: layers, Bounds: bounds}, nil
	}
	cmd.RegisterFileSource(".duckdb", open)
	cmd.RegisterFileSource(".ddb", open)

	if err := cmd.RootCmd.Execute(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}
