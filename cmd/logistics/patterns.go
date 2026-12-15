package main

import (
	"bufio"
	_ "embed"
	"fmt"
	"go.yaml.in/yaml/v3"
	"html/template"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/6igtree/opensubledger/internal/accounting"
)

//go:embed patterns.html
var patternsHTML string

func yen(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s + " 円"
}

var patternPage = template.Must(template.New("patterns").Funcs(template.FuncMap{"yen": yen}).Parse(patternsHTML))

type definition struct {
	Key               string `yaml:"id"`
	Name, Description string
	PayrollNote       string `yaml:"payrollNote"`
}
type pattern struct {
	definition
	Fare, Cost, Payroll int64
	Deliveries          []accounting.Result
}
type dashboard struct {
	Version    int
	Groups     []*pattern
	Names      map[string]string
	Count      int
	Fare, Cost int64
}

// The sample gallery evaluates synthetic events only. It never queries the user's book.
func loadPatterns(dir string) (dashboard, error) {
	var d dashboard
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
	catalog, err := os.Open(filepath.Join(dir, "patterns.yaml"))
	if err != nil {
		return d, err
	}
	defer catalog.Close()
	var definitions []definition
	decoder := yaml.NewDecoder(catalog)
	decoder.KnownFields(true)
	if err := decoder.Decode(&definitions); err != nil {
		return d, err
	}
	if decoder.Decode(new(any)) != io.EOF || len(definitions) == 0 {
		return d, fmt.Errorf("expected one nonempty pattern list")
	}
	groups := map[string]*pattern{}
	for _, def := range definitions {
		if strings.TrimSpace(def.Key) == "" || strings.TrimSpace(def.Name) == "" || groups[def.Key] != nil {
			return d, fmt.Errorf("invalid or duplicate pattern %q", def.Key)
		}
		g := &pattern{definition: def}
		groups[def.Key] = g
		d.Groups = append(d.Groups, g)
	}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		e, err := accounting.DecodeEvent(scanner.Bytes())
		if err != nil {
			return d, err
		}
		result, err := policy.Evaluate(e)
		if err != nil {
			return d, err
		}
		g := groups[e.Attributes["pattern"]]
		if g == nil {
			return d, fmt.Errorf("unknown pattern for %s", e.ID)
		}
		g.Deliveries = append(g.Deliveries, result)
		g.Payroll += e.Amounts["payroll_input"]
		for _, entry := range result.Entries {
			for _, line := range entry.Postings {
				if line.Item != "open" {
					continue
				}
				if line.Side == "debit" {
					g.Fare += line.Yen
					d.Fare += line.Yen
				} else {
					g.Cost += line.Yen
					d.Cost += line.Yen
				}
			}
		}
		d.Count++
	}
	return d, scanner.Err()
}

func showPatterns(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	data, err := loadPatterns("examples/logistics/patterns")
	if err != nil {
		http.Error(w, "Sample unavailable", http.StatusInternalServerError)
		return
	}
	key := r.URL.Query().Get("pattern")
	if key != "" {
		for _, g := range data.Groups {
			if g.Key == key {
				data.Groups = []*pattern{g}
				data.Count = len(g.Deliveries)
				data.Fare = g.Fare
				data.Cost = g.Cost
				break
			}
		}
		if len(data.Groups) != 1 || data.Groups[0].Key != key {
			http.NotFound(w, r)
			return
		}
	}
	if err := patternPage.Execute(w, data); err != nil {
		log.Printf("render patterns: %v", err)
	}
}
