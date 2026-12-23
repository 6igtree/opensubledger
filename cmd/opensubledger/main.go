package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"strconv"
	"strings"

	pb "github.com/6igtree/opensubledger/gen/opensubledger/v1alpha1"
	"github.com/6igtree/opensubledger/internal/accounting"
	"github.com/6igtree/opensubledger/internal/closing"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/client"
	temporallog "go.temporal.io/sdk/log"
	"google.golang.org/protobuf/encoding/protojson"
)

const usage = `opensubledger init
opensubledger parties apply DIRECTORY.yaml
opensubledger party-code ENTITY PARTY ROLE SYSTEM
opensubledger rules validate POLICY.yaml [EVENT_TYPES.yaml]
opensubledger types validate|apply EVENT_TYPES.yaml
opensubledger types list
opensubledger rules apply POLICY.yaml [--acknowledge PURPOSE[,PURPOSE...]]
opensubledger preview POLICY.yaml EVENT.json
opensubledger submit EVENTS.json|EVENTS.jsonl
opensubledger quarantine ENTITY BOOK YYYY-MM
opensubledger resolve ENTITY BOOK SOURCE EVENT_ID ATTEMPT OPERATION_ID DATE|dismiss VERSION REVIEWER REASON
opensubledger dismiss-conflict ENTITY SOURCE EVENT_ID DIGEST REVIEWER REASON
opensubledger request-reinstatement BOOK EVENT.json
opensubledger reinstatement ENTITY OPERATION_ID
opensubledger approve-reinstatement|reject-reinstatement ENTITY OPERATION_ID DIGEST REVIEWER
opensubledger withdraw-reinstatement ENTITY OPERATION_ID DIGEST REVIEWER REASON
opensubledger post-reinstatement ENTITY OPERATION_ID
opensubledger series ENTITY BOOK SOURCE EVENT_ID PURPOSE
opensubledger show ENTITY SOURCE EVENT_ID
opensubledger replay ENTITY BOOK SOURCE EVENT_ID
opensubledger backfill ENTITY BOOK OPERATION_ID FROM_DATE THROUGH_DATE EVENT_TYPE POLICY_VERSION
opensubledger backfill-status ENTITY OPERATION_ID
opensubledger retry ENTITY BOOK SOURCE EVENT_ID OPERATION_ID [POLICY_VERSION]
opensubledger trace ENTITY BOOK TRANSACTION_ID
opensubledger held ENTITY BOOK YYYY-MM
opensubledger unresolved ENTITY BOOK YYYY-MM
opensubledger balances|journal|party-balances ENTITY BOOK YYYY-MM
opensubledger schedule-deferral ENTITY BOOK SCHEDULE_ID DUE_DATE PURPOSE ITEM AMOUNT
opensubledger deferrals ENTITY BOOK
opensubledger dismiss-deferral ENTITY BOOK SCHEDULE_ID REVIEWER REASON
opensubledger close-check ENTITY BOOK YYYY-MM
opensubledger close ENTITY BOOK YYYY-MM
opensubledger review RUN_ID
opensubledger approve|reject RUN_ID REVIEWER`

// arity lists the argument count of each command, including its name.
var arity = map[string]int{
	"request-reinstatement": 3, "reinstatement": 3, "approve-reinstatement": 5, "reject-reinstatement": 5, "withdraw-reinstatement": 6, "post-reinstatement": 3,
	"resolve": 11, "series": 6, "quarantine": 4, "dismiss-conflict": 7, "init": 1, "types": 3, "parties": 3, "party-code": 5, "rules": 3, "preview": 3, "submit": 2, "show": 4, "replay": 5, "retry": 6, "backfill": 8, "backfill-status": 3,
	"schedule-deferral": 8, "deferrals": 3, "dismiss-deferral": 6, "close-check": 4,
	"trace": 4, "held": 4, "unresolved": 4, "balances": 4, "journal": 4, "party-balances": 4, "close": 4, "review": 2, "approve": 3, "reject": 3,
}

