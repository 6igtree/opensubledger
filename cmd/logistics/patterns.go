package main

import (
	_ "embed"
	"fmt"
	"html/template"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/6igtree/opensubledger/internal/accounting"
	"github.com/6igtree/opensubledger/internal/money"
	"go.yaml.in/yaml/v3"
)

//go:embed patterns.html
var patternsHTML string

// yen groups the digits of an integer or decimal JPY amount.
func yen(v any) string {
	s := fmt.Sprint(v)
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return sign + s + " 円"
}

// row is one previewed event with the decision the policy would make.
type row struct {
	Event    accounting.Event
	Decision accounting.Decision
}

func (r row) Subject() string {
	if c := r.Event.Coverage; c != nil && len(c.Items) > 0 {
		return c.Items[0]
	}
	return r.Event.ID
}

var patternPage = template.Must(template.New("patterns").Funcs(template.FuncMap{"yen": yen}).Parse(patternsHTML))

type column struct{ Name, Amount, Fallback string }
type layout struct {
	Title, Description, Headline, Note string
	GroupBy                            string `yaml:"groupBy"`
	Detail                             []string
	Columns                            []column
}
type pattern struct {
	Key               string `yaml:"id"`
	Name, Description string
	Labels            map[string]string `yaml:",inline"`
	Totals            []int64           `yaml:"-"`
	Events            []row             `yaml:"-"`
}
type dashboard struct {
	layout
	Version int
	Groups  []*pattern
	Names   map[string]string
	Count   int
	Totals  []int64
	Path    string
	Custom  bool
}

func readYAML(path string, dst any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	if err := d.Decode(dst); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return fmt.Errorf("expected one YAML document: %s", path)
	}
	return nil
}

// Preview only. A dashboard can group and sum inputs, never change a posting.
func loadPatterns(dir string) (dashboard, error) {
	var d dashboard
	if err := readYAML(filepath.Join(dir, "dashboard.yaml"), &d.layout); err != nil {
		return d, err
	}
	if d.Title == "" || d.GroupBy == "" || len(d.Columns) == 0 {
		return d, fmt.Errorf("missing title, groupBy or columns")
	}
	fields := map[string]bool{}
	for _, col := range d.Columns {
		if col.Name == "" || col.Amount == "" || fields[col.Amount] {
			return d, fmt.Errorf("invalid column %q", col.Amount)
		}
		fields[col.Amount] = true
	}
	d.Totals = make([]int64, len(d.Columns))
	if err := readYAML(filepath.Join(dir, "patterns.yaml"), &d.Groups); err != nil {
		return d, err
	}
	groups := map[string]*pattern{}
	for _, g := range d.Groups {
		if g == nil || strings.TrimSpace(g.Key) == "" || strings.TrimSpace(g.Name) == "" || groups[g.Key] != nil {
			return d, fmt.Errorf("invalid or duplicate pattern")
		}
		groups[g.Key] = g
		g.Totals = make([]int64, len(d.Columns))
	}
	raw, err := os.ReadFile(filepath.Join(dir, "policy.yaml"))
	if err != nil {
		return d, err
	}
	policy, err := accounting.Parse(raw)
	if err != nil {
		return d, err
	}
	d.Version = policy.Version
	d.Names = map[string]string{}
	for _, account := range policy.Accounts {
		d.Names[account.Code] = account.Name
	}
	f, err := os.Open(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		return d, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return d, err
	}
	events, err := accounting.DecodeEvents(data)
	if err != nil {
		return d, err
	}
	jpy, _ := money.Lookup("JPY")
	seen := map[[2]string]bool{}
	recognized := map[[2]string]bool{}
	for _, e := range events {
		g := groups[e.Attributes[d.GroupBy]]
		if g == nil {
			return d, fmt.Errorf("unknown pattern for %s", e.ID)
		}
		key := [2]string{e.Source, e.ID}
		if seen[key] {
			return d, fmt.Errorf("duplicate event %s", e.ID)
		}
		seen[key] = true
		result, err := policy.Evaluate(e)
		if err != nil {
			return d, err
		}
		for _, r := range result.Recognitions {
			for _, key := range r.Coverage.Keys {
				k := [2]string{key, r.Purpose}
				if recognized[k] {
					return d, fmt.Errorf("duplicate recognition %s/%s", k[0], k[1])
				}
				recognized[k] = true
			}
		}
		for i, col := range d.Columns {
			fact, ok := e.Amounts[col.Amount]
			if i == 0 && !ok {
				return d, fmt.Errorf("missing primary amount %s", col.Amount)
			}
			var n int64
			if ok {
				amount, err := money.Parse(jpy, fact.Value)
				if err != nil {
					return d, err
				}
				n = amount.Minor
			}
			if n > math.MaxInt64-d.Totals[i] {
				return d, fmt.Errorf("total overflow for %s", col.Amount)
			}
			d.Totals[i] += n
			g.Totals[i] += n
		}
		g.Events = append(g.Events, row{e, result})
		d.Count++
	}
	return d, nil
}

func showPatterns(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	dir := os.Getenv("OSL_PREVIEW_DIR")
	custom := dir != ""
	if !custom {
		dir = "examples/logistics/patterns"
		if r.URL.Path == "/marketplace" {
			dir = "examples/marketplace/patterns"
		}
	}
	data, err := loadPatterns(dir)
	if err != nil {
		log.Printf("preview: %v", err)
		http.Error(w, "Preview unavailable. Check configuration and server logs.", http.StatusInternalServerError)
		return
	}
	data.Path = r.URL.Path
	data.Custom = custom
	if key := r.URL.Query().Get("pattern"); key != "" {
		var selected *pattern
		for _, g := range data.Groups {
			if g.Key == key {
				selected = g
				break
			}
		}
		if selected == nil {
			http.NotFound(w, r)
			return
		}
		data.Groups = []*pattern{selected}
		data.Count = len(selected.Events)
		data.Totals = selected.Totals
	}
	if err := patternPage.Execute(w, data); err != nil {
		log.Printf("render patterns: %v", err)
	}
}
