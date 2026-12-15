CREATE TABLE IF NOT EXISTS accounting_books (
 entity text NOT NULL, book text NOT NULL,
 PRIMARY KEY (entity,book)
);
CREATE TABLE IF NOT EXISTS accounting_policies (
 entity text NOT NULL, book text NOT NULL, version bigint NOT NULL CHECK(version>0),
 effective_from date NOT NULL, definition jsonb NOT NULL,
 applied_at timestamptz NOT NULL DEFAULT now(), applied_by text NOT NULL DEFAULT current_user,
 PRIMARY KEY(entity,book,version), UNIQUE(entity,book,effective_from),
 FOREIGN KEY(entity,book) REFERENCES accounting_books
);
CREATE TABLE IF NOT EXISTS accounting_closes (
 entity text NOT NULL, book text NOT NULL, period date NOT NULL CHECK(extract(day from period)=1),
 closed_at timestamptz NOT NULL DEFAULT now(), closed_by text NOT NULL DEFAULT current_user,
 PRIMARY KEY(entity,book,period), FOREIGN KEY(entity,book) REFERENCES accounting_books
);
CREATE TABLE IF NOT EXISTS accounting_events (
 entity text NOT NULL, book text NOT NULL, source text NOT NULL, event_id text NOT NULL,
 subject text NOT NULL, accounting_date date NOT NULL, version bigint NOT NULL,
 payload jsonb NOT NULL, recorded_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(entity,book,source,event_id),
 UNIQUE(entity,book,source,event_id,subject),
 FOREIGN KEY(entity,book,version) REFERENCES accounting_policies
);
-- Existing rows were always posted. Preserve their replay and policy versions.
ALTER TABLE accounting_events ADD COLUMN IF NOT EXISTS action text NOT NULL DEFAULT 'POST';
ALTER TABLE accounting_events ADD COLUMN IF NOT EXISTS decision_rule text NOT NULL DEFAULT '';
ALTER TABLE accounting_events ADD COLUMN IF NOT EXISTS reason text NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS accounting_events_transaction_idx
 ON accounting_events(entity,book,(payload->>'transaction_id'),accounting_date);

CREATE TABLE IF NOT EXISTS journal_entries (
 entity text NOT NULL, book text NOT NULL, source text NOT NULL, event_id text NOT NULL,
 subject text NOT NULL, purpose text NOT NULL, rule_id text NOT NULL, ordinal integer NOT NULL,
 postings jsonb NOT NULL CHECK(jsonb_typeof(postings)='array' AND jsonb_array_length(postings)>=2),
 PRIMARY KEY(entity,book,subject,purpose),
 UNIQUE(entity,book,source,event_id,ordinal),
 FOREIGN KEY(entity,book,source,event_id,subject) REFERENCES accounting_events(entity,book,source,event_id,subject)
);

-- One immutable row contains the entire journal, including both sides.
CREATE OR REPLACE FUNCTION osl_check_journal() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
 line jsonb;
 balance numeric := 0;
BEGIN
 FOR line IN SELECT * FROM jsonb_array_elements(NEW.postings) LOOP
  IF (line->>'side' IN ('debit','credit') AND length(line->>'account')>0
      AND jsonb_typeof(line->'yen')='number' AND (line->>'yen')::bigint>0) IS NOT TRUE THEN
   RAISE EXCEPTION 'invalid posting';
  END IF;
  balance := balance + CASE WHEN line->>'side'='debit' THEN 1 ELSE -1 END * (line->>'yen')::numeric;
 END LOOP;
 IF balance <> 0 THEN RAISE EXCEPTION 'unbalanced journal'; END IF;
 RETURN NEW;
END $$;
CREATE OR REPLACE FUNCTION osl_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION '% is append-only', TG_TABLE_NAME; END $$;

-- NULL identifies legacy decisions without a frozen journal plan.
ALTER TABLE accounting_events ADD COLUMN IF NOT EXISTS expected_entries jsonb
 CHECK(jsonb_typeof(expected_entries)='array');
CREATE INDEX IF NOT EXISTS accounting_events_period_idx ON accounting_events(entity,book,accounting_date);

