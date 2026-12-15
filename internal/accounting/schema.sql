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

CREATE OR REPLACE FUNCTION osl_open_period() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE d date;
BEGIN
 PERFORM 1 FROM accounting_books WHERE entity=NEW.entity AND book=NEW.book FOR UPDATE;
 IF TG_TABLE_NAME='accounting_events' THEN
  d := NEW.accounting_date;
 ELSE
  SELECT accounting_date INTO STRICT d FROM accounting_events
   WHERE entity=NEW.entity AND book=NEW.book AND source=NEW.source AND event_id=NEW.event_id;
 END IF;
 IF EXISTS(SELECT 1 FROM accounting_closes WHERE entity=NEW.entity AND book=NEW.book
           AND period=date_trunc('month',d)::date) THEN RAISE EXCEPTION 'closed period %',d; END IF;
 RETURN NEW;
END $$;
CREATE OR REPLACE TRIGGER check_journal BEFORE INSERT ON journal_entries FOR EACH ROW EXECUTE FUNCTION osl_check_journal();
CREATE OR REPLACE TRIGGER open_period BEFORE INSERT ON accounting_events FOR EACH ROW EXECUTE FUNCTION osl_open_period();
CREATE OR REPLACE TRIGGER open_period BEFORE INSERT ON journal_entries FOR EACH ROW EXECUTE FUNCTION osl_open_period();
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON journal_entries FOR EACH ROW EXECUTE FUNCTION osl_immutable();
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON accounting_events FOR EACH ROW EXECUTE FUNCTION osl_immutable();
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON accounting_policies FOR EACH ROW EXECUTE FUNCTION osl_immutable();
CREATE OR REPLACE TRIGGER immutable BEFORE UPDATE OR DELETE ON accounting_closes FOR EACH ROW EXECUTE FUNCTION osl_immutable();