func run(ctx context.Context, args []string, w io.Writer) error {
	if len(args) == 0 || args[0] == "--help" {
		_, err := fmt.Fprintln(w, usage)
		return err
	}
	op := args[0]
	n, ok := arity[op]
	optional := op == "retry" && len(args) == n+1 || op == "rules" && len(args) == n+2 && args[1] == "apply" && args[3] == "--acknowledge"
	optional = optional || op == "rules" && len(args) == n+1 && args[1] == "validate" || op == "types" && len(args) == 2 && args[1] == "list"
	if !ok || len(args) != n && !optional || op == "rules" && args[1] != "validate" && args[1] != "apply" || op == "parties" && args[1] != "apply" ||
		op == "types" && len(args) == n && args[1] != "validate" && args[1] != "apply" {
		return fmt.Errorf("usage: %s", usage)
	}
	out := json.NewEncoder(w)
	out.SetIndent("", "  ")
	// Offline commands need neither the database nor Temporal.
	switch {
	case op == "types" && args[1] == "validate":
		types, err := readTypes(args[2])
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "valid: %d event types\n", len(types))
		return err
	case op == "preview" || op == "rules":
		path := args[2]
		if op == "preview" {
			path = args[1]
		}
		policy, err := readPolicy(path)
		if err != nil {
			return err
		}
		if op == "preview" {
			data, err := os.ReadFile(args[2])
			if err != nil {
				return err
			}
			e, err := accounting.DecodeEvent(data)
			if err != nil {
				return err
			}
			d, err := policy.Evaluate(e)
			if err != nil {
				return err
			}
			return out.Encode(d)
		}
		if args[1] == "validate" {
			if len(args) == n+1 {
				types, err := readTypes(args[3])
				if err != nil {
					return err
				}
				if err := policy.CheckTypes(types); err != nil {
					return err
				}
			}
			_, err = fmt.Fprintf(w, "valid: %s/%s v%d (%d rules)\n", policy.Entity, policy.Book, policy.Version, len(policy.Rules))
			return err
		}
	case op == "close":
		tc, err := temporalClient(ctx)
		if err != nil {
			return err
		}
		defer tc.Close()
		execution, err := closing.Start(ctx, tc, closing.Period{Entity: args[1], Book: args[2], Month: args[3]})
		if err != nil {
			return err
		}
		return out.Encode(map[string]string{"workflow_id": execution.GetID(), "run_id": execution.GetRunID()})
	}
	// init needs an administrator, approve and reject the approver role,
	// everything else osl_app.
	env := "OPENSUBLEDGER_DATABASE_URL"
	switch op {
	case "init":
		env = "OPENSUBLEDGER_ADMIN_URL"
	case "dismiss-deferral", "resolve", "approve", "reject", "dismiss-conflict", "approve-reinstatement", "reject-reinstatement", "withdraw-reinstatement":
		env = "OPENSUBLEDGER_APPROVER_URL"
	}
	url := os.Getenv(env)
	if url == "" {
		return fmt.Errorf("set %s", env)
	}
	db, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer db.Close(ctx)
	result, err := execute(ctx, db, args, w)
	if err != nil && op != "submit" || result == nil {
		return err
	}
	return errors.Join(out.Encode(result), err)
}

