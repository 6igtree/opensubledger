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
	Events                    []accounting.Result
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
	}
	return tracePage.Execute(w, p)
}