CREATE TABLE IF NOT EXISTS held_events (
 entity text NOT NULL, book text NOT NULL, source text NOT NULL, event_id text NOT NULL,
 accounting_date date NOT NULL, payload jsonb NOT NULL, received_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 closed_through date NOT NULL,
 PRIMARY KEY(entity,book,source,event_id),
 FOREIGN KEY(entity,book,closed_through) REFERENCES accounting_closes
);
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON held_events FOR EACH ROW EXECUTE FUNCTION osl_immutable();

-- The first close establishes the start. Never absorb an earlier open month.
CREATE OR REPLACE FUNCTION osl_can_close(ent text,bk text,target date) RETURNS boolean LANGUAGE sql AS $$
 WITH history AS (
  SELECT min(period) first_month,max(period) last_month,count(*) n FROM accounting_closes
  WHERE entity=ent AND book=bk
 )
 SELECT NOT EXISTS(SELECT FROM accounting_events WHERE entity=ent AND book=bk
                   AND accounting_date<coalesce(first_month,target))
 AND (n=0 OR (target=last_month+interval '1 month'
      AND n=12*(extract(year FROM target)-extract(year FROM first_month))
             +extract(month FROM target)-extract(month FROM first_month)))
 FROM history
$$;
CREATE OR REPLACE FUNCTION osl_close_order() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM 1 FROM accounting_books WHERE entity=NEW.entity AND book=NEW.book FOR UPDATE;
 IF NOT osl_can_close(NEW.entity,NEW.book,NEW.period) THEN
  RAISE EXCEPTION 'non-contiguous close %',NEW.period;
 END IF;
 RETURN NEW;
END $$;
CREATE OR REPLACE TRIGGER close_order BEFORE INSERT ON accounting_closes FOR EACH ROW EXECUTE FUNCTION osl_close_order();

CREATE OR REPLACE FUNCTION osl_open_period() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE d date;
BEGIN
 PERFORM 1 FROM accounting_books WHERE entity=NEW.entity AND book=NEW.book FOR UPDATE;
 IF TG_TABLE_NAME='accounting_events' THEN
  IF EXISTS(SELECT FROM held_events WHERE (entity,book,source,event_id)=(NEW.entity,NEW.book,NEW.source,NEW.event_id)) THEN
   RAISE EXCEPTION 'event already held';
  END IF;
  IF NOT ((NEW.action='POST' AND NEW.decision_rule='' AND NEW.reason='')
      OR (NEW.action='NO_POSTING' AND NEW.decision_rule<>'' AND btrim(NEW.reason)<>'')) THEN
    RAISE EXCEPTION 'invalid accounting decision';
  END IF;
  d := NEW.accounting_date;
 ELSE
  SELECT accounting_date INTO STRICT d FROM accounting_events
   WHERE entity=NEW.entity AND book=NEW.book AND source=NEW.source AND event_id=NEW.event_id AND action='POST';
 END IF;
 IF EXISTS(SELECT 1 FROM accounting_closes WHERE entity=NEW.entity AND book=NEW.book
           AND period>=date_trunc('month',d)::date) THEN RAISE EXCEPTION 'closed period %',d; END IF;
 RETURN NEW;
END $$;
CREATE OR REPLACE TRIGGER check_journal BEFORE INSERT ON journal_entries FOR EACH ROW EXECUTE FUNCTION osl_check_journal();
CREATE OR REPLACE TRIGGER open_period BEFORE INSERT ON accounting_events FOR EACH ROW EXECUTE FUNCTION osl_open_period();
CREATE OR REPLACE TRIGGER open_period BEFORE INSERT ON journal_entries FOR EACH ROW EXECUTE FUNCTION osl_open_period();
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON journal_entries FOR EACH ROW EXECUTE FUNCTION osl_immutable();
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON accounting_events FOR EACH ROW EXECUTE FUNCTION osl_immutable();
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON accounting_policies FOR EACH ROW EXECUTE FUNCTION osl_immutable();
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON accounting_closes FOR EACH ROW EXECUTE FUNCTION osl_immutable();

