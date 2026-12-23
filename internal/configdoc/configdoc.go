// Package configdoc renders the example configuration file: every key of config.Config with its
// built-in default and the comment of its field, generated from the structs so that the example
// cannot drift from the code (configdoc_test.go compares it with the committed file).
//
// In the rendered file a line "## text" is documentation, a line "# key = value" is a key left at its
// default (uncomment it to change it) and "# [table]" or "# [[table]]" is a table header; removing
// the "# " from every line that has one makes a file the loader accepts.
package configdoc

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"baton/internal/config"
)

// homeMarker stands for the home directory while the defaults are computed; it is written as "~".
const homeMarker = "/__baton_home__"

// examples are values for string, list, map and optional keys whose default is empty, so that the file
// shows what such a key looks like. They are placeholders, never a real host or person.
var examples = map[string]string{
	"excludes":                         `["scratch", "old-backups"]`,
	"work_profile_name":                `"work"`,
	"restricted_terms":                 `["acme"]`,
	"vault_name":                       `"Brain"`,
	"owner_handle":                     `"alex"`,
	"server.identity":                  `"passkey"`,
	"server.trusted_proxy":             `"127.0.0.1"`,
	"server.public_host":               `"baton.example.com"`,
	"server.access_team":               `"example-team"`,
	"server.access_aud":                `"<application audience tag>"`,
	"server.allowed_email":             `"you@example.com"`,
	"server.access_service_client_id":  `"<service token client id>.access"`,
	"server.forgejo_url":               `"https://git.example.com"`,
	"server.forgejo_adopt_owners":      `["team"]`,
	"server.forgejo_pulls":             `false`,
	"server.forgejo_reviewers":         `["you"]`,
	"server.telegram_chat":             `"<chat id>"`,
	"satellite.server_url":             `"https://baton.example.com"`,
	"satellite.device":                 `"laptop"`,
	"satellite.watchdog_telegram_chat": `"<chat id>"`,
	"engines.bins":                     `{ claude = "/opt/claude/bin/claude" }`,
	"egress.enabled":                   `true`,
	"egress.allow":                     `["registry.npmjs.org", "pypi.org", "*.pythonhosted.org"]`,
	"egress.allow_forgejo":             `false`,
	"agent_tools.enabled":              `true`,
	"git.name":                         `"Baton"`,
	"git.email":                        `"baton@example.com"`,
	"git.name_rule.match":              `"labs"`,
	"git.name_rule.name":               `"Labs Team"`,
	"audit.identity.profile":           `"work"`,
	"audit.identity.path_contains":     `"/labs"`,
	"audit.identity.email":             `"you@example.com"`,
	"audit.identity.not_email":         `"you@example.com"`,
	"audit.identity.name":              `"Your Name"`,
	"health.backup_dir":                `"/var/backups/baton"`,
	"dispatch.time_zone":               `"Europe/Berlin"`,
}

// typeDoc and fieldDoc are the comments of the structs in the config package.
type docs struct {
	typ   map[string]string // type name -> doc
	field map[string]string // "Type.Field" -> doc
}

func readDocs(dir string) (*docs, error) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}
	d := &docs{typ: map[string]string{}, field: map[string]string{}}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		{
			for _, decl := range f.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.TYPE {
					continue
				}
				for _, sp := range gd.Specs {
					ts := sp.(*ast.TypeSpec)
					st, ok := ts.Type.(*ast.StructType)
					if !ok {
						continue
					}
					doc := ts.Doc
					if doc == nil {
						doc = gd.Doc
					}
					if doc != nil {
						d.typ[ts.Name.Name] = strings.TrimSpace(doc.Text())
					}
					for _, fl := range st.Fields.List {
						text := ""
						if fl.Doc != nil {
							text = fl.Doc.Text()
						} else if fl.Comment != nil {
							text = fl.Comment.Text()
						}
						for _, n := range fl.Names {
							d.field[ts.Name.Name+"."+n.Name] = strings.TrimSpace(text)
						}
					}
				}
			}
		}
	}
	return d, nil
}

type generator struct {
	docs *docs
	b    strings.Builder
}

func tomlName(f reflect.StructField) (string, bool) {
	tag := f.Tag.Get("toml")
	if tag == "" || tag == "-" || !f.IsExported() {
		return "", false
	}
	name, _, _ := strings.Cut(tag, ",")
	return name, name != ""
}

func isTable(t reflect.Type) bool { return t.Kind() == reflect.Struct }
func isTableArray(t reflect.Type) bool {
	return t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Struct
}

// ticketRE matches the backlog references ("(T-54)", "T-54, T-55") in code comments: they mean nothing to a reader of the file.
var ticketRE = regexp.MustCompile(`\s*\((?:T-\d+(?:[,;] ?)?)+\)|\s*\(decision D-\d+(?: [a-z])?\)|\bT-\d+\b[,;]? ?`)

