package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/csv"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
)

//go:embed review.html
var reviewHTML string
var review = template.Must(template.New("review").Parse(reviewHTML))

type page struct {
	Months            []string
	Period, Rule      string
	Journal, Balances [][]string
}

func serve() error {
	url := os.Getenv("OPENSUBLEDGER_DATABASE_URL")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /patterns", showPatterns)
	mux.HandleFunc("GET /marketplace", showPatterns)
	handleReport := func(w http.ResponseWriter, r *http.Request) {
		if url == "" {
			http.Redirect(w, r, "/patterns", http.StatusFound)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; form-action 'self'")
		if err := report(w, r, url); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				http.NotFound(w, r)
				return
			}
			log.Printf("read report: %v", err)
			http.Error(w, "Report unavailable", http.StatusServiceUnavailable)
		}
	}
	mux.HandleFunc("GET /{$}", handleReport)
	mux.HandleFunc("GET /trace", handleReport)
	mux.HandleFunc("GET /parties", handleReport)
	server := http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 15 * time.Second}
	return server.ListenAndServe()
}

func report(w http.ResponseWriter, r *http.Request, url string) error {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	c, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	if _, err = c.Exec(ctx, "SET default_transaction_read_only = on"); err != nil {
		return err
	}
	if r.URL.Path == "/parties" {
		return partyReport(ctx, c, w, r)
	}
	if r.URL.Path == "/trace" {
		return transactionReport(ctx, c, w, r)
	}
	p := page{Period: r.URL.Query().Get("month")}
	rows, err := c.Query(ctx, "SELECT period FROM logistics_closes ORDER BY period DESC")
	if err != nil {
		return err
	}
	p.Months, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if p.Period == "" && len(p.Months) > 0 {
		p.Period = p.Months[0]
	}
	if p.Period != "" {
		var journal, balances []byte
		err = c.QueryRow(ctx, "SELECT journal,balances,rule_version FROM logistics_closes WHERE period=$1", p.Period).Scan(&journal, &balances, &p.Rule)
		if err != nil {
			return err
		}
		if kind := r.URL.Query().Get("csv"); kind == "journal" || kind == "balances" {
			data := journal
			if kind == "balances" {
				data = balances
			}
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s-%s.csv", kind, p.Period))
			_, err = w.Write(data)
			return err
		}
		p.Journal, err = records(journal)
		if err != nil {
			return err
		}
		p.Balances, err = records(balances)
		if err != nil {
			return err
		}
	}
	return review.Execute(w, p)
}

func records(data []byte) ([][]string, error) {
	rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("missing CSV header")
	}
	return rows[1:], nil
}
