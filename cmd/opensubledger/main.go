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
opensubledger parties apply DIRECTORY.yaml
opensubledger held ENTITY BOOK YYYY-MM
opensubledger party-balances ENTITY BOOK YYYY-MM
opensubledger party-code ENTITY PARTY ROLE SYSTEM
opensubledger rules validate|apply POLICY.yaml
opensubledger preview POLICY.yaml EVENT.json
opensubledger post EVENT.json
opensubledger batch EVENTS.jsonl
opensubledger trace ENTITY BOOK TRANSACTION_ID
opensubledger show|replay ENTITY BOOK SOURCE EVENT_ID
opensubledger balances|journal ENTITY BOOK YYYY-MM
opensubledger close ENTITY BOOK YYYY-MM [--async]
opensubledger review RUN_ID
opensubledger approve|reject RUN_ID REVIEWER`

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
		p := closing.Period{Entity: args[1], Book: args[2], Month: args[3]}
		client, err := temporalClient(ctx)
		if err != nil {
			return err
		}
		defer client.Close()
		execution, err := closing.Start(ctx, client, p)
		if err != nil {
			return err
		}
		return out.Encode(map[string]string{"workflow_id": execution.GetID(), "run_id": execution.GetRunID()})
	case op == "review" && len(args) == 2, (op == "approve" || op == "reject") && len(args) == 3:
	case op == "parties" && len(args) == 3 && args[1] == "apply", op == "party-code" && len(args) == 5:
	case (op == "held" || op == "party-balances" || op == "balances" || op == "journal" || op == "trace") && len(args) == 4, op == "init" && len(args) == 1, (op == "show" || op == "replay") && len(args) == 5:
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
	case "parties":
		data, err := os.ReadFile(args[2])
		if err != nil {
			return err
		}
		return accounting.ImportParties(ctx, c, data)
	case "party-code":
		var code string
		err = c.QueryRow(ctx, "SELECT external_id FROM counterparty_refs WHERE entity=$1 AND party=$2 AND role=$3 AND system_id=$4", args[1], args[2], args[3], args[4]).Scan(&code)
		if err != nil {
			return fmt.Errorf("counterparty mapping unavailable: %w", err)
		}
		return out.Encode(map[string]string{"code": code})
	case "held":
		r, err := accounting.Held(ctx, c, args[1], args[2], args[3])
		if err != nil {
			return err
		}
		return out.Encode(r)
	case "party-balances":
		r, err := accounting.PartyBalances(ctx, c, args[1], args[2], args[3])
		if err != nil {
			return err
		}
		return out.Encode(r)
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
	case "review", "approve", "reject":
		var p closing.Period
		var summary accounting.Review
		var state, reviewer string
		err = c.QueryRow(ctx, `SELECT entity,book,to_char(period,'YYYY-MM'),summary,coalesce(outcome,'PENDING'),coalesce(reviewer,'')
 FROM close_reviews LEFT JOIN close_decisions USING(run_id) WHERE run_id=$1`, args[1]).Scan(&p.Entity, &p.Book, &p.Month, &summary, &state, &reviewer)
		if err == pgx.ErrNoRows {
			return fmt.Errorf("review unavailable: check workflow status and run ID")
		}
		if err != nil {
			return err
		}
		if op == "review" {
			return out.Encode(map[string]any{"period": p, "run_id": args[1], "summary": summary, "decision": state, "reviewer": reviewer})
		}
		if state != "PENDING" {
			return fmt.Errorf("already decided: %s", state)
		}
		if !accounting.ValidReviewer(args[2]) {
			return fmt.Errorf("invalid reviewer ID")
		}
		tc, err := temporalClient(ctx)
		if err != nil {
			return err
		}
		defer tc.Close()
		if err = tc.SignalWorkflow(ctx, p.ID(), args[1], closing.Signal, closing.Decision{Action: op, Reviewer: args[2]}); err != nil {
			return err
		}
		return out.Encode(map[string]string{"submitted": op, "run_id": args[1]})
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

func temporalClient(ctx context.Context) (client.Client, error) {
	address := os.Getenv("TEMPORAL_ADDRESS")
	if address == "" {
		return nil, fmt.Errorf("monthly close requires TEMPORAL_ADDRESS")
	}
	return client.DialContext(ctx, client.Options{HostPort: address, Logger: temporallog.NewStructuredLogger(slog.Default())})
}
