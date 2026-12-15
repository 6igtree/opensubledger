package main

import (
	"context"
	"encoding/json"
	"fmt"
	temporallog "go.temporal.io/sdk/log"
	"io"
	"log"
	"log/slog"
	"os"

	"github.com/6igtree/opensubledger/internal/accounting"
	"github.com/6igtree/opensubledger/internal/closing"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/client"
)

const usage = `opensubledger init
opensubledger rules validate|apply POLICY.yaml
opensubledger preview POLICY.yaml EVENT.json
opensubledger post EVENT.json
opensubledger batch EVENTS.jsonl
opensubledger trace ENTITY BOOK TRANSACTION_ID
opensubledger show|replay ENTITY BOOK SOURCE EVENT_ID
opensubledger balances|journal ENTITY BOOK YYYY-MM
opensubledger close ENTITY BOOK YYYY-MM [--async]`

func readEvent(path string) (accounting.Event, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return accounting.Event{}, err
	}
	return accounting.DecodeEvent(data)
}

func run(ctx context.Context, args []string, w io.Writer) error {
	if len(args) == 0 || args[0] == "--help" {
		_, err := fmt.Fprintln(w, usage)
		return err
	}
	op := args[0]
	var policy accounting.Policy
	var event accounting.Event
	var events []accounting.Event
	var err error
	out := json.NewEncoder(w)
	out.SetIndent("", "  ")
	switch {
	case len(args) == 3 && (op == "preview" || op == "rules" && (args[1] == "validate" || args[1] == "apply")):
		path := args[2]
		if op == "preview" {
			path = args[1]
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		policy, err = accounting.Parse(data)
		if err != nil {
			return err
		}
		if op == "preview" {
			event, err = readEvent(args[2])
			if err != nil {
				return err
			}
			result, err := policy.Evaluate(event)
			if err != nil {
				return err
			}
			return out.Encode(result)
		}
		if args[1] == "validate" {
			_, err = fmt.Fprintf(w, "valid: %s/%s v%d (%d rules)\n", policy.Entity, policy.Book, policy.Version, len(policy.Rules))
			return err
		}
	case op == "batch" && len(args) == 2:
		f, err := os.Open(args[1])
		if err != nil {
			return err
		}
		defer f.Close()
		events, err = accounting.DecodeBatch(f)
		if err != nil {
			return err
		}
	case op == "post" && len(args) == 2:
		event, err = readEvent(args[1])
		if err != nil {
			return err
		}
	case op == "close" && (len(args) == 4 || len(args) == 5 && args[4] == "--async"):
		if address := os.Getenv("TEMPORAL_ADDRESS"); address != "" {
			p := closing.Period{Entity: args[1], Book: args[2], Month: args[3]}
			c, err := client.DialContext(ctx, client.Options{HostPort: address, Logger: temporallog.NewStructuredLogger(slog.Default())})
			if err != nil {
				return err
			}
			defer c.Close()
			run, err := closing.Start(ctx, c, p)
			if err != nil {
				return err
			}
			if len(args) == 4 {
				if err := run.Get(ctx, nil); err != nil {
					return err
				}
			}
			return out.Encode(map[string]any{"workflow_id": run.GetID(), "run_id": run.GetRunID(), "waited": len(args) == 4})
		}
		if len(args) == 5 {
			return fmt.Errorf("--async requires TEMPORAL_ADDRESS")
		}
	case (op == "balances" || op == "journal" || op == "trace") && len(args) == 4, op == "init" && len(args) == 1, (op == "show" || op == "replay") && len(args) == 5:
	default:
		return fmt.Errorf("usage: %s", usage)
	}
	url := os.Getenv("OPENSUBLEDGER_DATABASE_URL")
	if url == "" {
		return fmt.Errorf("set OPENSUBLEDGER_DATABASE_URL")
	}
	c, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	var result accounting.Result
	switch op {
	case "init":
		return accounting.Init(ctx, c)
	case "rules":
		return accounting.Apply(ctx, c, policy)
	case "trace":
		results, err := accounting.Trace(ctx, c, args[1], args[2], args[3])
		if err != nil {
			return err
		}
		return out.Encode(results)
	case "batch":
		results, err := accounting.PostBatch(ctx, c, events)
		if err != nil {
			return err
		}
		return out.Encode(results)
	case "journal":
		return accounting.JournalCSV(ctx, c, args[1], args[2], args[3], w)
	case "balances":
		report, err := accounting.MonthEnd(ctx, c, args[1], args[2], args[3])
		if err != nil {
			return err
		}
		return out.Encode(report)
	case "close":
		return accounting.Close(ctx, c, args[1], args[2], args[3])
	case "replay":
		result, err = accounting.Replay(ctx, c, accounting.Event{Entity: args[1], Book: args[2], Source: args[3], ID: args[4]})
	case "show":
		result, err = accounting.Lookup(ctx, c, accounting.Event{Entity: args[1], Book: args[2], Source: args[3], ID: args[4]})
	case "post":
		result, err = accounting.Post(ctx, c, event)
	}
	if err != nil {
		return err
	}
	return out.Encode(result)
}

func main() {
	log.SetFlags(0)
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		log.Fatal(err)
	}
}
