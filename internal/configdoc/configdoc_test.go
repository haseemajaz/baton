package configdoc

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"baton/internal/config"
)

const examplePath = "../../config.example.toml"

// The committed example is exactly what the generator renders from the config structs and their comments
// (run `make example-config` to refresh it).
func TestExampleIsInSync(t *testing.T) {
	want, err := Generate("../config")
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("config.example.toml is out of date: run `make example-config`")
	}
}

// Uncommenting every key and table of the example gives a file the loader decodes without an unknown
// key, and it names every key of Config.
func TestExampleNamesEveryKey(t *testing.T) {
	b, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "# ") && !strings.HasPrefix(l, "##") {
			l = strings.TrimPrefix(l, "# ")
		}
		lines = append(lines, l)
	}
	var c config.Config
	md, err := toml.Decode(strings.Join(lines, "\n"), &c)
	if err != nil {
		t.Fatalf("the uncommented example does not parse: %v", err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		t.Errorf("keys of the example that Config does not know: %v", u)
	}
	defined := map[string]bool{}
	for _, k := range md.Keys() {
		defined[k.String()] = true
	}
	var walk func(t reflect.Type, prefix string)
	walk = func(rt reflect.Type, prefix string) {
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			name, ok := tomlName(f)
			if !ok {
				continue
			}
			key := prefix + name
			if !defined[key] {
				t.Errorf("config.example.toml does not show %q", key)
			}
			switch {
			case isTable(f.Type):
				walk(f.Type, key+".")
			case isTableArray(f.Type):
				walk(f.Type.Elem(), key+".")
			}
		}
	}
	walk(reflect.TypeOf(config.Config{}), "")
}

func TestExampleHasNoPersonalValues(t *testing.T) {
	b, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	for _, bad := range []string{home, "/Users/", "/home/"} {
		if bad != "" && strings.Contains(string(b), bad) {
			t.Errorf("example contains %q", bad)
		}
	}
	if filepath.IsAbs(examplePath) {
		t.Fatal("test uses a relative path")
	}
}