-- Read models are derived from the same immutable journals used for replay.
CREATE OR REPLACE VIEW osl_lines AS
SELECT j.entity,j.book,j.subject,j.purpose,j.source,j.event_id,j.rule_id,
       e.accounting_date,e.version,j.ordinal,l.line_no,
       l.p->>'account' AS account,l.p->>'side' AS side,(l.p->>'yen')::bigint AS yen,
       l.p->>'item' AS item,l.p->>'party' AS party,l.p->'allocations' AS allocations
FROM journal_entries j JOIN accounting_events e USING(entity,book,source,event_id)
CROSS JOIN LATERAL jsonb_array_elements(j.postings) WITH ORDINALITY AS l(p,line_no);

CREATE OR REPLACE VIEW osl_allocations AS
SELECT l.entity,l.book,l.account,l.party,l.accounting_date,l.source,l.event_id,
       a->>'subject' AS subject,a->>'purpose' AS purpose,(a->>'yen')::bigint AS yen
FROM osl_lines l CROSS JOIN LATERAL jsonb_array_elements(l.allocations) a
WHERE l.item='settle';

-- The book row is locked by Post before insertion. The trigger also takes
-- that lock for writers using SQL directly. Never mutate the original item.
CREATE OR REPLACE FUNCTION osl_check_items() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
 line jsonb;
 part jsonb;
 d date;
 available numeric;
 remaining numeric;
BEGIN
 PERFORM 1 FROM accounting_books WHERE entity=NEW.entity AND book=NEW.book FOR UPDATE;
 SELECT accounting_date INTO STRICT d FROM accounting_events
 WHERE entity=NEW.entity AND book=NEW.book AND source=NEW.source AND event_id=NEW.event_id;
 IF EXISTS (SELECT FROM jsonb_array_elements(NEW.postings) p WHERE p ? 'item'
            GROUP BY p->>'account' HAVING count(*)>1) THEN
   RAISE EXCEPTION 'duplicate tracked account';
 END IF;
 FOR line IN SELECT * FROM jsonb_array_elements(NEW.postings) LOOP
  IF NOT (line ? 'item') THEN CONTINUE; END IF;
  IF (length(line->>'party')>0 AND line->>'item' IN ('open','settle')) IS NOT TRUE THEN
   RAISE EXCEPTION 'invalid tracked line';
  END IF;
  IF line->>'item'='open' THEN CONTINUE; END IF;
  remaining := (line->>'yen')::bigint;
  IF EXISTS (SELECT FROM jsonb_array_elements(line->'allocations') a
             GROUP BY a->>'subject',a->>'purpose' HAVING count(*)>1) THEN
   RAISE EXCEPTION 'duplicate allocation';
  END IF;
  FOR part IN SELECT * FROM jsonb_array_elements(line->'allocations') LOOP
   SELECT o.yen - COALESCE((SELECT sum(a.yen) FROM osl_allocations a
      WHERE (a.entity,a.book,a.subject,a.purpose,a.account)=
            (o.entity,o.book,o.subject,o.purpose,o.account)),0)
   INTO available FROM osl_lines o
   WHERE o.entity=NEW.entity AND o.book=NEW.book AND o.item='open'
    AND o.subject=part->>'subject' AND o.purpose=part->>'purpose'
    AND o.account=line->>'account' AND o.party=line->>'party'
    AND o.side<>line->>'side' AND o.accounting_date<=d;
   IF ((part->>'yen')::bigint BETWEEN 1 AND available) IS NOT TRUE THEN
    RAISE EXCEPTION 'unmatched or excessive allocation for %/%',part->>'subject',part->>'purpose';
   END IF;
   remaining := remaining - (part->>'yen')::bigint;
  END LOOP;
  IF remaining<>0 THEN RAISE EXCEPTION 'allocation sum mismatch'; END IF;
 END LOOP;
 RETURN NEW;
END $$;
CREATE OR REPLACE TRIGGER validate_items BEFORE INSERT ON journal_entries FOR EACH ROW EXECUTE FUNCTION osl_check_items();