func (g *generator) comment(text, indent string) {
	text = ticketRE.ReplaceAllString(text, "")
	if text == "" {
		return
	}
	for _, l := range strings.Split(text, "\n") {
		if strings.TrimSpace(l) == "" {
			fmt.Fprintf(&g.b, "%s##\n", indent)
		} else {
			fmt.Fprintf(&g.b, "%s## %s\n", indent, strings.TrimRight(l, " "))
		}
	}
}

// value renders v as a TOML value; "" when there is nothing to show.
func value(v reflect.Value) string {
	switch v.Kind() {
	case reflect.String:
		return strconv.Quote(strings.Replace(v.String(), homeMarker, "~", 1))
	case reflect.Bool:
		return strconv.FormatBool(v.Bool())
	case reflect.Int, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10)
	case reflect.Float64:
		s := strconv.FormatFloat(v.Float(), 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s
	case reflect.Pointer:
		if v.IsNil() {
			return ""
		}
		return value(v.Elem())
	case reflect.Slice:
		var parts []string
		for i := 0; i < v.Len(); i++ {
			parts = append(parts, value(v.Index(i)))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case reflect.Map:
		keys := v.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
		var parts []string
		for _, k := range keys {
			parts = append(parts, k.String()+" = "+value(v.MapIndex(k)))
		}
		if len(parts) == 0 {
			return ""
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	}
	return ""
}

func (g *generator) scalars(t reflect.Type, v reflect.Value, path []string, indent string) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, ok := tomlName(f)
		if !ok || isTable(f.Type) || isTableArray(f.Type) {
			continue
		}
		key := strings.Join(append(append([]string(nil), path...), name), ".")
		val := value(v.Field(i))
		if ex, ok := examples[key]; ok && v.Field(i).IsZero() {
			val = ex // only where the default is empty: a shown value is always what an unset key means
		}
		if val == "" {
			// Nothing sensible to show: the zero value of the kind.
			switch f.Type.Kind() {
			case reflect.String:
				val = `""`
			case reflect.Slice:
				val = "[]"
			case reflect.Map:
				val = "{}"
			case reflect.Bool, reflect.Pointer:
				val = "false"
			default:
				val = "0"
			}
		}
		g.b.WriteString("\n")
		g.comment(g.docs.field[t.Name()+"."+f.Name], indent)
		fmt.Fprintf(&g.b, "%s# %s = %s\n", indent, name, val)
	}
}

func (g *generator) tables(t reflect.Type, v reflect.Value, path []string) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, ok := tomlName(f)
		if !ok {
			continue
		}
		p := append(append([]string(nil), path...), name)
		switch {
		case isTable(f.Type):
			g.b.WriteString("\n")
			doc := g.docs.field[t.Name()+"."+f.Name]
			if doc == "" {
				doc = g.docs.typ[f.Type.Name()]
			}
			g.comment(doc, "")
			fmt.Fprintf(&g.b, "# [%s]\n", strings.Join(p, "."))
			g.scalars(f.Type, v.Field(i), p, "")
			g.tables(f.Type, v.Field(i), p)
		case isTableArray(f.Type):
			g.b.WriteString("\n")
			doc := g.docs.field[t.Name()+"."+f.Name]
			if doc == "" {
				doc = g.docs.typ[f.Type.Elem().Name()]
			}
			g.comment(doc, "")
			fmt.Fprintf(&g.b, "# [[%s]]\n", strings.Join(p, "."))
			elem := reflect.New(f.Type.Elem()).Elem()
			if v.Field(i).Len() > 0 {
				elem = v.Field(i).Index(0)
			}
			g.scalars(f.Type.Elem(), elem, p, "")
		}
	}
}

// Generate renders the example configuration. srcDir is the folder of the config package's sources
// (for the field comments).
func Generate(srcDir string) ([]byte, error) {
	d, err := readDocs(srcDir)
	if err != nil {
		return nil, err
	}
	old, had := os.LookupEnv("HOME")
	if err := os.Setenv("HOME", homeMarker); err != nil {
		return nil, err
	}
	def := config.Default()
	if had {
		_ = os.Setenv("HOME", old)
	} else {
		_ = os.Unsetenv("HOME")
	}
	v := reflect.ValueOf(def)
	g := &generator{docs: d}
	g.b.WriteString("## Baton configuration: every key with its built-in default.\n")
	g.b.WriteString("##\n")
	g.b.WriteString("## Copy this file to ~/.config/baton/config.toml (Linux server: the service user's ~/.config/baton/config.toml)\n")
	g.b.WriteString("## and remove the \"# \" in front of the keys and tables you want to change. Lines that start with \"##\" are\n")
	g.b.WriteString("## documentation. A key left commented keeps the value shown here, unless the text says what an unset key does.\n")
	g.b.WriteString("## Top-level keys must stay above the first [table]. Generated from internal/config by `make example-config`;\n")
	g.b.WriteString("## do not edit by hand. Hosts, addresses and names below are placeholders.\n")
	g.scalars(v.Type(), v, nil, "")
	g.tables(v.Type(), v, nil)
	return []byte(strings.TrimRight(g.b.String(), "\n") + "\n"), nil
}