// execute calls the same application functions a future API exposes.
func execute(ctx context.Context, db accounting.DB, args []string, w io.Writer) (any, error) {
	switch args[0] {
	case "init":
		return nil, accounting.Init(ctx, db)
	case "types":
		if args[1] == "list" {
			types, err := accounting.EventTypes(ctx, db)
			if err != nil {
				return nil, err
			}
			list := make([]json.RawMessage, len(types))
			for i, t := range types {
				if list[i], err = protojson.Marshal(t); err != nil {
					return nil, err
				}
			}
			return list, nil
		}
		types, err := readTypes(args[2])
		if err != nil {
			return nil, err
		}
		return nil, accounting.ApplyEventTypes(ctx, db, types...)
	case "rules":
		p, err := readPolicy(args[2])
		if err != nil {
			return nil, err
		}
		// New purposes that overlap used ones must be named after review.
		var acknowledge []string
		if len(args) == 5 {
			acknowledge = strings.Split(args[4], ",")
		}
		return nil, accounting.Apply(ctx, db, p, acknowledge...)
	case "parties":
		data, err := os.ReadFile(args[2])
		if err != nil {
			return nil, err
		}
		return nil, accounting.ImportParties(ctx, db, data)
	case "party-code":
		code, err := accounting.PartyCode(ctx, db, args[1], args[2], args[3], args[4])
		if err != nil {
			return nil, fmt.Errorf("counterparty mapping unavailable: %w", err)
		}
		return map[string]string{"code": code}, nil
	case "submit":
		data, err := os.ReadFile(args[1])
		if err != nil {
			return nil, err
		}
		raws, err := accounting.SplitEvents(data)
		if err != nil {
			return nil, err
		}
		return submit(ctx, db, raws)
	case "quarantine":
		return accounting.Quarantine(ctx, db, args[1], args[2], args[3])
	case "resolve":
		n, err := strconv.Atoi(args[5])
		if err != nil {
			return nil, err
		}
		v, err := strconv.Atoi(args[8])
		if err != nil {
			return nil, err
		}
		date := args[7]
		if date == "dismiss" {
			date = ""
		}
		return accounting.Resolve(ctx, db, args[1], args[2], args[3], args[4], n, args[6], date, v, args[9], args[10])
	case "dismiss-conflict":
		return accounting.DismissConflict(ctx, db, args[1], args[2], args[3], args[4], args[5], args[6])
	case "request-reinstatement":
		raw, err := os.ReadFile(args[2])
		if err != nil {
			return nil, err
		}
		return accounting.RequestReinstatement(ctx, db, args[1], raw)
	case "reinstatement":
		return accounting.GetReinstatement(ctx, db, args[1], args[2])
	case "approve-reinstatement", "reject-reinstatement":
		return accounting.DecideReinstatement(ctx, db, args[1], args[2], args[3], args[4], args[0] == "approve-reinstatement")
	case "withdraw-reinstatement":
		return accounting.WithdrawReinstatement(ctx, db, args[1], args[2], args[3], args[4], args[5])
	case "post-reinstatement":
		return accounting.PostReinstatement(ctx, db, args[1], args[2])
	case "series":
		return accounting.Series(ctx, db, args[1], args[2], args[3], args[4], args[5])
	case "show":
		return accounting.Lookup(ctx, db, args[1], args[2], args[3])
	case "replay":
		return accounting.Replay(ctx, db, args[1], args[2], args[3], args[4])
	case "trace":
		return accounting.Trace(ctx, db, args[1], args[2], args[3])
	case "backfill":
		version, err := strconv.Atoi(args[7])
		if err != nil {
			return nil, err
		}
		return (accounting.Backfill{Entity: args[1], Book: args[2], OperationID: args[3], From: args[4], Through: args[5], EventType: args[6], Version: version}).Request(ctx, db)
	case "backfill-status":
		return accounting.GetBackfill(ctx, db, args[1], args[2])
	case "retry":
		version := 0
		if len(args) == 7 {
			v, err := strconv.Atoi(args[6])
			if err != nil || v <= 0 {
				return nil, fmt.Errorf("invalid policy version %q", args[6])
			}
			version = v
		}
		return accounting.Retry(ctx, db, args[1], args[2], args[3], args[4], args[5], version)
	case "schedule-deferral":
		return (accounting.Deferral{Entity: args[1], Book: args[2], ID: args[3], DueDate: args[4], Purpose: args[5], Item: args[6], Amount: args[7]}).Schedule(ctx, db)
	case "deferrals":
		return accounting.Deferrals(ctx, db, args[1], args[2])
	case "dismiss-deferral":
		return accounting.DismissDeferral(ctx, db, args[1], args[2], args[3], args[4], args[5])
	case "close-check":
		return accounting.CheckClose(ctx, db, args[1], args[2], args[3])
	case "unresolved":
		return accounting.Unresolved(ctx, db, args[1], args[2], args[3])
	case "held":
		return accounting.Held(ctx, db, args[1], args[2], args[3])
	case "balances":
		return accounting.MonthEnd(ctx, db, args[1], args[2], args[3])
	case "party-balances":
		return accounting.PartyBalances(ctx, db, args[1], args[2], args[3])
	case "journal":
		return nil, accounting.JournalCSV(ctx, db, args[1], args[2], args[3], w)
	}
	// review, approve, reject
	review, err := accounting.LoadReview(ctx, db, args[1])
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("review unavailable: check workflow status and run ID")
	}
	if err != nil || args[0] == "review" {
		return review, err
	}
	if review.RecordedAt != nil {
		return nil, fmt.Errorf("already decided: %s", review.Decision)
	}
	// The approval is the database record; the signal only wakes the
	// workflow, which also finds the approval by itself. Repeating the same
	// decision records nothing new and sends the signal again.
	state, err := accounting.Decide(ctx, db, args[1], review.Summary.Digest, args[2], args[0] == "approve")
	if err != nil {
		return nil, err
	}
	tc, err := temporalClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s recorded, the workflow will confirm it: %w", state, err)
	}
	defer tc.Close()
	p := closing.Period{Entity: review.Request.Entity, Book: review.Request.Book, Month: review.Request.Month}
	if err = tc.SignalWorkflow(ctx, p.ID(), args[1], closing.Signal, nil); err != nil {
		return nil, fmt.Errorf("%s recorded, the workflow will confirm it: %w", state, err)
	}
	return map[string]string{"decision": state, "run_id": args[1]}, nil
}

// submit registers events given as JSON. The outcomes are printed even if
// some were rejected, which is an error of the command.
func submit(ctx context.Context, db accounting.DB, raws []json.RawMessage) (any, error) {
	outcomes, err := accounting.SubmitJSON(ctx, db, raws...)
	if err != nil {
		return nil, err
	}
	rejected := 0
	for _, o := range outcomes {
		if o.Rejected != nil {
			rejected++
		}
	}
	if rejected > 0 {
		err = fmt.Errorf("%d of %d events rejected", rejected, len(outcomes))
	}
	return outcomes, err
}

func readTypes(path string) ([]*pb.EventType, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return accounting.ParseEventTypes(data)
}

func readPolicy(path string) (accounting.Policy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return accounting.Policy{}, err
	}
	return accounting.Parse(data)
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
