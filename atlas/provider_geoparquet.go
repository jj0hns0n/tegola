//go:build !noGeoParquetProvider
// +build !noGeoParquetProvider

package atlas

// The point of this file is to load and register the GeoParquet provider.
// the GeoParquet provider can be excluded during the build with the `noGeoParquetProvider` build flag
// for example from the cmd/tegola directory:
//
// go build -tags 'noGeoParquetProvider'
import (
	_ "github.com/go-spatial/tegola/provider/geoparquet"
)
