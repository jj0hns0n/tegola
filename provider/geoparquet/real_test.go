package geoparquet

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/go-spatial/geom"

	"github.com/go-spatial/tegola/provider"
)

// TestRealFile times the provider alone on a file named by GEOPARQUET_FILE. It is skipped without one.
func TestRealFile(t *testing.T) {
	path := os.Getenv("GEOPARQUET_FILE")
	if path == "" {
		t.Skip("GEOPARQUET_FILE is not set")
	}
	for _, minPixels := range []float64{0, 1} {
		p := newProvider(t, map[string]interface{}{
			ConfigKeyLayerName: "l", ConfigKeyFilePath: path, ConfigKeyMinPixels: minPixels,
		})
		for _, zxy := range [][3]uint{{0, 0, 0}, {3, 4, 2}, {5, 19, 9}, {6, 38, 19}, {8, 154, 79}, {10, 619, 320}, {12, 2476, 1281}, {14, 9905, 5124}} {
			for pass := 0; pass < 2; pass++ {
				tile := provider.NewTile(slippyZoom(zxy[0]), zxy[1], zxy[2], 64, 3857)
				n, pts := 0, 0
				start := time.Now()
				err := p.TileFeatures(context.Background(), "l", tile, nil, func(f *provider.Feature) error {
					n++
					switch g := f.Geometry.(type) {
					case geom.Polygon:
						for _, r := range g {
							pts += len(r)
						}
					case geom.MultiPolygon:
						for _, pl := range g {
							for _, r := range pl {
								pts += len(r)
							}
						}
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("min_pixels %v  %d/%d/%d pass %d: %d features, %d points, %v", minPixels, zxy[0], zxy[1], zxy[2], pass, n, pts, time.Since(start).Round(time.Millisecond))
			}
		}
		Cleanup()
	}
}
