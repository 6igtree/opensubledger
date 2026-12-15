package accounting

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/big"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"go.yaml.in/yaml/v3"
)

type Directory struct {
	Entity  string
	Parties []Party
}
type Party struct {
	ID, Name   string
	Roles      []string
	References []Reference
}
type Reference struct {
	System, Role, Code string
}

// Additive imports never silently reassign an external code or rename a party.
func ImportParties(ctx context.Context, c *pgx.Conn, data []byte) error {
	var d Directory
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&d); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF || !token.MatchString(d.Entity) || len(d.Parties) == 0 {
		return fmt.Errorf("expected one entity with parties")
	}
	return pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		for _, p := range d.Parties {
			if !token.MatchString(p.ID) || strings.TrimSpace(p.Name) == "" || len(p.Roles) == 0 {
				return fmt.Errorf("invalid party %q", p.ID)
			}
			_, err := tx.Exec(ctx, "INSERT INTO counterparties VALUES($1,$2,$3) ON CONFLICT DO NOTHING", d.Entity, p.ID, p.Name)
			if err != nil {
				return err
			}
			var name string
			if err = tx.QueryRow(ctx, "SELECT name FROM counterparties WHERE entity=$1 AND id=$2", d.Entity, p.ID).Scan(&name); err != nil {
				return err
			}
			if name != p.Name {
				return fmt.Errorf("conflicting name for %s", p.ID)
			}
			roles := map[string]bool{}
			for _, role := range p.Roles {
				if !token.MatchString(role) {
					return fmt.Errorf("invalid role %q", role)
				}
				roles[role] = true
				if _, err = tx.Exec(ctx, "INSERT INTO counterparty_roles VALUES($1,$2,$3) ON CONFLICT DO NOTHING", d.Entity, p.ID, role); err != nil {
					return err
				}
			}
			for _, ref := range p.References {
				if !roles[ref.Role] || !token.MatchString(ref.System) || !token.MatchString(ref.Code) {
					return fmt.Errorf("invalid reference for %s", p.ID)
				}
				_, err = tx.Exec(ctx, `INSERT INTO counterparty_refs VALUES($1,$2,$3,$4,$5)
 ON CONFLICT(entity,party,role,system_id) DO NOTHING`, d.Entity, p.ID, ref.Role, ref.System, ref.Code)
				if err != nil {
					return err
				}
				var code string
				if err = tx.QueryRow(ctx, "SELECT external_id FROM counterparty_refs WHERE entity=$1 AND party=$2 AND role=$3 AND system_id=$4", d.Entity, p.ID, ref.Role, ref.System).Scan(&code); err != nil {
					return err
				}
				if code != ref.Code {
					return fmt.Errorf("conflicting reference for %s", p.ID)
				}
			}
		}
		return nil
	})
}

func PartyNames(ctx context.Context, c *pgx.Conn, entity string, ids []string) (map[string]string, error) {
	names := map[string]string{}
	rows, err := c.Query(ctx, "SELECT id,name FROM counterparties WHERE entity=$1 AND id=ANY($2::text[])", entity, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err = rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		names[id] = name
	}
	return names, rows.Err()
}

type PartyBalance struct {
	Party       string     `json:"party"`
	Name        string     `json:"name"`
	Account     string     `json:"account"`
	AccountName string     `json:"account_name"`
	Side        string     `json:"side"`
	Remaining   string     `json:"remaining_jpy"`
	Items       []OpenItem `json:"items"`
}
type PartyReport struct {
	Entity string         `json:"entity"`
	Book   string         `json:"book"`
	Month  string         `json:"month"`
	Closed bool           `json:"closed"`
	Rows   []PartyBalance `json:"rows"`
}

func PartyBalances(ctx context.Context, c *pgx.Conn, entity, book, month string) (PartyReport, error) {
	r, err := MonthEnd(ctx, c, entity, book, month)
	if err != nil {
		return PartyReport{}, err
	}
	out := PartyReport{entity, book, month, r.Closed, []PartyBalance{}}
	if len(r.Items) == 0 {
		return out, nil
	}
	var labels map[string]string
	err = c.QueryRow(ctx, `SELECT jsonb_object_agg(a->>'Code',a->>'Name')
 FROM (SELECT definition FROM accounting_policies WHERE entity=$1 AND book=$2 AND effective_from<($3::text::date + interval '1 month') ORDER BY effective_from DESC LIMIT 1) p
 CROSS JOIN LATERAL jsonb_array_elements(p.definition->'Accounts') a`, entity, book, month+"-01").Scan(&labels)
	if err != nil {
		return PartyReport{}, err
	}
	ids := make([]string, 0, len(r.Items))
	for _, i := range r.Items {
		ids = append(ids, i.Party)
	}
	names, err := PartyNames(ctx, c, entity, ids)
	if err != nil {
		return PartyReport{}, err
	}
	sort.SliceStable(r.Items, func(i, j int) bool {
		a, b := r.Items[i], r.Items[j]
		if a.Party != b.Party {
			return a.Party < b.Party
		}
		if a.Account != b.Account {
			return a.Account < b.Account
		}
		return a.Side < b.Side
	})
	var row *PartyBalance
	var total big.Int
	for _, i := range r.Items {
		if row == nil || row.Party != i.Party || row.Account != i.Account || row.Side != i.Side {
			out.Rows = append(out.Rows, PartyBalance{Party: i.Party, Name: names[i.Party], Account: i.Account, AccountName: labels[i.Account], Side: i.Side})
			row = &out.Rows[len(out.Rows)-1]
			total.SetInt64(0)
		}
		row.Items = append(row.Items, i)
		total.Add(&total, big.NewInt(i.Remaining))
		row.Remaining = total.String()
	}
	return out, nil
}
