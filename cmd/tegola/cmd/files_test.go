package cmd

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parquet-go/parquet-go"

	"github.com/go-spatial/tegola/config"
)

type fileRow struct {
	Name     string `parquet:"name"`
	Geometry []byte `parquet:"geometry"`
}

func pointWKB(x, y float64) []byte {
	var b bytes.Buffer
	b.WriteByte(1)
	binary.Write(&b, binary.LittleEndian, uint32(1))
	binary.Write(&b, binary.LittleEndian, [2]float64{x, y})
	return b.Bytes()
}

func writeParquet(t *testing.T, path, geo string) {
	t.Helper()
	fh, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	w := parquet.NewGenericWriter[fileRow](fh, parquet.KeyValueMetadata("geo", geo))
	if _, err := w.Write([]fileRow{{"a", pointWKB(10, 20)}, {"b", pointWKB(12, 24)}}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestConfigForFiles(t *testing.T) {
	dir := t.TempDir()
	geo := `{"version":"1.0.0","primary_column":"geometry","columns":{"geometry":{"encoding":"WKB","geometry_types":["Point"],"bbox":[10,20,12,24]}}}`
	one := filepath.Join(dir, "my places.parquet")
	two := filepath.Join(dir, "sub", "my places.parquet")
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeParquet(t, one, geo)
	writeParquet(t, two, geo)

	text, err := configForFiles([]string{one, two}, ":9999", true)
	if err != nil {
		t.Fatal(err)
	}
	conf, err := config.Parse(strings.NewReader(text), "test")
	if err != nil {
		t.Fatalf("the written config does not parse: %v\n%s", err, text)
	}
	if err := conf.Validate(); err != nil {
		t.Fatalf("the written config is not valid: %v\n%s", err, text)
	}
	if len(conf.Providers) != 2 || len(conf.Maps) != 1 || len(conf.Maps[0].Layers) != 2 {
		t.Fatalf("got %d providers, %d maps:\n%s", len(conf.Providers), len(conf.Maps), text)
	}
	for _, want := range []string{
		`name = "my_places"`, `name = "my_places_2"`,
		`provider_layer = "my_places.my_places"`, `provider_layer = "my_places_2.my_places_2"`,
		`bounds = [10.0, 20.0, 12.0, 24.0]`, `center = [11.0, 22.0, 7.0]`,
		`fields = ["name"]`, `dont_clean = true`, `port = ":9999"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the config lacks %q:\n%s", want, text)
		}
	}

	if _, err := configForFiles([]string{filepath.Join(dir, "roads.shp")}, "", false); err == nil || !strings.Contains(err.Error(), "cannot be served directly") {
		t.Errorf("a shapefile: got %v", err)
	}
	if _, err := configForFiles([]string{filepath.Join(dir, "none.parquet")}, "", false); err == nil {
		t.Errorf("a missing file gave no error")
	}
}
