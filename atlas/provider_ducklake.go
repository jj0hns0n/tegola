//go:build !noDuckLakeProvider
// +build !noDuckLakeProvider

package atlas

// The point of this file is to load and register the DuckLake provider.
// Use the build tag noDuckLakeProvider to leave it out of the binary.
import (
	_ "github.com/go-spatial/tegola/provider/ducklake"
)
