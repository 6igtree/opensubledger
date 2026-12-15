package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/6igtree/opensubledger/internal/ledger"
	"github.com/6igtree/opensubledger/internal/logistics"
	"github.com/jackc/pgx/v5"
)

const schema = `
CREATE TABLE IF NOT EXISTS logistics_closes (
 period text PRIMARY KEY CHECK (period ~ '^[0-9]{4}-(0[1-9]|1[0-2])$'),
 rule_version text NOT NULL,
 closed_at timestamptz NOT NULL DEFAULT now(),
 closed_by text NOT NULL DEFAULT current_user,
 checkpoint jsonb NOT NULL,
 journal bytea NOT NULL,
 balances bytea NOT NULL
)`

const rules = "logistics-v1"

// save serializes closing a single book. The transaction protects both the
// previous checkpoint read and all inserted closes, including multi-month input.
func save(ctx context.Context, c *pgx.Conn, r io.Reader) error {
	return pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "LOCK TABLE logistics_closes IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return err
		}
		var state logistics.State
		var version string
		err := tx.QueryRow(ctx, "SELECT rule_version, checkpoint FROM logistics_closes ORDER BY period DESC LIMIT 1").Scan(&version, &state)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && version != rules {
			return fmt.Errorf("unsupported rules %s", version)
		}
		return state.Import(r, func(month string, entries []ledger.Entry) error {
			var journal, balances bytes.Buffer
			if err := ledger.WriteCSV(&journal, entries); err != nil {
				return err
			}
			if err := writeBalances(&balances, state.Items); err != nil {
				return err
			}
			checkpoint, err := json.Marshal(state)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, "INSERT INTO logistics_closes(period,rule_version,checkpoint,journal,balances) VALUES ($1,$2,$3,$4,$5)", month, rules, checkpoint, journal.Bytes(), balances.Bytes())
			return err
		})
	})
}

func readClose(ctx context.Context, c *pgx.Conn, kind, month string, w io.Writer) error {
	query := "SELECT journal FROM logistics_closes WHERE period=$1"
	if kind == "balances" {
		query = "SELECT balances FROM logistics_closes WHERE period=$1"
	}
	var data []byte
	if err := c.QueryRow(ctx, query, month).Scan(&data); err != nil {
		return err
	}
	_, err := w.Write(data)
	return err
}

func database(args []string, w io.Writer) error {
	url := os.Getenv("OPENSUBLEDGER_DATABASE_URL")
	if url == "" {
		return fmt.Errorf("set OPENSUBLEDGER_DATABASE_URL")
	}
	ctx := context.Background()
	c, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	switch args[0] {
	case "init":
		_, err = c.Exec(ctx, schema)
		return err
	case "import":
		f, err := os.Open(args[1])
		if err != nil {
			return err
		}
		defer f.Close()
		return save(ctx, c, f)
	default:
		return readClose(ctx, c, args[0], args[1], w)
	}
}
