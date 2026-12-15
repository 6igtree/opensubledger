package main

import (
	"context"
	_ "embed"
	"html/template"
	"net/http"

	"github.com/6igtree/opensubledger/internal/accounting"
	"github.com/jackc/pgx/v5"
)

//go:embed trace.html
var traceHTML string

var tracePage = template.Must(template.New("trace").Funcs(template.FuncMap{"yen": yen}).Parse(traceHTML))

type traceReport struct {
	Entity, Book, Transaction string
	Events                    []accounting.Submission
	Names                     map[string]string
}

func transactionReport(ctx context.Context, c *pgx.Conn, w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	p := traceReport{Entity: q.Get("entity"), Book: q.Get("book"), Transaction: q.Get("transaction")}
	if p.Transaction != "" {
		if p.Entity == "" || p.Book == "" {
			http.Error(w, "法人・帳簿を指定してください", http.StatusBadRequest)
			return nil
		}
		var initialized bool
		if err := c.QueryRow(ctx, "SELECT to_regclass('accounting_events') IS NOT NULL").Scan(&initialized); err != nil {
			return err
		}
		if !initialized {
			http.Error(w, "会計コアの初期化が必要です。core init を実行してください。", http.StatusServiceUnavailable)
			return nil
		}
		rows, err := accounting.Trace(ctx, c, p.Entity, p.Book, p.Transaction)
		if err != nil {
			return err
		}
		p.Events = rows
		var ids []string
		for _, v := range rows {
			for _, b := range v.Books {
				if b.Decision == nil {
					continue
				}
				for _, r := range b.Decision.Recognitions {
					for _, l := range r.Lines {
						if l.Party != "" {
							ids = append(ids, l.Party)
						}
					}
				}
			}
		}
		p.Names, err = accounting.PartyNames(ctx, c, p.Entity, ids)
		if err != nil {
			return err
		}
	}
	return tracePage.Execute(w, p)
}

//go:embed parties.html
var partiesHTML string

var partiesPage = template.Must(template.New("parties").Funcs(template.FuncMap{"yen": yen}).Parse(partiesHTML))

func partyReport(ctx context.Context, c *pgx.Conn, w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	p := accounting.PartyReport{Entity: q.Get("entity"), Book: q.Get("book"), Month: q.Get("month")}
	if p.Month != "" {
		if accounting.ValidatePeriod(p.Entity, p.Book, p.Month) != nil {
			http.Error(w, "法人・帳簿・対象月を確認してください", 400)
			return nil
		}
		var err error
		p, err = accounting.PartyBalances(ctx, c, p.Entity, p.Book, p.Month)
		if err != nil {
			return err
		}
	}
	return partiesPage.Execute(w, p)
}