CREATE TABLE IF NOT EXISTS accounting_snapshots (
 entity text NOT NULL, book text NOT NULL, period date NOT NULL,
 report jsonb NOT NULL,
 journal_csv bytea NOT NULL,
 PRIMARY KEY(entity,book,period),
 FOREIGN KEY(entity,book,period) REFERENCES accounting_closes
);
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON accounting_snapshots
FOR EACH ROW EXECUTE FUNCTION osl_immutable();

CREATE TABLE IF NOT EXISTS close_reviews (
 run_id text PRIMARY KEY, entity text NOT NULL, book text NOT NULL, period date NOT NULL,
 summary jsonb NOT NULL, requested_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(entity,book) REFERENCES accounting_books
);
CREATE TABLE IF NOT EXISTS close_decisions (
 run_id text PRIMARY KEY REFERENCES close_reviews, reviewer text NOT NULL CHECK(btrim(reviewer)<>''),
 outcome text NOT NULL CHECK(outcome IN ('CLOSED','REJECTED','STALE')),
 decided_at timestamptz NOT NULL DEFAULT now()
);
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON close_reviews FOR EACH ROW EXECUTE FUNCTION osl_immutable();
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON close_decisions FOR EACH ROW EXECUTE FUNCTION osl_immutable();

CREATE TABLE IF NOT EXISTS counterparties (
 entity text NOT NULL, id text NOT NULL, name text NOT NULL CHECK(btrim(name)<>''),
 PRIMARY KEY(entity,id)
);
CREATE TABLE IF NOT EXISTS counterparty_roles (
 entity text NOT NULL, party text NOT NULL, role text NOT NULL,
 PRIMARY KEY(entity,party,role), FOREIGN KEY(entity,party) REFERENCES counterparties
);
CREATE TABLE IF NOT EXISTS counterparty_refs (
 entity text NOT NULL, party text NOT NULL, role text NOT NULL,
 system_id text NOT NULL, external_id text NOT NULL,
 PRIMARY KEY(entity,party,role,system_id), UNIQUE(entity,system_id,role,external_id),
 FOREIGN KEY(entity,party,role) REFERENCES counterparty_roles
);
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON counterparties FOR EACH ROW EXECUTE FUNCTION osl_immutable();
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON counterparty_roles FOR EACH ROW EXECUTE FUNCTION osl_immutable();
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON counterparty_refs FOR EACH ROW EXECUTE FUNCTION osl_immutable();

-- Resolve requirements from the event's pinned policy, including direct SQL inserts.
CREATE OR REPLACE FUNCTION osl_check_counterparty() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE chart jsonb; line jsonb; acct jsonb; required_role text;
BEGIN
 SELECT p.definition->'Accounts' INTO STRICT chart FROM accounting_events e
 JOIN accounting_policies p USING(entity,book,version)
 WHERE e.entity=NEW.entity AND e.book=NEW.book AND e.source=NEW.source AND e.event_id=NEW.event_id;
 FOR line IN SELECT * FROM jsonb_array_elements(NEW.postings) LOOP
  SELECT a INTO STRICT acct FROM jsonb_array_elements(chart) a WHERE a->>'Code'=line->>'account';
  IF (acct->>'openItemManagement')::boolean AND coalesce(line->>'item','') NOT IN ('open','settle') THEN
   RAISE EXCEPTION 'account % requires open item management',line->>'account';
  END IF;
  IF (acct#>>'{counterparty,required}')::boolean THEN
   required_role:=acct#>>'{counterparty,role}';
   IF NOT EXISTS(SELECT FROM counterparty_roles r WHERE r.entity=NEW.entity AND r.party=line->>'party'
      AND (required_role IS NULL OR r.role=required_role)) THEN
    RAISE EXCEPTION 'unknown counterparty or missing role for account %',line->>'account';
   END IF;
  END IF;
 END LOOP;
 RETURN NEW;
END $$;
CREATE OR REPLACE TRIGGER validate_counterparty BEFORE INSERT ON journal_entries FOR EACH ROW EXECUTE FUNCTION osl_check_counterparty();
