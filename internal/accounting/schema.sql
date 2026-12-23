-- OpenSubledger accounting core. There are no migrations before the first
-- release: recreate development databases on changes.
--
-- Init runs this as osl_owner. osl_app records accounting decisions with
-- INSERT only; closes, snapshots, reviews and approvals are written only by
-- osl_prepare_close, osl_decide_close (osl_approver) and osl_confirm_close.
-- Every function runs with the search path of this schema, so a session
-- cannot shadow tables the checks read.

CREATE FUNCTION osl_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION '% is append-only', TG_TABLE_NAME; END $$;

-- Serializes intake, policy registration, allocation and closing within
-- one legal entity, also for writers that bypass the application and use
-- SQL directly. Runs as the owner: osl_app cannot lock rows it cannot
-- update. The checks after the lock must see what earlier holders
-- committed, which only READ COMMITTED does: under REPEATABLE READ or
-- SERIALIZABLE the transaction keeps the snapshot it took before waiting.
CREATE FUNCTION osl_lock_entity(ent text) RETURNS void LANGUAGE plpgsql SECURITY DEFINER AS $$
BEGIN
 IF current_setting('transaction_isolation')<>'read committed' THEN
  RAISE EXCEPTION 'accounting writes need READ COMMITTED, not %', current_setting('transaction_isolation')
   USING ERRCODE='25000';
 END IF;
 PERFORM 1 FROM accounting_entities WHERE entity=ent FOR UPDATE;
 IF NOT FOUND THEN RAISE EXCEPTION 'unknown entity %', ent; END IF;
END $$;

CREATE TABLE currencies (
 code text PRIMARY KEY CHECK (code ~ '^[A-Z]{3}$'),
 exponent integer NOT NULL CHECK (exponent BETWEEN 0 AND 4)
);
INSERT INTO currencies VALUES ('JPY',0);

CREATE FUNCTION osl_amount(minor numeric, cur text) RETURNS text LANGUAGE sql STABLE AS $$
 SELECT round(minor / 10::numeric ^ exponent, exponent)::text FROM currencies WHERE code=cur
$$;

-- What events of each type contain, shared by all entities. A change adds a
-- revision; that it only widens the type is checked in Go.
CREATE TABLE event_types (
 type text NOT NULL, revision integer NOT NULL CHECK (revision>0), definition jsonb NOT NULL,
 applied_at timestamptz NOT NULL DEFAULT now(), applied_by text NOT NULL DEFAULT session_user,
 PRIMARY KEY (type,revision), CHECK (definition->>'type'=type)
);
CREATE FUNCTION osl_check_event_type() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.revision IS DISTINCT FROM (SELECT coalesce(max(revision),0)+1 FROM event_types WHERE type=NEW.type) THEN
  RAISE EXCEPTION 'event type revisions must be appended in order' USING ERRCODE='unique_violation';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER check_event_type BEFORE INSERT ON event_types FOR EACH ROW EXECUTE FUNCTION osl_check_event_type();
CREATE TABLE accounting_entities (entity text PRIMARY KEY);
CREATE TABLE accounting_books (
 entity text NOT NULL REFERENCES accounting_entities, book text NOT NULL,
 timezone text NOT NULL, currency text NOT NULL REFERENCES currencies,
 first_period date CHECK (extract(day FROM first_period)=1),
 PRIMARY KEY (entity,book)
);
CREATE TABLE accounting_policies (
 entity text NOT NULL, book text NOT NULL, version bigint NOT NULL CHECK (version>0),
 effective_from date NOT NULL, definition jsonb NOT NULL, digest text NOT NULL,
 -- Overlaps of new purposes with used ones that the person applying the
 -- version acknowledged.
 acknowledged jsonb NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(acknowledged)='array'),
 applied_at timestamptz NOT NULL DEFAULT now(), applied_by text NOT NULL DEFAULT current_user,
 PRIMARY KEY (entity,book,version), UNIQUE (entity,book,effective_from),
 FOREIGN KEY (entity,book) REFERENCES accounting_books
);

-- Facts, shared by every book of the entity. normalized holds the bytes that
-- identify an event, by the version of the normalization rules (ADR 0011).
-- Payload, type, time, transaction and digest are derived here from those
-- bytes, never taken from the writer, so every check sees the stored fact.
CREATE TABLE accounting_events (
 entity text NOT NULL REFERENCES accounting_entities, source text NOT NULL, event_id text NOT NULL,
 event_type text NOT NULL, occurred_at timestamptz NOT NULL, transaction_id text,
 normalized bytea NOT NULL, normalization integer NOT NULL CHECK (normalization>0), payload jsonb NOT NULL,
 digest text NOT NULL GENERATED ALWAYS AS ('sha256:'||encode(sha256(normalized),'hex')) STORED,
 received_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 received_from text NOT NULL DEFAULT session_user CHECK (btrim(received_from)<>''),
 PRIMARY KEY (entity,source,event_id)
);
CREATE INDEX accounting_events_type_idx ON accounting_events(entity,event_type);
CREATE INDEX accounting_events_transaction_idx ON accounting_events(entity,transaction_id) WHERE transaction_id IS NOT NULL;
-- Conflicting resubmissions never replace facts or enter book processing.
-- digest identifies the content a dismissal applies to. All is derived like
-- that of a fact.
CREATE TABLE event_quarantine (
 entity text NOT NULL, source text NOT NULL, event_id text NOT NULL,
 digest text NOT NULL, occurred_at timestamptz NOT NULL,
 normalized bytea NOT NULL, normalization integer NOT NULL CHECK (normalization>0), payload jsonb NOT NULL,
 received_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 received_from text NOT NULL DEFAULT session_user CHECK (btrim(received_from)<>''),
 PRIMARY KEY(entity,source,event_id,digest),
 FOREIGN KEY(entity,source,event_id) REFERENCES accounting_events
);
CREATE TABLE quarantine_dismissals (
 entity text NOT NULL, source text NOT NULL, event_id text NOT NULL, digest text NOT NULL,
 reviewer text NOT NULL CHECK (btrim(reviewer)<>''), reason text NOT NULL CHECK (btrim(reason)<>''),
 decided_by text NOT NULL, decided_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(entity,source,event_id,digest),
 FOREIGN KEY(entity,source,event_id,digest) REFERENCES event_quarantine
);

-- The occurrence of a stored payload, which must describe the row's event.
-- Instants carry at most six fractional digits, what timestamptz holds
-- exactly: a rounded time could move an event across midnight.
CREATE FUNCTION osl_event_time(payload jsonb, ent text, src text, eid text) RETURNS timestamptz LANGUAGE plpgsql STABLE AS $$
BEGIN
 IF payload->>'entity' IS DISTINCT FROM ent OR payload->>'source' IS DISTINCT FROM src OR payload->>'eventId' IS DISTINCT FROM eid THEN
  RAISE EXCEPTION 'payload does not describe event %/%/%', ent, src, eid;
 END IF;
 IF NOT coalesce(payload->>'occurredAt' ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{3}([0-9]{3})?)?Z$',false) THEN
  RAISE EXCEPTION 'occurredAt of %/%/% is not a normalized instant with at most microseconds', ent, src, eid;
 END IF;
 RETURN (payload->>'occurredAt')::timestamptz;
END $$;

-- The references and settlements of a payload in the core's terms: kind is
-- event, document or external, and item is what osl_allocation_keys holds.
CREATE FUNCTION osl_references(payload jsonb) RETURNS TABLE(relation text,kind text,source text,id text) LANGUAGE sql IMMUTABLE AS $$
 SELECT lower(replace(r->>'relation','RELATION_','')),
  CASE WHEN r ? 'event' THEN 'event' WHEN r ? 'document' THEN 'document' ELSE 'external' END,
  r#>>'{event,source}',coalesce(r#>>'{event,eventId}',r#>>'{document,recordId}',r#>>'{external,recordId}')
 FROM jsonb_array_elements(payload->'references') r
$$;
CREATE FUNCTION osl_settlements(payload jsonb) RETURNS TABLE(n bigint,item text,amount numeric) LANGUAGE sql IMMUTABLE AS $$
 SELECT n,coalesce(s->>'itemKey','adjustment/'||(s#>>'{adjustment,source}')||'/'||(s#>>'{adjustment,eventId}')),(s->>'amount')::numeric
 FROM jsonb_array_elements(payload->'settlements') WITH ORDINALITY x(s,n)
$$;

CREATE FUNCTION osl_derive_event() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 NEW.payload := convert_from(NEW.normalized,'UTF8')::jsonb;
 NEW.occurred_at := osl_event_time(NEW.payload,NEW.entity,NEW.source,NEW.event_id);
 NEW.event_type := NEW.payload->>'type';
 NEW.transaction_id := NEW.payload->>'transactionId';
 RETURN NEW;
END $$;
CREATE TRIGGER derive_event BEFORE INSERT ON accounting_events FOR EACH ROW EXECUTE FUNCTION osl_derive_event();
-- The digest is computed before ON CONFLICT compares keys, so the same
-- content is quarantined once.
CREATE FUNCTION osl_derive_quarantine() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM osl_lock_entity(NEW.entity);
 NEW.payload := convert_from(NEW.normalized,'UTF8')::jsonb;
 NEW.occurred_at := osl_event_time(NEW.payload,NEW.entity,NEW.source,NEW.event_id);
 NEW.digest := 'sha256:'||encode(sha256(NEW.normalized),'hex');
 RETURN NEW;
END $$;
CREATE TRIGGER derive_quarantine BEFORE INSERT ON event_quarantine
 FOR EACH ROW EXECUTE FUNCTION osl_derive_quarantine();

CREATE FUNCTION osl_dismiss_conflict(ent text,src text,eid text,reviewed text,who text,why text)
 RETURNS text LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE prior quarantine_dismissals;
BEGIN
 PERFORM osl_lock_entity(ent);
 PERFORM FROM event_quarantine q WHERE (q.entity,q.source,q.event_id,q.digest)=(ent,src,eid,reviewed);
 IF NOT FOUND THEN RAISE EXCEPTION 'unknown conflict' USING ERRCODE='P0002'; END IF;
 SELECT * INTO prior FROM quarantine_dismissals d WHERE (d.entity,d.source,d.event_id,d.digest)=(ent,src,eid,reviewed);
 IF FOUND THEN
  IF (prior.reviewer,prior.reason,prior.decided_by) IS DISTINCT FROM (who,why,session_user::text) THEN
   RAISE EXCEPTION 'conflict already dismissed' USING ERRCODE='OSL06';
  END IF;
 ELSE
  INSERT INTO quarantine_dismissals(entity,source,event_id,digest,reviewer,reason,decided_by)
   VALUES(ent,src,eid,reviewed,who,why,session_user);
 END IF;
 RETURN 'DISMISSED';
END $$;

CREATE TABLE event_references (
 entity text NOT NULL, source text NOT NULL, event_id text NOT NULL, ordinal integer NOT NULL,
 relation text NOT NULL, ref_type text NOT NULL, ref_source text, ref_id text NOT NULL, ref_digest text,
 PRIMARY KEY (entity,source,event_id,ordinal),
 FOREIGN KEY (entity,source,event_id) REFERENCES accounting_events
);
CREATE INDEX event_references_target_idx ON event_references(entity,ref_type,ref_source,ref_id);

-- Processing attempts per book, separate from the accounting decision and
-- appended, never rewritten. HELD needs a person and FAILED a fix and an
-- explicit retry; neither produces a decision. A dated approval also allows a new
-- attempt after a closed-period hold. policy_version is the version tried. A retry's
-- operation ID and requested version are its input, kept for idempotency.
CREATE TABLE event_processing (
 entity text NOT NULL, source text NOT NULL, event_id text NOT NULL, book text NOT NULL,
 attempt integer NOT NULL CHECK (attempt>=1),
 status text NOT NULL CHECK (status IN ('COMPLETED','HELD','FAILED','WAITING_DEPENDENCY')),
 hold jsonb CHECK ((status IN ('HELD','WAITING_DEPENDENCY')) = (hold IS NOT NULL)),
 failure jsonb CHECK ((status='FAILED') = (failure IS NOT NULL)),
 accounting_date date NOT NULL, policy_version bigint NOT NULL,
 operation_id text CHECK ((attempt=1) = (operation_id IS NULL)),
 -- The version the retry named, if any: part of the operation's input.
 requested_version bigint CHECK (requested_version IS NULL OR requested_version>0 AND operation_id IS NOT NULL),
 processed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY (entity,source,event_id,book,attempt),
 UNIQUE (entity,operation_id),
 FOREIGN KEY (entity,source,event_id) REFERENCES accounting_events,
 FOREIGN KEY (entity,book,policy_version) REFERENCES accounting_policies
);
CREATE INDEX event_processing_date_idx ON event_processing(entity,book,accounting_date);
-- The current state is the latest attempt.
CREATE VIEW osl_processing AS
 SELECT DISTINCT ON (entity,source,event_id,book) * FROM event_processing
 ORDER BY entity,source,event_id,book,attempt DESC;

CREATE FUNCTION osl_policy_date(fact jsonb,occurred timestamptz,zone_name text,basis text)
RETURNS date LANGUAGE sql STABLE AS $$
 SELECT CASE WHEN basis='source_period_end' AND fact->'period' IS NOT NULL
  THEN (((fact#>>'{period,end}')::timestamptz-interval '1 microsecond') AT TIME ZONE zone_name)::date
  ELSE (occurred AT TIME ZONE zone_name)::date END
$$;

-- A conflict blocks the closes from the earliest month it may touch in the
-- book: the earlier occurrence in the book's timezone, or an earlier
-- accounting date the book recorded for the original, so a changed timestamp
-- cannot move a conflict out of a month about to close.
CREATE FUNCTION osl_quarantine_scope(ent text,bk text,period date)
 RETURNS TABLE(entity text,source text,event_id text,digest text) LANGUAGE sql STABLE AS $$
 SELECT q.entity,q.source,q.event_id,q.digest
 FROM event_quarantine q JOIN accounting_events e USING(entity,source,event_id)
 JOIN accounting_books b ON b.entity=q.entity AND b.book=bk
 LEFT JOIN LATERAL (SELECT definition->>'dateBasis' AS basis FROM accounting_policies
   WHERE (entity,book)=(b.entity,b.book) ORDER BY version DESC LIMIT 1) policy ON true
 WHERE q.entity=ent AND least(osl_policy_date(e.payload,e.occurred_at,b.timezone,policy.basis),
  osl_policy_date(q.payload,q.occurred_at,b.timezone,policy.basis),
  (SELECT min(p.accounting_date) FROM event_processing p WHERE (p.entity,p.source,p.event_id,p.book)=(q.entity,q.source,q.event_id,bk)))
  <(period+interval '1 month')::date
$$;

CREATE FUNCTION osl_policy_in_force(ent text, bk text, d date) RETURNS bigint LANGUAGE sql STABLE AS $$
 SELECT version FROM accounting_policies WHERE entity=ent AND book=bk AND effective_from<=d
 ORDER BY effective_from DESC LIMIT 1
$$;

CREATE TABLE accounting_closes (
 entity text NOT NULL, book text NOT NULL, period date NOT NULL CHECK (extract(day FROM period)=1),
 closed_at timestamptz NOT NULL DEFAULT now(), closed_by text NOT NULL,
 PRIMARY KEY (entity,book,period), FOREIGN KEY (entity,book) REFERENCES accounting_books
);

CREATE TABLE accounting_decisions (
 entity text NOT NULL, book text NOT NULL, source text NOT NULL, event_id text NOT NULL,
 policy_version bigint NOT NULL, evaluator text NOT NULL CHECK (btrim(evaluator)<>''),
 outcome text NOT NULL CHECK (outcome IN ('RECOGNIZE','NO_POSTING_REQUIRED')),
 rule_id text, reason text, attempt integer NOT NULL,
 accounting_date date NOT NULL,
 plan jsonb NOT NULL CHECK (jsonb_typeof(plan)='array'),
 created_xact xid8 NOT NULL,
 decided_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 CHECK ((outcome='NO_POSTING_REQUIRED') = (rule_id IS NOT NULL AND btrim(reason)<>'')),
 CHECK (outcome='NO_POSTING_REQUIRED' OR (rule_id IS NULL AND reason IS NULL)),
 PRIMARY KEY (entity,book,source,event_id),
 FOREIGN KEY (entity,source,event_id,book,attempt) REFERENCES event_processing,
 FOREIGN KEY (entity,book,policy_version) REFERENCES accounting_policies
);
CREATE INDEX accounting_decisions_period_idx ON accounting_decisions(entity,book,accounting_date);

CREATE TABLE accounting_recognitions (
 kind text NOT NULL DEFAULT 'initial' CHECK (kind IN ('initial','adjustment','reversal','re_recognition')),
 series_id bigint NOT NULL REFERENCES accounting_recognitions(id),
 effect bigint NOT NULL CHECK (effect<>0),
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 entity text NOT NULL, book text NOT NULL, source text NOT NULL, event_id text NOT NULL,
 ordinal integer NOT NULL CHECK (ordinal>=0), purpose text NOT NULL, rule_id text NOT NULL,
 coverage_mode text NOT NULL CHECK (coverage_mode IN ('item','scope')), namespace text NOT NULL,
 coverage_count bigint, coverage_total bigint,
 CHECK (CASE WHEN kind='initial' AND coverage_mode='scope'
    THEN coverage_count IS NOT NULL AND coverage_count>=1 AND coverage_total IS NOT NULL AND coverage_total>=0
    ELSE coverage_count IS NULL AND coverage_total IS NULL END),
 currency text NOT NULL REFERENCES currencies, amount bigint NOT NULL CHECK (amount>0),
 CHECK (effect=amount OR effect= -amount),
 -- The evaluator matches at most one rule per purpose, so an event has one
 -- recognition per purpose and book, and a series one origin.
 UNIQUE (entity,book,source,event_id,purpose),
 UNIQUE (entity,book,source,event_id,ordinal), UNIQUE (id,entity,book,purpose), UNIQUE (id,entity,book,currency),
 FOREIGN KEY (entity,book,source,event_id) REFERENCES accounting_decisions
);
CREATE INDEX series_history ON accounting_recognitions(series_id,id);
-- The Registry. One row per purpose and key per book: the final guard
-- against recognizing the same object twice, whatever the arrival order.
CREATE TABLE recognition_coverage (
 entity text NOT NULL, book text NOT NULL, purpose text NOT NULL, key text NOT NULL,
 recognition_id bigint NOT NULL,
 PRIMARY KEY (entity,book,purpose,key),
 FOREIGN KEY (recognition_id,entity,book,purpose) REFERENCES accounting_recognitions(id,entity,book,purpose)
);

CREATE INDEX coverage_by_recognition ON recognition_coverage(recognition_id);
CREATE TABLE journal_entries (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 recognition_id bigint NOT NULL UNIQUE,
 entity text NOT NULL, book text NOT NULL, currency text NOT NULL, accounting_date date NOT NULL,
 UNIQUE (id,entity,book),
 FOREIGN KEY (recognition_id,entity,book,currency) REFERENCES accounting_recognitions(id,entity,book,currency)
);
CREATE TABLE journal_lines (
 entry_id bigint NOT NULL, line_no integer NOT NULL CHECK (line_no>=0),
 entity text NOT NULL, book text NOT NULL,
 account text NOT NULL, side text NOT NULL CHECK (side IN ('debit','credit')),
 amount bigint NOT NULL CHECK (amount>0), field text NOT NULL,
 party text, item text CHECK (item IN ('open','settle')),
 dimensions jsonb CHECK (jsonb_typeof(dimensions)='object' AND dimensions<>'{}'),
 CHECK (item IS NULL OR party IS NOT NULL),
 PRIMARY KEY (entry_id,line_no),
 FOREIGN KEY (entry_id,entity,book) REFERENCES journal_entries(id,entity,book)
);
CREATE INDEX journal_lines_open_idx ON journal_lines(entity,book,account,party) WHERE item='open';
CREATE TABLE allocations (
 entry_id bigint NOT NULL, line_no integer NOT NULL, ordinal integer NOT NULL,
 item text NOT NULL,
 target_entry_id bigint NOT NULL, target_line_no integer NOT NULL,
 amount bigint NOT NULL CHECK (amount>0),
 PRIMARY KEY (entry_id,line_no,ordinal), UNIQUE (entry_id,line_no,item),
 FOREIGN KEY (entry_id,line_no) REFERENCES journal_lines,
 FOREIGN KEY (target_entry_id,target_line_no) REFERENCES journal_lines
);
CREATE INDEX allocations_target_idx ON allocations(target_entry_id,target_line_no);

CREATE TABLE accounting_snapshots (
 entity text NOT NULL, book text NOT NULL, period date NOT NULL,
 report jsonb NOT NULL, journal_csv bytea NOT NULL, csv_format integer NOT NULL,
 PRIMARY KEY (entity,book,period),
 FOREIGN KEY (entity,book,period) REFERENCES accounting_closes
);
-- A close run: the review and digest computed at preparation, the decision
-- of an approver, and the result recorded once at confirmation.
CREATE TABLE close_reviews (
 run_id text PRIMARY KEY, entity text NOT NULL, book text NOT NULL, period date NOT NULL,
 summary jsonb NOT NULL, digest text NOT NULL,
 requested_at timestamptz NOT NULL DEFAULT clock_timestamp(), requested_by text NOT NULL,
 expires_at timestamptz NOT NULL,
 FOREIGN KEY (entity,book) REFERENCES accounting_books
);
CREATE INDEX close_review_deadline ON close_reviews(expires_at);
CREATE TABLE close_approvals (
 run_id text PRIMARY KEY REFERENCES close_reviews, digest text NOT NULL, approve boolean NOT NULL,
 reviewer text NOT NULL CHECK (btrim(reviewer)<>''), decided_by text NOT NULL,
 decided_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE TABLE close_results (
 run_id text PRIMARY KEY REFERENCES close_reviews,
 outcome text NOT NULL CHECK (outcome IN ('CLOSED','REJECTED','STALE','EXPIRED')),
 digest text, recorded_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE counterparties (
 entity text NOT NULL REFERENCES accounting_entities, id text NOT NULL, name text NOT NULL CHECK (btrim(name)<>''),
 PRIMARY KEY (entity,id)
);
CREATE TABLE counterparty_roles (
 entity text NOT NULL, party text NOT NULL, role text NOT NULL,
 PRIMARY KEY (entity,party,role), FOREIGN KEY (entity,party) REFERENCES counterparties
);
CREATE TABLE counterparty_refs (
 entity text NOT NULL, party text NOT NULL, role text NOT NULL,
 system_id text NOT NULL, external_id text NOT NULL,
 PRIMARY KEY (entity,party,role,system_id), UNIQUE (entity,system_id,role,external_id),
 FOREIGN KEY (entity,party,role) REFERENCES counterparty_roles
);

CREATE TABLE reinstatement_requests (
 entity text, book text NOT NULL, operation_id text, normalized bytea NOT NULL, payload jsonb NOT NULL,
 decision jsonb NOT NULL, policy_version bigint NOT NULL, accounting_date date NOT NULL,
 reversal_id bigint NOT NULL REFERENCES accounting_recognitions(id), digest text NOT NULL,
 requested_by text NOT NULL, requested_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(entity,operation_id), FOREIGN KEY(entity,book,policy_version) REFERENCES accounting_policies
);
CREATE INDEX reinstatement_period ON reinstatement_requests(entity,book,accounting_date);
CREATE TABLE reinstatement_reviews (
 entity text, operation_id text, approve boolean NOT NULL, reviewer text NOT NULL CHECK(btrim(reviewer)<>''),
 decided_by text NOT NULL, decided_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(entity,operation_id), FOREIGN KEY(entity,operation_id) REFERENCES reinstatement_requests
);
-- An approval found wrong before posting is withdrawn, never changed.
CREATE TABLE reinstatement_withdrawals (
 entity text, operation_id text, reviewer text NOT NULL CHECK(btrim(reviewer)<>''), reason text NOT NULL CHECK(btrim(reason)<>''),
 decided_by text NOT NULL, decided_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(entity,operation_id), FOREIGN KEY(entity,operation_id) REFERENCES reinstatement_reviews
);

-- An approval is bound to one attempt and one book. A later policy
-- cannot silently change the version approved for the new posting date.
CREATE TABLE event_resolutions (
 revision bigint GENERATED ALWAYS AS IDENTITY,
 entity text, book text, source text, event_id text, attempt integer,
 operation_id text NOT NULL, posting_date date, version bigint,
 reviewer text NOT NULL CHECK(btrim(reviewer)<>''), reason text NOT NULL CHECK(btrim(reason)<>''),
 approved_by text NOT NULL, approved_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(entity,operation_id),
 FOREIGN KEY(entity,source,event_id,book,attempt) REFERENCES event_processing,
 FOREIGN KEY(entity,book,version) REFERENCES accounting_policies,
 CHECK ((posting_date IS NULL)=(version IS NULL))
);
CREATE INDEX resolution_history ON event_resolutions(entity,book,source,event_id,attempt,revision DESC);
CREATE VIEW osl_latest_resolution AS
 SELECT DISTINCT ON (entity,book,source,event_id,attempt) * FROM event_resolutions
 ORDER BY entity,book,source,event_id,attempt,revision DESC;
CREATE UNIQUE INDEX one_dismissal ON event_resolutions(entity,book,source,event_id,attempt) WHERE posting_date IS NULL;

-- Immutable input manifest. Progress is derived solely from book attempts.
CREATE TABLE backfill_requests (
 entity text NOT NULL, book text NOT NULL, operation_id text NOT NULL,
 date_from date NOT NULL, date_through date NOT NULL CHECK(date_through>=date_from),
 event_type text NOT NULL, policy_version bigint NOT NULL,
 requested_at timestamptz NOT NULL DEFAULT clock_timestamp(), requested_by text NOT NULL DEFAULT session_user,
 PRIMARY KEY(entity,operation_id), UNIQUE(entity,book,operation_id),
 FOREIGN KEY(entity,book,policy_version) REFERENCES accounting_policies
);
CREATE TABLE backfill_targets (
 entity text NOT NULL, book text NOT NULL, operation_id text NOT NULL,
 source text NOT NULL, event_id text NOT NULL, accounting_date date NOT NULL,
 PRIMARY KEY(entity,book,source,event_id),
 FOREIGN KEY(entity,book,operation_id) REFERENCES backfill_requests(entity,book,operation_id),
 FOREIGN KEY(entity,source,event_id) REFERENCES accounting_events
);
CREATE INDEX backfill_by_request ON backfill_targets(entity,operation_id);
CREATE INDEX backfill_by_date ON backfill_targets(accounting_date,entity,book,source,event_id);
CREATE VIEW osl_pending_backfill AS
 SELECT t.*,q.policy_version FROM backfill_targets t JOIN backfill_requests q USING(entity,book,operation_id)
 WHERE NOT EXISTS (SELECT FROM event_processing p WHERE (p.entity,p.book,p.source,p.event_id)=
 (t.entity,t.book,t.source,t.event_id));

CREATE FUNCTION osl_capture_backfill() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE basis text; zone_name text;
BEGIN
 PERFORM osl_lock_entity(NEW.entity);
 IF EXISTS(SELECT FROM event_resolutions WHERE entity=NEW.entity AND operation_id=NEW.operation_id)
 OR EXISTS(SELECT FROM reinstatement_requests WHERE entity=NEW.entity AND operation_id=NEW.operation_id)
 OR EXISTS(SELECT FROM event_processing WHERE entity=NEW.entity AND operation_id=NEW.operation_id) THEN
  RAISE EXCEPTION 'operation already used';
 END IF;
 SELECT p.definition->>'dateBasis',b.timezone INTO basis,zone_name
 FROM accounting_policies p JOIN accounting_books b USING(entity,book)
 WHERE (p.entity,p.book,p.version)=(NEW.entity,NEW.book,NEW.policy_version)
 AND EXISTS(SELECT FROM jsonb_array_elements(p.definition->'rules') r WHERE r->>'event'=NEW.event_type);
 IF NOT FOUND OR osl_policy_in_force(NEW.entity,NEW.book,NEW.date_from) IS NULL THEN
  RAISE EXCEPTION 'backfill requires a covered event type and a period within book policy history';
 END IF;
 INSERT INTO backfill_targets(entity,book,operation_id,source,event_id,accounting_date)
 SELECT NEW.entity,NEW.book,NEW.operation_id,e.source,e.event_id,d.accounting_date
 FROM accounting_events e CROSS JOIN LATERAL (
  SELECT osl_policy_date(e.payload,e.occurred_at,zone_name,basis) AS accounting_date) d
 WHERE e.entity=NEW.entity AND e.event_type=NEW.event_type AND e.source<>'osl.reinstatement'
 AND d.accounting_date BETWEEN NEW.date_from AND NEW.date_through
 AND NOT EXISTS(SELECT FROM event_processing p WHERE (p.entity,p.book,p.source,p.event_id)=
  (NEW.entity,NEW.book,e.source,e.event_id));
 RETURN NEW;
END $$;
CREATE TRIGGER capture_backfill AFTER INSERT ON backfill_requests FOR EACH ROW EXECUTE FUNCTION osl_capture_backfill();

-- A schedule describes an expected initial recognition, never a journal.
-- Its item key belongs to the registry only when the real event posts.
CREATE TABLE deferrals (
 entity text NOT NULL, book text NOT NULL, schedule_id text NOT NULL,
 due_date date NOT NULL CHECK(due_date BETWEEN DATE '0001-01-01' AND DATE '9999-12-31'),
 purpose text NOT NULL, item text NOT NULL, amount bigint NOT NULL CHECK(amount>0),
 CHECK(schedule_id ~ '^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$' AND item ~ '^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$'),
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(), created_by text NOT NULL DEFAULT session_user,
 PRIMARY KEY(entity,book,schedule_id), FOREIGN KEY(entity,book) REFERENCES accounting_books
);
CREATE INDEX deferrals_due ON deferrals(entity,book,due_date);
CREATE INDEX deferrals_item ON deferrals(entity,book,purpose,item);
CREATE TABLE deferral_dismissals (
 prior_status text NOT NULL CHECK(prior_status IN ('PENDING','MISMATCH')),
 recognition_id bigint REFERENCES accounting_recognitions,
 CHECK((prior_status='MISMATCH')=(recognition_id IS NOT NULL)),
 entity text NOT NULL, book text NOT NULL, schedule_id text NOT NULL,
 reviewer text NOT NULL CHECK(btrim(reviewer)<>''), reason text NOT NULL CHECK(btrim(reason)<>''),
 decided_by text NOT NULL DEFAULT session_user, decided_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(entity,book,schedule_id), FOREIGN KEY(entity,book,schedule_id) REFERENCES deferrals
);

CREATE VIEW osl_deferrals AS
 SELECT s.*,b.currency,x.reviewer,x.reason,x.decided_by,x.decided_at,x.prior_status,r.id AS recognition_id,
 r.source,r.event_id,r.amount AS actual_amount,j.accounting_date,
 CASE WHEN x.schedule_id IS NOT NULL THEN 'DISMISSED'
      WHEN j.id IS NULL THEN 'PENDING'
      WHEN j.accounting_date=s.due_date AND r.amount=s.amount
       AND NOT EXISTS (SELECT FROM recognition_coverage k WHERE k.recognition_id=r.id AND k.key<>s.item)
      THEN 'RECOGNIZED' ELSE 'MISMATCH' END AS status
 FROM deferrals s JOIN accounting_books b USING(entity,book)
 LEFT JOIN deferral_dismissals x USING(entity,book,schedule_id)
 LEFT JOIN recognition_coverage c ON x.schedule_id IS NULL AND
  (c.entity,c.book,c.purpose,c.key)=(s.entity,s.book,s.purpose,s.item)
 LEFT JOIN accounting_recognitions r ON r.id=coalesce(x.recognition_id,c.recognition_id) AND r.kind='initial'
 LEFT JOIN journal_entries j ON j.recognition_id=r.id;

CREATE FUNCTION osl_check_deferral() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM osl_lock_entity(NEW.entity);
 IF date_trunc('month',NEW.due_date)::date<=osl_closed_through(NEW.entity,NEW.book)
 OR NOT EXISTS (SELECT FROM accounting_policies p CROSS JOIN jsonb_array_elements(p.definition->'recognition') rp
  WHERE (p.entity,p.book,p.version)=(NEW.entity,NEW.book,osl_policy_in_force(NEW.entity,NEW.book,NEW.due_date))
  AND rp->>'purpose'=NEW.purpose AND rp->>'coverage'='item' AND rp->>'status' IS DISTINCT FROM 'retired') THEN
  RAISE EXCEPTION 'deferral requires an open period and active item purpose';
 END IF;
 IF EXISTS(SELECT FROM recognition_coverage WHERE (entity,book,purpose,key)=(NEW.entity,NEW.book,NEW.purpose,NEW.item))
 OR EXISTS(SELECT FROM osl_deferrals WHERE (entity,book,purpose,item)=(NEW.entity,NEW.book,NEW.purpose,NEW.item)
  AND status<>'DISMISSED') THEN RAISE EXCEPTION 'item already recognized or scheduled'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER check_deferral BEFORE INSERT ON deferrals FOR EACH ROW EXECUTE FUNCTION osl_check_deferral();

CREATE FUNCTION osl_dismiss_deferral(ent text,bk text,sid text,who text,why text)
 RETURNS text LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE prior osl_deferrals;
BEGIN
 PERFORM osl_lock_entity(ent);
 SELECT * INTO STRICT prior FROM osl_deferrals WHERE (entity,book,schedule_id)=(ent,bk,sid);
 IF prior.status='DISMISSED' THEN
  IF (prior.reviewer,prior.reason,prior.decided_by) IS DISTINCT FROM (who,why,session_user::text) THEN
   RAISE EXCEPTION 'deferral already dismissed' USING ERRCODE='OSL04';
  END IF;
 ELSIF prior.status='RECOGNIZED' THEN
  RAISE EXCEPTION 'deferral already recognized' USING ERRCODE='OSL04';
 ELSE
  INSERT INTO deferral_dismissals(entity,book,schedule_id,reviewer,reason,prior_status,recognition_id)
  VALUES(ent,bk,sid,who,why,prior.status,prior.recognition_id);
 END IF;
 RETURN 'DISMISSED';
END $$;

-- Every accounting record is append-only, including TRUNCATE.
DO $$
DECLARE t text;
BEGIN
 FOREACH t IN ARRAY ARRAY['deferrals','deferral_dismissals','backfill_requests','backfill_targets','event_resolutions','reinstatement_requests','reinstatement_reviews','reinstatement_withdrawals','currencies','event_types','accounting_entities','accounting_books','accounting_policies',
  'event_quarantine','quarantine_dismissals','accounting_events','event_references','event_processing','accounting_closes','accounting_decisions',
  'accounting_recognitions','recognition_coverage','journal_entries','journal_lines','allocations',
  'accounting_snapshots','close_reviews','close_approvals','close_results','counterparties','counterparty_roles','counterparty_refs'] LOOP
  EXECUTE format('CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION osl_immutable()', t);
  EXECUTE format('CREATE TRIGGER immutable_truncate BEFORE TRUNCATE ON %I FOR EACH STATEMENT EXECUTE FUNCTION osl_immutable()', t);
 END LOOP;
END $$;

-- Policy versions advance under the entity lock without changing decided or
-- closed history, and the stored definition is the version it claims to
-- be. Validity and possible double recognition are checked in Go.
CREATE FUNCTION osl_check_policy() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM osl_lock_entity(NEW.entity);
 IF NOT EXISTS (SELECT FROM accounting_books b WHERE (b.entity,b.book)=(NEW.entity,NEW.book)
     AND NEW.definition->>'firstPeriod' IS NOT DISTINCT FROM to_char(b.first_period,'YYYY-MM')
     AND (b.first_period IS NULL OR b.first_period>=date_trunc('month',NEW.effective_from)::date
          OR EXISTS(SELECT FROM accounting_policies p WHERE (p.entity,p.book)=(NEW.entity,NEW.book)))
     AND NEW.definition->>'timezone'=b.timezone AND NEW.definition->>'currency'=b.currency)
  OR NEW.definition->>'entity' IS DISTINCT FROM NEW.entity OR NEW.definition->>'book' IS DISTINCT FROM NEW.book
  OR NEW.definition->'version' IS DISTINCT FROM to_jsonb(NEW.version)
  OR NEW.definition->>'effectiveFrom' IS DISTINCT FROM to_char(NEW.effective_from,'YYYY-MM-DD') THEN
  RAISE EXCEPTION 'policy definition does not match version % of %/%', NEW.version, NEW.entity, NEW.book;
 END IF;
 IF EXISTS (SELECT FROM accounting_policies p
  CROSS JOIN jsonb_array_elements(p.definition->'recognition') a
  CROSS JOIN jsonb_array_elements(NEW.definition->'recognition') b
  WHERE (p.entity,p.book)=(NEW.entity,NEW.book) AND a->>'purpose'=b->>'purpose'
    AND a->'measure' IS DISTINCT FROM b->'measure') THEN
  RAISE EXCEPTION 'measurement cannot change';
 END IF;
 IF EXISTS (SELECT FROM accounting_policies p WHERE (p.entity,p.book)=(NEW.entity,NEW.book)
  AND coalesce(p.definition->>'dateBasis','occurrence')<>coalesce(NEW.definition->>'dateBasis','occurrence')) THEN
  RAISE EXCEPTION 'book date basis cannot change';
 END IF;
 IF EXISTS (SELECT FROM accounting_policies p WHERE (p.entity,p.book)=(NEW.entity,NEW.book)
     AND (p.version>=NEW.version OR p.effective_from>=NEW.effective_from))
  OR EXISTS (SELECT FROM accounting_decisions d WHERE (d.entity,d.book)=(NEW.entity,NEW.book) AND d.accounting_date>=NEW.effective_from)
  OR EXISTS (SELECT FROM accounting_closes c WHERE (c.entity,c.book)=(NEW.entity,NEW.book)
     AND c.period>=date_trunc('month',NEW.effective_from)::date) THEN
  RAISE EXCEPTION 'version and effective date must advance without changing decided or closed history';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER check_policy BEFORE INSERT ON accounting_policies FOR EACH ROW EXECUTE FUNCTION osl_check_policy();

-- The posting boundary includes months before the book opened. Only
-- accounting_closes records actual closes and their snapshots.
CREATE FUNCTION osl_closed_through(ent text, bk text) RETURNS date LANGUAGE sql STABLE AS $$
 SELECT coalesce((SELECT max(period) FROM accounting_closes WHERE entity=ent AND book=bk),
  (SELECT (first_period-interval '1 month')::date FROM accounting_books WHERE entity=ent AND book=bk))
$$;
CREATE FUNCTION osl_can_close(ent text, bk text, target date) RETURNS boolean LANGUAGE sql STABLE AS $$
 WITH history AS (
  SELECT min(period) first_month, max(period) last_month, count(*) n FROM accounting_closes
  WHERE entity=ent AND book=bk
 )
 SELECT NOT EXISTS (SELECT FROM accounting_decisions WHERE entity=ent AND book=bk
                    AND accounting_date<coalesce(first_month,target))
 AND (b.first_period IS NULL OR b.first_period=coalesce(first_month,target))
 AND (n=0 OR (target=last_month+interval '1 month'
      AND n=12*(extract(year FROM target)-extract(year FROM first_month))
             +extract(month FROM target)-extract(month FROM first_month)))
 FROM history CROSS JOIN accounting_books b WHERE b.entity=ent AND b.book=bk
$$;
CREATE FUNCTION osl_check_close() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM osl_lock_entity(NEW.entity);
 IF NOT osl_can_close(NEW.entity,NEW.book,NEW.period) THEN
  RAISE EXCEPTION 'non-contiguous close %', NEW.period;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER close_order BEFORE INSERT ON accounting_closes FOR EACH ROW EXECUTE FUNCTION osl_check_close();
CREATE FUNCTION osl_require_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS (SELECT FROM accounting_snapshots WHERE (entity,book,period)=(NEW.entity,NEW.book,NEW.period)) THEN
  RAISE EXCEPTION 'close % requires a snapshot in the same transaction', NEW.period;
 END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER snapshot AFTER INSERT ON accounting_closes DEFERRABLE INITIALLY DEFERRED
 FOR EACH ROW EXECUTE FUNCTION osl_require_snapshot();

-- Pin the exact reversal, not just a zero balance (a later reversal must
-- never reactivate an approval from an earlier cycle).
CREATE FUNCTION osl_request_reinstatement() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE proposal jsonb; last_kind text; last_date date;
BEGIN
 PERFORM osl_lock_entity(NEW.entity);
 NEW.payload := convert_from(NEW.normalized,'UTF8')::jsonb;
 IF EXISTS(SELECT FROM backfill_requests WHERE entity=NEW.entity AND operation_id=NEW.operation_id)
 OR EXISTS(SELECT FROM event_resolutions WHERE entity=NEW.entity AND operation_id=NEW.operation_id) OR EXISTS(SELECT FROM event_processing WHERE entity=NEW.entity AND operation_id=NEW.operation_id) THEN
  RAISE EXCEPTION 'operation already used';
 END IF;
 proposal:=NEW.decision#>'{recognitions,0}';
 IF NEW.payload->>'source' IS DISTINCT FROM 'osl.reinstatement'
 OR NEW.payload->>'entity' IS DISTINCT FROM NEW.entity OR NEW.payload->>'eventId' IS DISTINCT FROM NEW.operation_id
 OR jsonb_array_length(NEW.decision->'recognitions') IS DISTINCT FROM 1
 OR proposal->>'kind' IS DISTINCT FROM 're_recognition'
 OR nullif(btrim(NEW.payload#>>'{attributes,reason_code}'),'') IS NULL
 OR NOT EXISTS(SELECT FROM osl_references(NEW.payload) x
  WHERE x.relation='supports' AND x.kind IN ('document','external') AND btrim(x.id)<>'') THEN
  RAISE EXCEPTION 'invalid reinstatement request or missing evidence';
 END IF;
 NEW.policy_version:=(NEW.decision->>'policy_version')::bigint;
 SELECT osl_policy_date(NEW.payload,osl_event_time(NEW.payload,NEW.entity,'osl.reinstatement',NEW.operation_id),
   b.timezone,p.definition->>'dateBasis') INTO NEW.accounting_date
 FROM accounting_books b JOIN accounting_policies p USING(entity,book)
 WHERE b.entity=NEW.entity AND b.book=NEW.book AND p.version=NEW.policy_version;
 IF NEW.accounting_date IS DISTINCT FROM (NEW.decision->>'accounting_date')::date
 OR NEW.policy_version IS DISTINCT FROM osl_policy_in_force(NEW.entity,NEW.book,NEW.accounting_date)
 OR date_trunc('month',NEW.accounting_date)::date<=osl_closed_through(NEW.entity,NEW.book) THEN
  RAISE EXCEPTION 'invalid reinstatement date or policy';
 END IF;
 SELECT r.id,r.kind,d.accounting_date INTO NEW.reversal_id,last_kind,last_date
 FROM accounting_recognitions root JOIN accounting_recognitions r ON r.series_id=root.id
 JOIN accounting_decisions d ON (d.entity,d.book,d.source,d.event_id)=(r.entity,r.book,r.source,r.event_id)
 WHERE root.entity=NEW.entity AND root.book=NEW.book AND root.kind='initial'
 AND NOT EXISTS (SELECT FROM accounting_recognitions member JOIN journal_entries j ON j.recognition_id=member.id
  JOIN journal_lines l ON j.id=l.entry_id WHERE member.series_id=root.id AND l.item IS NOT NULL)
 AND root.purpose=proposal->>'purpose' AND root.source=proposal#>>'{origin,source}' AND root.event_id=proposal#>>'{origin,id}'
 ORDER BY r.id DESC LIMIT 1;
 IF last_kind IS DISTINCT FROM 'reversal' OR last_date>NEW.accounting_date THEN
  RAISE EXCEPTION 'reinstatement requires a prior full reversal';
 END IF;
 NEW.requested_by:=session_user;
 NEW.digest:=encode(sha256(convert_to(jsonb_build_array(NEW.entity,NEW.book,NEW.operation_id,
  NEW.payload,NEW.decision,NEW.reversal_id)::text,'UTF8')),'hex');
 RETURN NEW;
END $$;
CREATE TRIGGER request_reinstatement BEFORE INSERT ON reinstatement_requests
 FOR EACH ROW EXECUTE FUNCTION osl_request_reinstatement();

CREATE VIEW osl_reinstatements AS
 SELECT q.*,a.approve,a.reviewer,a.decided_by,a.decided_at,
 w.reviewer AS withdrawal_reviewer,w.reason AS withdrawal_reason,w.decided_by AS withdrawn_by,w.decided_at AS withdrawn_at,
 CASE WHEN NOT a.approve THEN 'REJECTED'
 WHEN EXISTS(SELECT FROM accounting_recognitions r WHERE r.entity=q.entity AND r.book=q.book
  AND r.source='osl.reinstatement' AND r.event_id=q.operation_id AND r.kind='re_recognition') THEN 'POSTED'
 WHEN w.operation_id IS NOT NULL THEN 'WITHDRAWN'
 WHEN q.policy_version IS DISTINCT FROM osl_policy_in_force(q.entity,q.book,q.accounting_date)
 OR EXISTS(SELECT FROM accounting_recognitions r WHERE r.series_id=rev.series_id AND r.id>rev.id) THEN 'STALE'
 WHEN a.approve THEN 'APPROVED' ELSE 'PENDING' END AS status
 FROM reinstatement_requests q JOIN accounting_recognitions rev ON rev.id=q.reversal_id
 LEFT JOIN reinstatement_reviews a ON (a.entity,a.operation_id)=(q.entity,q.operation_id)
 LEFT JOIN reinstatement_withdrawals w ON (w.entity,w.operation_id)=(q.entity,q.operation_id);

-- Even direct inserts must commit the reserved event with its approved recognition.
CREATE FUNCTION osl_check_reinstatement_event() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS (SELECT FROM osl_reinstatements q WHERE q.entity=NEW.entity AND q.operation_id=NEW.event_id
   AND q.status='POSTED' AND q.normalized=NEW.normalized) THEN
  RAISE EXCEPTION 'manual event without posted reinstatement';
 END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER reinstatement_event AFTER INSERT ON accounting_events
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.source='osl.reinstatement')
 EXECUTE FUNCTION osl_check_reinstatement_event();

CREATE FUNCTION osl_decide_reinstatement(ent text,op text,reviewed text,who text,yes boolean)
RETURNS text LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE r osl_reinstatements%ROWTYPE;
BEGIN
 PERFORM osl_lock_entity(ent);
 SELECT * INTO STRICT r FROM osl_reinstatements WHERE entity=ent AND operation_id=op;
 IF r.digest IS DISTINCT FROM reviewed THEN RAISE EXCEPTION 'digest mismatch' USING ERRCODE='OSL03'; END IF;
 IF r.approve IS NOT NULL THEN
  IF r.approve=yes AND r.reviewer=who THEN RETURN r.status; END IF;
  RAISE EXCEPTION 'already decided' USING ERRCODE='OSL04';
 END IF;
 IF r.status<>'PENDING' THEN RAISE EXCEPTION 'stale request' USING ERRCODE='OSL04'; END IF;
 INSERT INTO reinstatement_reviews(entity,operation_id,approve,reviewer,decided_by) VALUES(ent,op,yes,who,session_user);
 RETURN CASE WHEN yes THEN 'APPROVED' ELSE 'REJECTED' END;
END $$;

-- Only an approved request that is not posted can be withdrawn. It then
-- cannot be posted and no longer blocks closes; the approval stays as
-- recorded. Repeating the same withdrawal returns the same state.
CREATE FUNCTION osl_withdraw_reinstatement(ent text,op text,reviewed text,who text,why text)
RETURNS text LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE r osl_reinstatements%ROWTYPE;
BEGIN
 PERFORM osl_lock_entity(ent);
 SELECT * INTO STRICT r FROM osl_reinstatements WHERE entity=ent AND operation_id=op;
 IF r.digest IS DISTINCT FROM reviewed THEN RAISE EXCEPTION 'digest mismatch' USING ERRCODE='OSL03'; END IF;
 IF r.status='WITHDRAWN' AND (r.withdrawal_reviewer,r.withdrawal_reason,r.withdrawn_by)=(who,why,session_user::text) THEN
  RETURN r.status;
 END IF;
 IF r.status<>'APPROVED' THEN RAISE EXCEPTION 'reinstatement % is %', op, r.status USING ERRCODE='OSL09'; END IF;
 INSERT INTO reinstatement_withdrawals(entity,operation_id,reviewer,reason,decided_by) VALUES(ent,op,who,why,session_user);
 RETURN 'WITHDRAWN';
END $$;

CREATE VIEW osl_unresolved AS
 SELECT p.* FROM osl_processing p WHERE p.status IN ('HELD','FAILED','WAITING_DEPENDENCY')
 AND NOT EXISTS (SELECT FROM event_resolutions a WHERE a.posting_date IS NULL
 AND (a.entity,a.book,a.source,a.event_id,a.attempt)=(p.entity,p.book,p.source,p.event_id,p.attempt));

-- A received event can still produce its initial recognition after retry.
-- No applicable book, dismissal and completed non-posting are terminal.
CREATE FUNCTION osl_origin_pending(ent text,bk text,src text,eid text,target text)
RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT NOT EXISTS (SELECT FROM accounting_events WHERE (entity,source,event_id)=(ent,src,eid))
 OR EXISTS (SELECT FROM osl_pending_backfill WHERE (entity,book,source,event_id)=(ent,bk,src,eid))
 OR (EXISTS (SELECT FROM osl_unresolved WHERE (entity,book,source,event_id)=(ent,bk,src,eid))
 AND NOT EXISTS (SELECT FROM accounting_recognitions WHERE (entity,book,source,event_id,purpose)=(ent,bk,src,eid,target)
 AND kind='initial'))
$$;

-- Adjustment keys are settlement addresses only. A slash cannot appear
-- in an event token or an initial item key.
CREATE INDEX adjustment_by_key ON accounting_recognitions(entity,book,purpose,('adjustment/'||source||'/'||event_id))
 WHERE kind='adjustment';
CREATE VIEW osl_allocation_keys AS
 SELECT entity,book,purpose,key,recognition_id FROM recognition_coverage
 UNION ALL
 SELECT r.entity,r.book,r.purpose,'adjustment/'||r.source||'/'||r.event_id,r.id
 FROM accounting_recognitions r WHERE r.kind='adjustment'
 AND EXISTS (SELECT FROM journal_entries j JOIN journal_lines l ON l.entry_id=j.id
             WHERE j.recognition_id=r.id AND l.item='open');

-- True when every rule of this policy version that matches the event says
-- the book does not settle what the event allocates to. Derived from the
-- stored fact and policy, so a direct writer cannot claim it.
CREATE FUNCTION osl_ignores_allocations(ent text,bk text,ver bigint,src text,eid text) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT coalesce(bool_and(rule->>'allocations' IS NOT DISTINCT FROM 'ignore'),false)
 FROM accounting_events e JOIN accounting_policies p USING(entity)
 CROSS JOIN jsonb_array_elements(p.definition->'rules') rule
 WHERE (e.entity,e.source,e.event_id)=(ent,src,eid) AND (p.book,p.version)=(bk,ver)
 AND rule->>'event'=e.event_type
 AND coalesce(e.payload->'attributes','{}') @> coalesce(rule->'conditions','{}')
$$;

-- The purposes whose items the event settles in this policy version.
CREATE FUNCTION osl_settles(ent text,bk text,ver bigint,src text,eid text) RETURNS SETOF text LANGUAGE sql STABLE AS $$
 SELECT DISTINCT jsonb_array_elements_text(posting->'settles')
 FROM accounting_events e JOIN accounting_policies p USING(entity)
 CROSS JOIN jsonb_array_elements(p.definition->'rules') rule
 CROSS JOIN jsonb_array_elements(rule->'postings') posting
 WHERE (e.entity,e.source,e.event_id)=(ent,src,eid) AND (p.book,p.version)=(bk,ver)
 AND rule->>'event'=e.event_type AND posting->>'item'='settle'
 AND coalesce(e.payload->'attributes','{}') @> coalesce(rule->'conditions','{}')
$$;

-- Match either a live or a captured event against a specific book version.
-- Read the original references from the immutable fact, as osl_check_recognition
-- does, so even a direct writer cannot bypass ordering by omitting index rows.
CREATE VIEW osl_series_operations AS
 SELECT e.entity,p.book,p.version,e.source,e.event_id,e.occurred_at,e.received_at,
  ref.source AS ref_source,ref.id AS ref_id,rule->>'purpose' AS purpose,
  ref.relation='reverses' AND NOT e.payload ? 'amounts' AS derived
 FROM accounting_events e JOIN accounting_policies p USING(entity)
 CROSS JOIN osl_references(e.payload) ref
 CROSS JOIN jsonb_array_elements(p.definition->'rules') rule
 WHERE ref.kind='event' AND ref.relation IN ('corrects','reverses')
 AND rule->'series'->>'op' IN ('adjust','reverse') AND rule->>'event'=e.event_type
 AND coalesce(e.payload->'attributes','{}') @> coalesce(rule->'conditions','{}');

-- Only the predecessor must be a backfill target. Use the current attempt's
-- accounting date, including an approved late posting date, on every path.
CREATE FUNCTION osl_backfill_order(ent text,bk text,src text,eid text,posting_date date) RETURNS text LANGUAGE plpgsql STABLE AS $$
BEGIN
 IF NOT EXISTS (SELECT FROM backfill_targets WHERE (entity,book)=(ent,bk))
 OR NOT EXISTS (SELECT FROM accounting_events WHERE (entity,source,event_id)=(ent,src,eid) AND payload ? 'references') THEN
  RETURN NULL;
 END IF;
 RETURN (SELECT CASE
  WHEN bool_or(a.derived AND (t.accounting_date,b.occurred_at)=(posting_date,a.occurred_at))
   THEN 'BACKFILL_ORDER_AMBIGUOUS'
  WHEN bool_or((t.accounting_date,b.occurred_at,b.derived,b.received_at,b.source COLLATE "C",b.event_id COLLATE "C")
             < (posting_date,a.occurred_at,a.derived,a.received_at,a.source COLLATE "C",a.event_id COLLATE "C")
    AND NOT EXISTS (SELECT FROM accounting_decisions d WHERE (d.entity,d.book,d.source,d.event_id)=
                    (b.entity,b.book,b.source,b.event_id)))
   THEN 'BACKFILL_PREDECESSOR_PENDING'
 END
 FROM osl_series_operations a JOIN osl_series_operations b USING(entity,book,ref_source,ref_id,purpose)
 LEFT JOIN backfill_targets t ON (t.entity,t.book,t.source,t.event_id)=(b.entity,b.book,b.source,b.event_id)
 LEFT JOIN LATERAL (
  SELECT q.status,q.hold,q.accounting_date FROM osl_processing q
  WHERE (q.entity,q.book,q.source,q.event_id)=(b.entity,b.book,b.source,b.event_id)
 ) prior ON true
 WHERE (a.entity,a.book,a.source,a.event_id)=(ent,bk,src,eid)
 AND (t.event_id IS NOT NULL OR (prior.status<>'COMPLETED' AND prior.hold->>'reason'='BACKFILL_PREDECESSOR_PENDING'))
 AND a.version=osl_policy_in_force(ent,bk,posting_date)
 AND b.version=osl_policy_in_force(ent,bk,coalesce(t.accounting_date,prior.accounting_date))
 AND (a.source,a.event_id)<>(b.source,b.event_id)
 AND NOT EXISTS (SELECT FROM event_resolutions x WHERE (x.entity,x.book,x.source,x.event_id)=
  (b.entity,b.book,b.source,b.event_id) AND x.posting_date IS NULL)
 AND (t.event_id IS NULL OR NOT EXISTS (
  SELECT FROM accounting_decisions d WHERE (d.entity,d.book,d.source,d.event_id)=(b.entity,b.book,b.source,b.event_id))));
END $$;

-- A waiting attempt is its own durable work item. Check every target
-- in this book before consuming it. Superseded attempts stay in history.
CREATE INDEX dependency_queue ON event_processing(processed_at) WHERE status='WAITING_DEPENDENCY';
CREATE VIEW osl_dependency_queue AS
 SELECT p.entity,p.book,p.source,p.event_id,p.attempt,p.processed_at,p.accounting_date,p.policy_version,
  CASE WHEN p.policy_version IS DISTINCT FROM osl_policy_in_force(p.entity,p.book,p.accounting_date) THEN 'DEPENDENCY_POLICY_CHANGED'
   WHEN p.processed_at <= statement_timestamp()-interval '24 hours' THEN 'DEPENDENCY_TIMEOUT'
   WHEN (NOT EXISTS (
    SELECT FROM osl_settlements(e.payload) a WHERE NOT EXISTS (
     SELECT FROM osl_allocation_keys c WHERE (c.entity,c.book,c.key)=(p.entity,p.book,a.item)
     AND c.purpose IN (SELECT osl_settles(p.entity,p.book,p.policy_version,p.source,p.event_id))))
    OR osl_ignores_allocations(p.entity,p.book,p.policy_version,p.source,p.event_id))
   AND NOT EXISTS (
    SELECT FROM event_references r CROSS JOIN jsonb_array_elements_text(p.hold->'series_purposes') AS t(purpose)
    WHERE (r.entity,r.source,r.event_id)=(p.entity,p.source,p.event_id)
    AND r.relation IN ('corrects','reverses') AND r.ref_type='event'
    AND osl_origin_pending(p.entity,p.book,r.ref_source,r.ref_id,t.purpose))
   AND osl_backfill_order(p.entity,p.book,p.source,p.event_id,p.accounting_date) IS DISTINCT FROM 'BACKFILL_PREDECESSOR_PENDING'
   THEN 'READY' END AS action
 FROM event_processing p JOIN accounting_events e USING(entity,source,event_id)
 WHERE p.status='WAITING_DEPENDENCY'
 AND NOT EXISTS (SELECT FROM event_processing n WHERE (n.entity,n.book,n.source,n.event_id)=(p.entity,p.book,p.source,p.event_id) AND n.attempt>p.attempt)
 AND NOT EXISTS (SELECT FROM event_resolutions x WHERE (x.entity,x.book,x.source,x.event_id,x.attempt)=(p.entity,p.book,p.source,p.event_id,p.attempt) AND x.posting_date IS NULL);

-- What two notices of one fact must have in common. Their identity, time and
-- references may differ, and one may leave out an amount's tax treatment.
-- Normalization has already removed differences of writing.
CREATE FUNCTION osl_duplicate_content(payload jsonb) RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
 SELECT payload-ARRAY['source','eventId','occurredAt','transactionId','references','amounts']||jsonb_build_object('amounts',
  (SELECT jsonb_object_agg(key,value->'value') FROM jsonb_each(payload->'amounts')))
$$;

CREATE FUNCTION osl_resolve(ent text,bk text,src text,eid text,n integer,op text,target date,v bigint,who text,why text)
RETURNS text LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE old event_resolutions; current_attempt event_processing; original jsonb; existing jsonb;
BEGIN
 PERFORM osl_lock_entity(ent);
 SELECT * INTO old FROM event_resolutions WHERE entity=ent AND operation_id=op;
 IF FOUND THEN
  IF (old.book,old.source,old.event_id,old.attempt,old.posting_date,old.version,old.reviewer,old.reason)
   IS DISTINCT FROM (bk,src,eid,n,target,v,who,why) THEN RAISE EXCEPTION 'operation already used'; END IF;
  RETURN CASE WHEN target IS NULL THEN 'DISMISSED' ELSE 'APPROVED' END;
 END IF;
 IF EXISTS(SELECT FROM backfill_requests WHERE entity=ent AND operation_id=op)
 OR EXISTS(SELECT FROM event_processing WHERE entity=ent AND operation_id=op)
 OR EXISTS(SELECT FROM reinstatement_requests WHERE entity=ent AND operation_id=op) THEN RAISE EXCEPTION 'operation already used'; END IF;
 SELECT * INTO STRICT current_attempt FROM osl_unresolved
 WHERE (entity,book,source,event_id,attempt)=(ent,bk,src,eid,n);
 IF target IS NOT NULL THEN
  IF current_attempt.hold->>'reason' IS DISTINCT FROM 'CLOSED_PERIOD'
   OR date_trunc('month',target)::date<=osl_closed_through(ent,bk)
   OR v IS DISTINCT FROM osl_policy_in_force(ent,bk,target) THEN RAISE EXCEPTION 'invalid late posting date or version'; END IF;
 ELSIF current_attempt.hold->>'reason'='COVERAGE_CONFLICT' THEN
  -- Only a complete duplicate of one prior event may be dismissed.
  SELECT payload INTO STRICT original FROM accounting_events WHERE (entity,source,event_id)=(ent,src,eid);
  SELECT DISTINCT e.payload INTO STRICT existing FROM jsonb_array_elements(current_attempt.hold->'conflicts') c
   JOIN accounting_events e ON (e.entity,e.source,e.event_id)=(ent,c->>'source',c->>'event_id');
  -- Compare all expected purposes with the recorded series, including keys,
  -- amounts and actual lines. A collision on one key alone proves nothing.
  IF coalesce(jsonb_array_length(current_attempt.hold->'expected'),0)=0 OR EXISTS (
    SELECT FROM jsonb_array_elements(current_attempt.hold->'conflicts') c WHERE NOT EXISTS (
     SELECT FROM recognition_coverage k JOIN accounting_recognitions r ON r.id=k.recognition_id
     WHERE (k.entity,k.book,k.purpose,k.key,r.source,r.event_id)=
      (ent,bk,c->>'purpose',c->>'key',c->>'source',c->>'event_id'))) OR
    (SELECT jsonb_agg(x-'rule' ORDER BY (x->>'purpose') COLLATE "C")
     FROM jsonb_array_elements(current_attempt.hold->'expected') x)
    IS DISTINCT FROM
    (SELECT jsonb_agg(osl_recognition_json(r.id)-'rule' ORDER BY r.purpose COLLATE "C")
     FROM accounting_recognitions r WHERE (r.entity,r.book,r.source,r.event_id)=
     (ent,bk,existing->>'source',existing->>'eventId')) THEN
   RAISE EXCEPTION 'expected recognitions differ from posted recognitions';
  END IF;
  IF osl_duplicate_content(original) IS DISTINCT FROM osl_duplicate_content(existing) THEN
   RAISE EXCEPTION 'partial or differing coverage cannot be dismissed';
  END IF;
 END IF;
 INSERT INTO event_resolutions(entity,book,source,event_id,attempt,operation_id,posting_date,version,reviewer,reason,approved_by)
 VALUES(ent,bk,src,eid,n,op,target,v,who,why,session_user);
 RETURN CASE WHEN target IS NULL THEN 'DISMISSED' ELSE 'APPROVED' END;
END $$;

CREATE FUNCTION osl_check_processing() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE prev event_processing; approval event_resolutions; expected_date date;
BEGIN
 PERFORM osl_lock_entity(NEW.entity);
 IF EXISTS(SELECT FROM backfill_requests WHERE entity=NEW.entity AND operation_id=NEW.operation_id)
 OR EXISTS(SELECT FROM reinstatement_requests WHERE entity=NEW.entity AND operation_id=NEW.operation_id) THEN
  RAISE EXCEPTION 'operation already used';
 END IF;
 IF NEW.source='osl.reinstatement' AND (NEW.status<>'COMPLETED' OR NOT EXISTS(
  SELECT FROM osl_reinstatements WHERE entity=NEW.entity AND book=NEW.book AND operation_id=NEW.event_id AND status='APPROVED')) THEN
  RAISE EXCEPTION 'approved reinstatement required';
 END IF;
 SELECT * INTO approval FROM event_resolutions WHERE entity=NEW.entity AND operation_id=NEW.operation_id;
 IF FOUND AND NOT EXISTS(SELECT FROM osl_latest_resolution a WHERE (a.entity,a.operation_id)=(NEW.entity,NEW.operation_id)) THEN
  RAISE EXCEPTION 'superseded approval';
 END IF;
 SELECT osl_policy_date(e.payload,e.occurred_at,b.timezone,p.definition->>'dateBasis') INTO expected_date
 FROM accounting_events e JOIN accounting_books b ON b.entity=e.entity
 JOIN accounting_policies p ON (p.entity,p.book,p.version)=(b.entity,b.book,NEW.policy_version)
 WHERE (e.entity,e.source,e.event_id,b.book)=(NEW.entity,NEW.source,NEW.event_id,NEW.book);
 IF approval.operation_id IS NULL AND NEW.accounting_date IS DISTINCT FROM expected_date THEN
  RAISE EXCEPTION 'incorrect accounting date';
 END IF;
 SELECT * INTO prev FROM event_processing WHERE (entity,source,event_id,book)=(NEW.entity,NEW.source,NEW.event_id,NEW.book)
 ORDER BY attempt DESC LIMIT 1;
 -- FOUND, not prev IS NULL: a row with any null column is neither NULL nor NOT NULL.
 IF NOT FOUND AND NEW.attempt<>1 THEN
  RAISE EXCEPTION 'first attempt must be 1';
 ELSIF FOUND AND EXISTS(SELECT FROM event_resolutions WHERE (entity,book,source,event_id,attempt)=
  (prev.entity,prev.book,prev.source,prev.event_id,prev.attempt) AND posting_date IS NULL) THEN
  RAISE EXCEPTION 'already dismissed';
 ELSIF approval.operation_id IS NOT NULL THEN
  IF (approval.book,approval.source,approval.event_id,approval.attempt,approval.posting_date,approval.version)
   IS DISTINCT FROM (NEW.book,NEW.source,NEW.event_id,NEW.attempt-1,NEW.accounting_date,NEW.policy_version)
   OR prev.hold->>'reason' IS DISTINCT FROM 'CLOSED_PERIOD' OR NEW.status<>'COMPLETED' THEN
   RAISE EXCEPTION 'invalid late posting approval';
  END IF;
 ELSIF FOUND AND ((prev.status NOT IN ('FAILED','WAITING_DEPENDENCY') AND NOT (prev.status='HELD' AND coalesce(prev.hold->>'reason','') IN ('DEPENDENCY_TIMEOUT','DEPENDENCY_POLICY_CHANGED'))) OR NEW.attempt<>prev.attempt+1) THEN
  RAISE EXCEPTION 'only the latest failed attempt or a resumable dependency can be retried: % %/% attempt %', NEW.book, NEW.source, NEW.event_id, prev.attempt;
 END IF;
 IF prev.failure->>'code'='POLICY_VERSION_MISMATCH' AND NEW.requested_version IS DISTINCT FROM NEW.policy_version THEN
  RAISE EXCEPTION 'backfill retry requires explicit policy version';
 END IF;
 IF NEW.attempt=1 AND EXISTS(SELECT FROM osl_pending_backfill t
  WHERE (t.entity,t.book,t.source,t.event_id)=(NEW.entity,NEW.book,NEW.source,NEW.event_id)
  AND t.policy_version<>NEW.policy_version)
  AND (NEW.status<>'FAILED' OR NEW.failure->>'code' IS DISTINCT FROM 'POLICY_VERSION_MISMATCH') THEN
  RAISE EXCEPTION 'backfill version mismatch';
 END IF;
 IF NEW.policy_version IS DISTINCT FROM osl_policy_in_force(NEW.entity,NEW.book,NEW.accounting_date) THEN
  RAISE EXCEPTION 'policy version % is not in force on %', NEW.policy_version, NEW.accounting_date;
 END IF;
 IF NEW.status='COMPLETED' AND osl_backfill_order(NEW.entity,NEW.book,NEW.source,NEW.event_id,NEW.accounting_date) IS NOT NULL THEN
  RAISE EXCEPTION 'backfill series order not established';
 END IF;
 IF NEW.status='COMPLETED' AND NEW.accounting_date <= osl_closed_through(NEW.entity,NEW.book)
    + interval '1 month' - interval '1 day' THEN
  RAISE EXCEPTION 'closed period %', NEW.accounting_date;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER check_processing BEFORE INSERT ON event_processing FOR EACH ROW EXECUTE FUNCTION osl_check_processing();
CREATE FUNCTION osl_require_decision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.status='COMPLETED' AND NOT EXISTS (SELECT FROM accounting_decisions
    WHERE (entity,book,source,event_id,attempt)=(NEW.entity,NEW.book,NEW.source,NEW.event_id,NEW.attempt)) THEN
  RAISE EXCEPTION 'completed processing without a decision';
 END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER decided AFTER INSERT ON event_processing DEFERRABLE INITIALLY DEFERRED
 FOR EACH ROW EXECUTE FUNCTION osl_require_decision();

-- A decision is written once, with the policy version in force on its date,
-- in the same transaction as everything recognized under it.
CREATE FUNCTION osl_check_decision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE fact jsonb; settlements jsonb;
BEGIN
 NEW.created_xact := pg_current_xact_id();
 IF NOT EXISTS (SELECT FROM event_processing p WHERE (p.entity,p.book,p.source,p.event_id,p.attempt)=(NEW.entity,NEW.book,NEW.source,NEW.event_id,NEW.attempt)
    AND p.status='COMPLETED' AND p.accounting_date=NEW.accounting_date AND p.policy_version=NEW.policy_version) THEN
  RAISE EXCEPTION 'decision requires completed processing on the same date and version';
 END IF;
 IF NEW.policy_version IS DISTINCT FROM osl_policy_in_force(NEW.entity,NEW.book,NEW.accounting_date) THEN
  RAISE EXCEPTION 'policy version % is not in force on %', NEW.policy_version, NEW.accounting_date;
 END IF;
 -- A balanced plan must not silently change the allocation or invent a
 -- balancing fee. The deferred journal check binds actual rows to this plan.
 SELECT payload INTO STRICT fact FROM accounting_events
 WHERE (entity,source,event_id)=(NEW.entity,NEW.source,NEW.event_id);
 settlements:=jsonb_path_query_array(NEW.plan,'$[*].lines[*] ? (@.item == "settle")');
 IF jsonb_array_length(settlements)>0 OR (fact ? 'settlements'
  AND NOT osl_ignores_allocations(NEW.entity,NEW.book,NEW.policy_version,NEW.source,NEW.event_id)) THEN
  IF jsonb_array_length(settlements)<>1 OR NOT fact ? 'settlements' OR EXISTS (
   SELECT FROM osl_settlements(fact) f
   FULL JOIN jsonb_array_elements(settlements#>'{0,allocations}') WITH ORDINALITY s(part,n) USING(n)
   WHERE (f.item,f.amount)
    IS DISTINCT FROM (s.part->>'item',(s.part->>'amount')::numeric)
  ) THEN RAISE EXCEPTION 'settlement allocations differ from event'; END IF;
  IF EXISTS (
   SELECT FROM accounting_policies p
   CROSS JOIN jsonb_array_elements(p.definition->'rules') rule
   CROSS JOIN jsonb_array_elements(NEW.plan) r
   CROSS JOIN jsonb_array_elements(r->'lines') WITH ORDINALITY l(line,n)
   CROSS JOIN LATERAL (SELECT rule->'postings'->(n::int-1) AS posting) template
   WHERE (p.entity,p.book,p.version)=(NEW.entity,NEW.book,NEW.policy_version)
   AND rule->>'id'=r->>'rule' AND r->'lines' @> '[{"item":"settle"}]'
   AND (jsonb_array_length(rule->'postings') IS DISTINCT FROM jsonb_array_length(r->'lines')
    OR (line->>'field',line->>'account',line->>'side',line->>'item') IS DISTINCT FROM
       (posting->>'amount',posting->>'account',posting->>'side',posting->>'item')
    OR (r->>'kind'='initial' AND (line->>'amount')::numeric IS DISTINCT FROM
        (fact->'amounts'->(line->>'field')->>'value')::numeric)))
  THEN RAISE EXCEPTION 'settlement line differs from policy or event'; END IF;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER check_decision BEFORE INSERT ON accounting_decisions FOR EACH ROW EXECUTE FUNCTION osl_check_decision();

CREATE FUNCTION osl_require_current(ent text, bk text, src text, ev text) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS (SELECT FROM accounting_decisions WHERE (entity,book,source,event_id)=(ent,bk,src,ev)
    AND created_xact=pg_current_xact_id()) THEN
  RAISE EXCEPTION 'decided records are immutable: % %/%', bk, src, ev;
 END IF;
END $$;
-- A recognition needs an active purpose with the same coverage in the
-- policy version its decision pinned.
CREATE FUNCTION osl_check_recognition() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE op jsonb; fact jsonb; origin record; remaining numeric; expected numeric; rel text; posting_date date; latest date;
BEGIN
 PERFORM osl_require_current(NEW.entity,NEW.book,NEW.source,NEW.event_id);
 IF NOT EXISTS (SELECT FROM accounting_decisions d
    JOIN accounting_policies p ON (p.entity,p.book,p.version)=(d.entity,d.book,d.policy_version)
    CROSS JOIN jsonb_array_elements(p.definition->'recognition') x
    WHERE (d.entity,d.book,d.source,d.event_id)=(NEW.entity,NEW.book,NEW.source,NEW.event_id)
    AND x->>'purpose'=NEW.purpose AND coalesce(x->>'status','')<>'retired'
    AND x->>'coverage'=NEW.coverage_mode AND x->>'namespace'=NEW.namespace) THEN
  RAISE EXCEPTION 'purpose % is not active with this coverage in the pinned policy', NEW.purpose;
 END IF;
 SELECT rule->'series',e.payload,d.accounting_date INTO op,fact,posting_date
 FROM accounting_decisions d JOIN accounting_policies p ON (p.entity,p.book,p.version)=(d.entity,d.book,d.policy_version)
 JOIN accounting_events e ON (e.entity,e.source,e.event_id)=(d.entity,d.source,d.event_id)
 CROSS JOIN jsonb_array_elements(p.definition->'rules') rule
 WHERE (d.entity,d.book,d.source,d.event_id)=(NEW.entity,NEW.book,NEW.source,NEW.event_id)
 AND rule->>'id'=NEW.rule_id AND rule->>'purpose'=NEW.purpose AND rule->>'event'=e.event_type;
 IF NOT FOUND THEN RAISE EXCEPTION 'unknown recognition rule for event'; END IF;
 IF (NEW.kind='re_recognition')<>(NEW.source='osl.reinstatement') THEN
  RAISE EXCEPTION 'reserved reinstatement source';
 END IF;
 IF NEW.kind='initial' THEN
  IF op IS NOT NULL THEN RAISE EXCEPTION 'series operation cannot claim coverage'; END IF;
  NEW.series_id:=NEW.id;
  NEW.effect:=coalesce(NEW.effect,NEW.amount);
  IF NEW.effect<=0 THEN RAISE EXCEPTION 'initial effect must be positive'; END IF;
  RETURN NEW;
 END IF;
 IF op->>'target' IS DISTINCT FROM NEW.purpose OR op->>'op' IS DISTINCT FROM
    (CASE NEW.kind WHEN 'adjustment' THEN 'adjust' WHEN 'reversal' THEN 'reverse' ELSE 're_recognize' END) THEN
  RAISE EXCEPTION 'series operation does not match policy';
 END IF;
 rel:=CASE NEW.kind WHEN 'reversal' THEN 'reverses' ELSE 'corrects' END;
 SELECT * INTO STRICT origin FROM osl_references(fact) x WHERE x.relation IN ('corrects','reverses');
 IF origin.kind IS DISTINCT FROM 'event' OR origin.relation IS DISTINCT FROM rel THEN
  RAISE EXCEPTION 'wrong series reference';
 END IF;
 expected:=(fact->'amounts'->(op->>'amount')->>'value')::numeric;
 IF op->>'direction'='decrease' THEN expected:=-expected;
 ELSIF nullif(btrim(fact->'attributes'->>'reason_code'),'') IS NULL THEN
  RAISE EXCEPTION 'increase requires reason';
 END IF;
 -- Without input amounts, the locked balance check below is authoritative.
 IF NOT (NEW.kind='reversal' AND NOT (fact ? 'amounts'))
    AND expected IS DISTINCT FROM osl_amount(NEW.effect,NEW.currency)::numeric THEN
  RAISE EXCEPTION 'series input and effect differ';
 END IF;
 -- Serialize changes against the immutable initial recognition.
 SELECT id INTO NEW.series_id FROM accounting_recognitions
 WHERE (entity,book,purpose,currency)=(NEW.entity,NEW.book,NEW.purpose,NEW.currency)
 AND source=origin.source AND event_id=origin.id AND kind='initial' FOR UPDATE;
 IF NOT FOUND THEN
  IF osl_origin_pending(NEW.entity,NEW.book,origin.source,origin.id,NEW.purpose) THEN
   RAISE EXCEPTION 'missing series origin' USING ERRCODE='OSL11';
  END IF;
  RAISE EXCEPTION 'SERIES_ORIGIN_MISSING' USING ERRCODE='OSL07';
 END IF;
 -- A series is ordered by id: stale approvals, the latest reversal and the
 -- history read it so. Under the origin's lock, a record must follow every
 -- record of its series, whatever id a writer supplies.
 IF EXISTS (SELECT FROM accounting_recognitions WHERE series_id=NEW.series_id AND id>=NEW.id) THEN
  RAISE EXCEPTION 'series records must be appended in order';
 END IF;
 SELECT sum(r.effect),max(d.accounting_date) INTO remaining,latest FROM accounting_recognitions r
 JOIN accounting_decisions d ON (d.entity,d.book,d.source,d.event_id)=(r.entity,r.book,r.source,r.event_id)
 WHERE r.series_id=NEW.series_id;
 -- An earlier decrease could otherwise make an intermediate balance negative.
 IF posting_date<latest THEN
  RAISE EXCEPTION 'SERIES_DATE_CONFLICT' USING ERRCODE='OSL07';
 END IF;
 -- A reversal after reinstatement must identify the latest approved
 -- generation. The reverses reference still identifies the original.
 IF NEW.kind='reversal' AND
  ARRAY(SELECT x.id FROM osl_references(fact) x
    WHERE x.relation='relates_to' AND x.kind='event' AND x.source='osl.reinstatement'
    -- Ignore only proven sibling series of this same original event.
    AND NOT EXISTS (SELECT FROM accounting_recognitions g JOIN accounting_recognitions root ON root.id=g.series_id
     WHERE (g.entity,g.source,g.event_id)=(NEW.entity,'osl.reinstatement',x.id)
     AND g.kind='re_recognition' AND g.series_id<>NEW.series_id
     AND (root.source,root.event_id)=(origin.source,origin.id)))
  IS DISTINCT FROM ARRAY(SELECT r.event_id FROM accounting_recognitions r
    WHERE r.series_id=NEW.series_id AND r.kind='re_recognition' ORDER BY r.id DESC LIMIT 1) THEN
  RAISE EXCEPTION 'SERIES_GENERATION_CONFLICT' USING ERRCODE='OSL07';
 END IF;
 IF NEW.kind='re_recognition' THEN
  IF remaining<>0 OR NEW.effect<=0 OR NOT EXISTS (
   SELECT FROM osl_reinstatements q JOIN accounting_recognitions rev ON rev.id=q.reversal_id
   JOIN accounting_decisions d ON (d.entity,d.book,d.source,d.event_id)=(q.entity,q.book,NEW.source,q.operation_id)
   WHERE (q.entity,q.book,q.operation_id)=(NEW.entity,NEW.book,NEW.event_id)
   AND q.status='APPROVED' AND rev.series_id=NEW.series_id AND q.payload=fact
   AND q.policy_version=d.policy_version AND d.accounting_date=q.accounting_date
   AND d.plan=q.decision->'recognitions' AND d.evaluator=q.decision->>'evaluator') THEN
   RAISE EXCEPTION 'reinstatement does not match approved plan';
  END IF;
 ELSIF remaining<=0 OR (NEW.kind='adjustment' AND remaining+NEW.effect<=0)
    OR (NEW.kind='reversal' AND remaining+NEW.effect<>0) THEN
  RAISE EXCEPTION 'SERIES_BALANCE_CONFLICT' USING ERRCODE='OSL07';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER current_decision BEFORE INSERT ON accounting_recognitions FOR EACH ROW EXECUTE FUNCTION osl_check_recognition();
CREATE FUNCTION osl_check_child() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE r accounting_recognitions;
BEGIN
 IF TG_TABLE_NAME='recognition_coverage' THEN
  IF NEW.key LIKE 'adjustment/%' THEN RAISE EXCEPTION 'reserved adjustment key'; END IF;
  SELECT * INTO STRICT r FROM accounting_recognitions WHERE id=NEW.recognition_id AND kind='initial';
 ELSIF TG_TABLE_NAME='journal_entries' THEN
  SELECT * INTO STRICT r FROM accounting_recognitions WHERE id=NEW.recognition_id;
  NEW.accounting_date := (SELECT accounting_date FROM accounting_decisions
   WHERE (entity,book,source,event_id)=(r.entity,r.book,r.source,r.event_id));
 ELSE
  SELECT r2.* INTO STRICT r FROM journal_entries j JOIN accounting_recognitions r2 ON r2.id=j.recognition_id WHERE j.id=NEW.entry_id;
 END IF;
 PERFORM osl_require_current(r.entity,r.book,r.source,r.event_id);
 RETURN NEW;
END $$;
CREATE TRIGGER current_decision BEFORE INSERT ON recognition_coverage FOR EACH ROW EXECUTE FUNCTION osl_check_child();
CREATE TRIGGER current_decision BEFORE INSERT ON journal_entries FOR EACH ROW EXECUTE FUNCTION osl_check_child();
CREATE TRIGGER current_decision BEFORE INSERT ON journal_lines FOR EACH ROW EXECUTE FUNCTION osl_check_child();
CREATE TRIGGER current_decision BEFORE INSERT ON allocations FOR EACH ROW EXECUTE FUNCTION osl_check_child();

-- The recognition and journal exactly as stored, in the shape of the plan.
CREATE FUNCTION osl_recognition_json(rid bigint) RETURNS jsonb LANGUAGE sql STABLE AS $$
 SELECT jsonb_strip_nulls(jsonb_build_object(
  'purpose',r.purpose,'rule',r.rule_id,'currency',r.currency,'kind',r.kind,'effect',osl_amount(r.effect,r.currency),
  'origin',CASE WHEN r.kind<>'initial' THEN (SELECT jsonb_build_object('source',a.source,'id',a.event_id)
   FROM accounting_recognitions a WHERE a.id=r.series_id) END,
  'coverage',jsonb_build_object('mode',r.coverage_mode,'namespace',r.namespace,
    'keys',(SELECT jsonb_agg(c.key ORDER BY c.key COLLATE "C") FROM recognition_coverage c WHERE c.recognition_id=r.id),
    'count',r.coverage_count,'total',osl_amount(r.coverage_total,r.currency)),
  'amount',osl_amount(r.amount,r.currency),
  'lines',(SELECT jsonb_agg(jsonb_build_object('account',l.account,'side',l.side,'amount',osl_amount(l.amount,r.currency),
     'field',l.field,'party',l.party,'item',l.item,'dimensions',l.dimensions,
     'allocations',(SELECT jsonb_agg(jsonb_build_object('item',a.item,'amount',osl_amount(a.amount,r.currency))
       ORDER BY a.ordinal) FROM allocations a WHERE (a.entry_id,a.line_no)=(l.entry_id,l.line_no)))
     ORDER BY l.line_no) FROM journal_entries j JOIN journal_lines l ON l.entry_id=j.id WHERE j.recognition_id=r.id)))
 FROM accounting_recognitions r WHERE r.id=rid
$$;
CREATE FUNCTION osl_decision_matches(ent text, bk text, src text, ev text) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT d.plan = coalesce((SELECT jsonb_agg(osl_recognition_json(r.id) ORDER BY r.ordinal) FROM accounting_recognitions r
   WHERE (r.entity,r.book,r.source,r.event_id)=(d.entity,d.book,d.source,d.event_id)),'[]')
  AND (d.outcome='RECOGNIZE') = (jsonb_array_length(d.plan)>0)
 FROM accounting_decisions d WHERE (d.entity,d.book,d.source,d.event_id)=(ent,bk,src,ev)
$$;
-- At commit: each entry balanced with both sides, each recognition amount
-- measured from its journal, settlements fully allocated, and the whole journal
-- equal to the frozen plan.
-- Verifies one decision's recognitions and journal. The deferred trigger
-- runs it at commit on the final state; intake also calls it per book so a
-- violation fails that book alone, without consuming the commit-time check.
CREATE FUNCTION osl_verify_decision(ent text, bk text, src text, ev text) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
 IF EXISTS (SELECT FROM accounting_recognitions r LEFT JOIN journal_entries j ON j.recognition_id=r.id
   LEFT JOIN journal_lines l ON l.entry_id=j.id
   JOIN accounting_decisions d ON (d.entity,d.book,d.source,d.event_id)=(r.entity,r.book,r.source,r.event_id)
   JOIN accounting_policies p ON (p.entity,p.book,p.version)=(d.entity,d.book,d.policy_version)
   CROSS JOIN jsonb_array_elements(p.definition->'recognition') rp
   WHERE (r.entity,r.book,r.source,r.event_id)=(ent,bk,src,ev) AND rp->>'purpose'=r.purpose
   GROUP BY r.id,rp
   HAVING count(l.*)<2 OR sum(l.amount) FILTER (WHERE l.side='debit') IS DISTINCT FROM sum(l.amount) FILTER (WHERE l.side='credit')
       OR r.effect IS DISTINCT FROM CASE WHEN rp ? 'measure' THEN
         sum(CASE WHEN l.side=rp->'measure'->>'side' THEN l.amount ELSE -l.amount END)
           FILTER (WHERE rp->'measure'->'accounts' ? l.account)
         ELSE sum(l.amount) FILTER (WHERE l.side='debit') END) THEN
  RAISE EXCEPTION 'unbalanced or incomplete journal for %/%', src, ev;
 END IF;
 IF EXISTS (SELECT FROM journal_lines l JOIN journal_entries j ON j.id=l.entry_id
   JOIN accounting_recognitions r ON r.id=j.recognition_id
   WHERE (r.entity,r.book,r.source,r.event_id)=(ent,bk,src,ev) AND l.item='settle'
   AND l.amount IS DISTINCT FROM (SELECT sum(a.amount) FROM allocations a WHERE (a.entry_id,a.line_no)=(l.entry_id,l.line_no))) THEN
  RAISE EXCEPTION 'settlement not fully allocated for %/%', src, ev;
 END IF;
 IF EXISTS (SELECT FROM accounting_recognitions r
   WHERE (r.entity,r.book,r.source,r.event_id)=(ent,bk,src,ev) AND r.kind='initial'
   AND NOT EXISTS (SELECT FROM recognition_coverage c WHERE c.recognition_id=r.id)) THEN
  RAISE EXCEPTION 'initial recognition without coverage';
 END IF;
 -- An omitted amount can supply exactly one field, with the full locked balance.
 IF EXISTS (SELECT FROM accounting_recognitions r JOIN accounting_events e USING(entity,source,event_id)
   JOIN accounting_decisions d USING(entity,book,source,event_id)
   JOIN accounting_policies p ON (p.entity,p.book,p.version)=(d.entity,d.book,d.policy_version)
   CROSS JOIN jsonb_array_elements(p.definition->'rules') rule
   WHERE (r.entity,r.book,r.source,r.event_id)=(ent,bk,src,ev) AND r.kind='reversal'
   AND NOT (e.payload ? 'amounts') AND rule->>'id'=r.rule_id AND (
    EXISTS (SELECT FROM jsonb_array_elements(rule->'postings') line
     WHERE line->>'amount' IS DISTINCT FROM rule->'series'->>'amount')
    OR EXISTS (SELECT FROM journal_entries j JOIN journal_lines l ON l.entry_id=j.id
     WHERE j.recognition_id=r.id AND (l.field,l.amount) IS DISTINCT FROM (rule->'series'->>'amount',r.amount)))) THEN
  RAISE EXCEPTION 'invalid derived reversal amount';
 END IF;
 IF NOT osl_decision_matches(ent,bk,src,ev) THEN
  RAISE EXCEPTION 'journal differs from the decision plan for %/%', src, ev;
 END IF;
END $$;
CREATE FUNCTION osl_check_journal() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM osl_verify_decision(NEW.entity,NEW.book,NEW.source,NEW.event_id);
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER journal AFTER INSERT ON accounting_decisions DEFERRABLE INITIALLY DEFERRED
 FOR EACH ROW EXECUTE FUNCTION osl_check_journal();

-- Accounts and counterparties resolve against the decision's pinned policy.
CREATE FUNCTION osl_check_line() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE acct jsonb; required_role text;
BEGIN
 SELECT a INTO acct FROM journal_entries j JOIN accounting_recognitions r ON r.id=j.recognition_id
  JOIN accounting_decisions d ON (d.entity,d.book,d.source,d.event_id)=(r.entity,r.book,r.source,r.event_id)
  JOIN accounting_policies p ON (p.entity,p.book,p.version)=(d.entity,d.book,d.policy_version)
  CROSS JOIN LATERAL jsonb_array_elements(p.definition->'accounts') a
  WHERE j.id=NEW.entry_id AND a->>'code'=NEW.account;
 IF acct IS NULL THEN RAISE EXCEPTION 'unknown account %', NEW.account; END IF;
 IF (acct->>'openItemManagement')::boolean AND NEW.item IS NULL THEN
  RAISE EXCEPTION 'account % requires open item management', NEW.account;
 END IF;
 IF (acct#>>'{counterparty,required}')::boolean THEN
  required_role := acct#>>'{counterparty,role}';
  IF NOT EXISTS (SELECT FROM counterparty_roles c WHERE c.entity=NEW.entity AND c.party=NEW.party
     AND (required_role IS NULL OR c.role=required_role)) THEN
   RAISE EXCEPTION 'unknown counterparty or missing role for account %', NEW.account;
  END IF;
 END IF;
 IF NEW.item IS NOT NULL AND EXISTS (
  SELECT FROM journal_entries j JOIN accounting_recognitions r ON r.id=j.recognition_id
  WHERE j.id=NEW.entry_id AND (r.kind='re_recognition' OR (r.kind='reversal' AND NEW.item='open'))) THEN
  RAISE EXCEPTION 'invalid tracked line for series operation';
 END IF;
 IF NEW.item IS NOT NULL AND EXISTS (SELECT FROM journal_lines WHERE entry_id=NEW.entry_id
    AND account=NEW.account AND item IS NOT NULL) THEN
  RAISE EXCEPTION 'duplicate tracked account %', NEW.account;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER check_line BEFORE INSERT ON journal_lines FOR EACH ROW EXECUTE FUNCTION osl_check_line();

-- The open lines that a key can mean for a settlement line: those of its
-- account, recognized for a purpose that the line's posting settles. The
-- policy version of the decision answers, so a direct writer cannot choose.
CREATE FUNCTION osl_settlement_targets(entry bigint,line integer,item_key text)
RETURNS TABLE(entry_id bigint,line_no integer) LANGUAGE sql STABLE AS $$
 SELECT o.entry_id,o.line_no FROM journal_lines s
 JOIN journal_entries j ON j.id=s.entry_id
 JOIN accounting_recognitions r ON r.id=j.recognition_id
 JOIN accounting_decisions d ON (d.entity,d.book,d.source,d.event_id)=(r.entity,r.book,r.source,r.event_id)
 JOIN accounting_policies p ON (p.entity,p.book,p.version)=(d.entity,d.book,d.policy_version)
 CROSS JOIN jsonb_array_elements(p.definition->'rules') rule
 CROSS JOIN jsonb_array_elements_text(rule->'postings'->s.line_no->'settles') AS settles(purpose)
 JOIN osl_allocation_keys c ON (c.entity,c.book,c.purpose,c.key)=(s.entity,s.book,settles.purpose,item_key)
 JOIN journal_entries t ON t.recognition_id=c.recognition_id
 JOIN journal_lines o ON o.entry_id=t.id AND o.item='open' AND o.account=s.account
 WHERE (s.entry_id,s.line_no)=(entry,line) AND rule->>'id'=r.rule_id
$$;

-- An allocation settles an earlier open line of the same entity, book,
-- account and party on the opposite side, never beyond its remainder.
CREATE FUNCTION osl_check_allocation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE s journal_lines; o journal_lines; s_date date; o_date date; available numeric;
BEGIN
 SELECT * INTO STRICT s FROM journal_lines WHERE (entry_id,line_no)=(NEW.entry_id,NEW.line_no);
 PERFORM osl_lock_entity(s.entity);
 SELECT * INTO o FROM journal_lines WHERE (entry_id,line_no)=(NEW.target_entry_id,NEW.target_line_no);
 SELECT accounting_date INTO s_date FROM journal_entries WHERE id=s.entry_id;
 SELECT accounting_date INTO o_date FROM journal_entries WHERE id=o.entry_id;
 IF EXISTS (SELECT FROM journal_entries j JOIN accounting_recognitions r ON r.id=j.recognition_id
    WHERE j.id=s.entry_id AND r.kind<>'initial' AND r.series_id<>(
     SELECT t.series_id FROM journal_entries tj JOIN accounting_recognitions t ON t.id=tj.recognition_id WHERE tj.id=o.entry_id)) THEN
  RAISE EXCEPTION 'allocation outside the series';
 END IF;
 IF s.item IS DISTINCT FROM 'settle' OR o.item IS DISTINCT FROM 'open'
    OR (o.entity,o.book,o.account,o.party) IS DISTINCT FROM (s.entity,s.book,s.account,s.party)
    OR o.side=s.side OR o_date>s_date
    OR (SELECT count(*) FROM osl_settlement_targets(NEW.entry_id,NEW.line_no,NEW.item))<>1
    OR NOT EXISTS (SELECT FROM osl_settlement_targets(NEW.entry_id,NEW.line_no,NEW.item) t
       WHERE (t.entry_id,t.line_no)=(NEW.target_entry_id,NEW.target_line_no)) THEN
  RAISE EXCEPTION 'allocation target % does not match the settlement line', NEW.item;
 END IF;
 available := o.amount - coalesce((SELECT sum(amount) FROM allocations
  WHERE (target_entry_id,target_line_no)=(NEW.target_entry_id,NEW.target_line_no)),0);
 IF NEW.amount > available THEN
  RAISE EXCEPTION 'allocation exceeds the remainder of %', NEW.item;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER check_allocation BEFORE INSERT ON allocations FOR EACH ROW EXECUTE FUNCTION osl_check_allocation();

-- Read model derived from the immutable journal.
CREATE VIEW osl_lines AS
SELECT j.entity,j.book,j.accounting_date,j.currency,r.source,r.event_id,r.purpose,r.rule_id,r.ordinal,
       d.policy_version,l.entry_id,l.line_no,l.account,l.side,l.amount,l.party,l.item,
       (SELECT array_agg(c.key ORDER BY c.key COLLATE "C") FROM osl_allocation_keys c WHERE c.recognition_id=r.id) AS keys
FROM journal_lines l JOIN journal_entries j ON j.id=l.entry_id
JOIN accounting_recognitions r ON r.id=j.recognition_id
JOIN accounting_decisions d ON (d.entity,d.book,d.source,d.event_id)=(r.entity,r.book,r.source,r.event_id);

-- Month-end balances and open items. The balance query, the close review
-- and the snapshot all read this one definition.
CREATE FUNCTION osl_month_report(ent text, bk text, period date) RETURNS jsonb LANGUAGE sql STABLE AS $$
 SELECT jsonb_build_object('entity',ent,'book',bk,'month',to_char(period,'YYYY-MM'),'currency',b.currency,'closed',false,
  'balances',(SELECT coalesce(jsonb_agg(jsonb_build_object('account',account,'debit',osl_amount(debit,b.currency),
     'credit',osl_amount(credit,b.currency),'net_debit',osl_amount(debit-credit,b.currency)) ORDER BY account COLLATE "C"),'[]')
   FROM (SELECT account,coalesce(sum(amount) FILTER (WHERE side='debit'),0) debit,coalesce(sum(amount) FILTER (WHERE side='credit'),0) credit
    FROM osl_lines WHERE entity=ent AND book=bk AND accounting_date<(period+interval '1 month')::date GROUP BY account) s),
  'open_items',(SELECT coalesce(jsonb_agg(jsonb_build_object('source',l.source,'event_id',l.event_id,'purpose',l.purpose,
     'keys',coalesce(to_jsonb(l.keys),'[]'),'account',l.account,'party',coalesce(l.party,''),'side',l.side,
     'original',osl_amount(l.amount,l.currency),'remaining',osl_amount(l.amount-x.applied,l.currency))
     ORDER BY l.accounting_date,l.source COLLATE "C",l.event_id COLLATE "C",l.ordinal,l.line_no),'[]')
   FROM osl_lines l CROSS JOIN LATERAL (SELECT coalesce(sum(a.amount),0) applied FROM allocations a
    JOIN journal_entries j ON j.id=a.entry_id
    WHERE (a.target_entry_id,a.target_line_no)=(l.entry_id,l.line_no) AND j.accounting_date<(period+interval '1 month')::date) x
   WHERE l.entity=ent AND l.book=bk AND l.accounting_date<(period+interval '1 month')::date AND l.item='open' AND l.amount>x.applied))
 FROM accounting_books b WHERE b.entity=ent AND b.book=bk
$$;

-- The month's journal as CSV, format version 1: comma separated, LF line
-- ends, fields quoted when they hold a quote, comma, line break or start
-- with white space. A different layout needs a new version.
CREATE FUNCTION osl_csv_format() RETURNS integer LANGUAGE sql IMMUTABLE AS $$ SELECT 1 $$;
CREATE FUNCTION osl_csv_field(f text) RETURNS text LANGUAGE sql IMMUTABLE AS $$
 SELECT CASE WHEN f ~ E'[",\r\n]' OR f ~ '^[[:space:]]' THEN '"'||replace(f,'"','""')||'"' ELSE f END
$$;
CREATE FUNCTION osl_journal_csv(ent text, bk text, period date) RETURNS bytea LANGUAGE sql STABLE AS $$
 SELECT convert_to(E'date,source,event_id,purpose,rule,policy_version,account,side,amount,currency,party\n'||
  coalesce(string_agg(x.line||E'\n','' ORDER BY l.accounting_date,l.source COLLATE "C",l.event_id COLLATE "C",l.ordinal,l.line_no),''),'UTF8')
 FROM osl_lines l CROSS JOIN LATERAL (SELECT string_agg(osl_csv_field(f),',' ORDER BY i) line
  FROM unnest(ARRAY[to_char(l.accounting_date,'YYYY-MM-DD'),l.source,l.event_id,l.purpose,l.rule_id,l.policy_version::text,
   l.account,l.side,osl_amount(l.amount,l.currency),l.currency,coalesce(l.party,'')]) WITH ORDINALITY u(f,i)) x
 WHERE l.entity=ent AND l.book=bk AND l.accounting_date>=period AND l.accounting_date<(period+interval '1 month')::date
$$;

-- This same list drives the preflight, the approval gate and confirmation.
CREATE FUNCTION osl_close_blockers(ent text,bk text,period date) RETURNS jsonb LANGUAGE sql STABLE AS $$
 WITH cutoff AS (SELECT (period+interval '1 month')::date AS stop),
 cases(kind,detail) AS (
  SELECT coalesce(p.hold->>'reason',p.status),jsonb_build_object('source',p.source,'event_id',p.event_id,
    'attempt',p.attempt,'status',p.status,'date',p.accounting_date)
   FROM osl_unresolved p,cutoff WHERE p.entity=ent AND p.book=bk AND p.accounting_date<stop
  UNION ALL
  SELECT 'QUARANTINE',jsonb_build_object('source',q.source,'event_id',q.event_id,'digest',q.digest)
   FROM osl_quarantine_scope(ent,bk,period) q LEFT JOIN quarantine_dismissals d USING(entity,source,event_id,digest)
   WHERE d.digest IS NULL
  UNION ALL
  SELECT 'REINSTATEMENT',jsonb_build_object('operation_id',operation_id,'status',status,'date',accounting_date)
   FROM osl_reinstatements,cutoff WHERE entity=ent AND book=bk AND accounting_date<stop AND status IN ('PENDING','APPROVED')
  UNION ALL
  SELECT 'BACKFILL',jsonb_build_object('operation_id',operation_id,'source',source,'event_id',event_id,'date',accounting_date)
   FROM osl_pending_backfill,cutoff WHERE entity=ent AND book=bk AND accounting_date<stop
  UNION ALL
  SELECT 'DEFERRED_RECOGNITION',jsonb_build_object('schedule_id',schedule_id,'purpose',purpose,'item',item,
    'date',due_date,'status',status,'amount',osl_amount(amount,currency),'currency',currency)
   FROM osl_deferrals,cutoff WHERE entity=ent AND book=bk AND due_date<stop AND status IN ('PENDING','MISMATCH')
 )
 SELECT coalesce(jsonb_object_agg(kind,grouped),'{}') FROM (
  SELECT kind,jsonb_build_object('count',count(*),'items',jsonb_agg(detail ORDER BY detail::text COLLATE "C")) AS grouped
  FROM cases GROUP BY kind) groups
$$;

-- What a close approves. The digest covers the identity of every decision to
-- date with its policy version and expected journal, the month-end report,
-- unresolved processing in the month with attempts, the policy versions in
-- force, the reconciliation results and the exported journal, so a change
-- in any of them is detected even when the counts stay the same.
CREATE FUNCTION osl_close_material(ent text, bk text, period date,
 OUT summary jsonb, OUT report jsonb, OUT journal_csv bytea, OUT in_order boolean, OUT reconciled boolean)
LANGUAGE plpgsql STABLE AS $$
DECLARE
 next date := (period+interval '1 month')::date;
 blockers jsonb; schedules jsonb; requests jsonb; conflicts jsonb; decisions jsonb; policies jsonb; mismatch boolean;
 n bigint; no_posting bigint; held bigint; failed bigint; cur text; debit numeric; credit numeric;
BEGIN
 in_order := osl_can_close(ent,bk,period);
 SELECT count(*),count(*) FILTER (WHERE d.outcome='NO_POSTING_REQUIRED'),
  coalesce(bool_or(d.accounting_date>=period AND NOT osl_decision_matches(d.entity,d.book,d.source,d.event_id)),false),
  coalesce(jsonb_agg(jsonb_build_array(d.source,d.event_id,d.attempt,d.policy_version,p.digest,
   encode(sha256(convert_to(d.plan::text,'UTF8')),'hex')) ORDER BY d.source COLLATE "C",d.event_id COLLATE "C"),'[]')
 INTO n,no_posting,mismatch,decisions
 FROM accounting_decisions d JOIN accounting_policies p ON (p.entity,p.book,p.version)=(d.entity,d.book,d.policy_version)
 WHERE d.entity=ent AND d.book=bk AND d.accounting_date<next;
 SELECT count(*) FILTER (WHERE status IN ('HELD','WAITING_DEPENDENCY')),count(*) FILTER (WHERE status='FAILED')
 INTO held,failed
 FROM osl_unresolved WHERE entity=ent AND book=bk AND accounting_date<next;
 SELECT coalesce(jsonb_agg(jsonb_build_array(version,digest) ORDER BY version),'[]') INTO policies
 FROM accounting_policies WHERE entity=ent AND book=bk AND effective_from<next;
 SELECT b.currency,coalesce(sum(l.amount) FILTER (WHERE l.side='debit'),0),coalesce(sum(l.amount) FILTER (WHERE l.side='credit'),0)
 INTO cur,debit,credit
 FROM accounting_books b LEFT JOIN osl_lines l ON (l.entity,l.book)=(b.entity,b.book) AND l.accounting_date>=period AND l.accounting_date<next
 WHERE b.entity=ent AND b.book=bk GROUP BY b.currency;
 SELECT coalesce(jsonb_agg(jsonb_build_array(q.source,q.event_id,q.digest,d.reviewer,d.reason,d.decided_by,d.decided_at AT TIME ZONE 'UTC')
    ORDER BY q.source COLLATE "C",q.event_id COLLATE "C",q.digest COLLATE "C"),'[]')
 INTO conflicts FROM osl_quarantine_scope(ent,bk,period) q
 LEFT JOIN quarantine_dismissals d USING(entity,source,event_id,digest);
 SELECT jsonb_agg(jsonb_build_array(operation_id,digest,status,withdrawal_reviewer,withdrawal_reason,withdrawn_by,withdrawn_at AT TIME ZONE 'UTC')
   ORDER BY operation_id COLLATE "C") INTO requests
 FROM osl_reinstatements WHERE entity=ent AND book=bk AND accounting_date<next;
 SELECT jsonb_agg(jsonb_build_array(schedule_id,due_date,purpose,item,amount,status,prior_status,recognition_id,source,event_id,
  reviewer,reason,decided_by,decided_at AT TIME ZONE 'UTC') ORDER BY schedule_id COLLATE "C") INTO schedules
 FROM osl_deferrals WHERE entity=ent AND book=bk AND due_date<next;
 blockers:=osl_close_blockers(ent,bk,period);
 reconciled := blockers='{}' AND NOT mismatch AND debit=credit;
 report := osl_month_report(ent,bk,period);
 journal_csv := osl_journal_csv(ent,bk,period);
 summary := jsonb_build_object('first_period',(SELECT to_char(first_period,'YYYY-MM') FROM accounting_books WHERE entity=ent AND book=bk),
  'blockers',blockers,'decisions_to_date',n,'no_posting_to_date',no_posting,'held_in_period',held,'failed_in_period',failed,
  'currency',cur,'debit',osl_amount(debit,cur),'credit',osl_amount(credit,cur),'open_items',jsonb_array_length(report->'open_items'));
 summary := summary||jsonb_build_object('digest',encode(sha256(convert_to(jsonb_build_array(summary,in_order,reconciled,
  decisions,conflicts,requests,schedules,policies,
  (SELECT jsonb_agg(jsonb_build_array(a.operation_id,a.attempt,a.reason,a.reviewer,a.approved_by,a.version,to_char(a.posting_date,'YYYY-MM-DD')) ORDER BY a.operation_id COLLATE "C")
   FROM event_resolutions a JOIN event_processing p USING (entity,book,source,event_id,attempt)
   WHERE a.entity=ent AND a.book=bk AND p.accounting_date<next),report,osl_csv_format())::text,'UTF8')||journal_csv),'hex'));
END $$;

-- Prepares a close run under the entity lock and returns whether the month
-- is already closed. Earlier runs of the month left without a result are
-- settled first: approved ones are confirmed, the others expire.
CREATE FUNCTION osl_prepare_close(run text, ent text, bk text, month date, deadline timestamptz DEFAULT NULL) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE r close_reviews; m record;
BEGIN
 IF run !~ '^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$' OR month<>date_trunc('month',month)::date THEN
  RAISE EXCEPTION 'invalid close run % for %', run, month USING ERRCODE='22023';
 END IF;
 PERFORM FROM accounting_books WHERE entity=ent AND book=bk;
 IF NOT FOUND THEN RAISE EXCEPTION 'unknown book %/%', ent, bk USING ERRCODE='P0002'; END IF;
 PERFORM osl_lock_entity(ent);
 SELECT * INTO r FROM close_reviews WHERE run_id=run;
 IF FOUND AND (r.entity,r.book,r.period)<>(ent,bk,month) THEN
  RAISE EXCEPTION 'close run % belongs to another month', run USING ERRCODE='22023';
 END IF;
 IF FOUND OR EXISTS (SELECT FROM accounting_closes c WHERE (c.entity,c.book,c.period)=(ent,bk,month)) THEN
  RETURN EXISTS (SELECT FROM accounting_closes c WHERE (c.entity,c.book,c.period)=(ent,bk,month));
 END IF;
 FOR r IN SELECT * FROM close_reviews c WHERE (c.entity,c.book,c.period)=(ent,bk,month)
  AND NOT EXISTS (SELECT FROM close_results x WHERE x.run_id=c.run_id) ORDER BY c.requested_at,c.run_id LOOP
  IF EXISTS (SELECT FROM close_approvals a WHERE a.run_id=r.run_id) THEN
   IF osl_confirm_close(r.run_id)='CLOSED' THEN RETURN true; END IF;
  ELSE
   INSERT INTO close_results(run_id,outcome) VALUES (r.run_id,'EXPIRED');
  END IF;
 END LOOP;
 m := osl_close_material(ent,bk,month);
 IF NOT m.in_order THEN
  RAISE EXCEPTION 'close months in sequence from the first activity' USING ERRCODE='OSL01';
 END IF;
 IF m.summary->'blockers' ? 'QUARANTINE' THEN
  RAISE EXCEPTION 'unresolved conflicting events' USING ERRCODE='OSL05';
 END IF;
 IF m.summary->'blockers' ? 'REINSTATEMENT' THEN
  RAISE EXCEPTION 'pending reinstatement' USING ERRCODE='OSL08';
 END IF;
 IF m.summary->'blockers' ? 'DEFERRED_RECOGNITION' THEN
  RAISE EXCEPTION 'due deferred recognitions' USING ERRCODE='OSL11';
 END IF;
 IF m.summary->'blockers'<>'{}' THEN
  RAISE EXCEPTION 'unresolved events' USING ERRCODE='OSL10';
 END IF;
 IF NOT m.reconciled THEN
  RAISE EXCEPTION 'journal coverage or balance mismatch' USING ERRCODE='OSL02';
 END IF;
 INSERT INTO close_reviews(run_id,entity,book,period,summary,digest,requested_by,expires_at)
 VALUES (run,ent,bk,month,m.summary-'digest',m.summary->>'digest',session_user,least(deadline,clock_timestamp()+interval '168 hours'));
 RETURN false;
END $$;

-- The approver's decision on the review it saw. Repeating the same decision
-- returns it again; a different one, a different digest or a run that
-- already has a result is refused.
CREATE FUNCTION osl_decide_close(run text, reviewed text, approve boolean, reviewer text) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE r close_reviews; a close_approvals;
BEGIN
 SELECT * INTO r FROM close_reviews WHERE run_id=run;
 IF NOT FOUND THEN RAISE EXCEPTION 'unknown close run %', run USING ERRCODE='P0002'; END IF;
 PERFORM osl_lock_entity(r.entity);
 IF reviewed IS DISTINCT FROM r.digest THEN
  RAISE EXCEPTION 'the digest differs from the review of run %', run USING ERRCODE='OSL03';
 END IF;
 SELECT * INTO a FROM close_approvals WHERE run_id=run;
 IF FOUND THEN
  IF a.approve<>approve THEN RAISE EXCEPTION 'run % was already decided', run USING ERRCODE='OSL04'; END IF;
 ELSIF clock_timestamp()>=r.expires_at OR EXISTS (SELECT FROM close_results WHERE run_id=run) THEN
  RAISE EXCEPTION 'run % is no longer pending', run USING ERRCODE='OSL04';
 ELSE
  INSERT INTO close_approvals(run_id,digest,approve,reviewer,decided_by) VALUES (run,reviewed,approve,reviewer,session_user);
 END IF;
 RETURN CASE WHEN approve THEN 'APPROVED' ELSE 'REJECTED' END;
END $$;

-- Confirms an approved run once. The digest is computed again under the
-- entity lock; only the approved digest closes the month, with the
-- snapshot and journal export of that same computation. Later calls
-- return the recorded result.
CREATE FUNCTION osl_confirm_close(run text) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE r close_reviews; a close_approvals; m record; outcome text; current_digest text;
BEGIN
 SELECT * INTO r FROM close_reviews WHERE run_id=run;
 IF NOT FOUND THEN RAISE EXCEPTION 'unknown close run %', run USING ERRCODE='P0002'; END IF;
 PERFORM osl_lock_entity(r.entity);
 SELECT x.outcome INTO outcome FROM close_results x WHERE x.run_id=run;
 IF FOUND THEN RETURN outcome; END IF;
 SELECT * INTO a FROM close_approvals WHERE run_id=run;
 IF NOT FOUND THEN
  IF clock_timestamp()<r.expires_at THEN RETURN 'PENDING'; END IF;
  INSERT INTO close_results(run_id,outcome) VALUES(run,'EXPIRED');
  RETURN 'EXPIRED';
 END IF;
 outcome := 'REJECTED';
 IF a.approve THEN
  m := osl_close_material(r.entity,r.book,r.period);
  current_digest := m.summary->>'digest';
  outcome := 'STALE';
  IF m.in_order AND m.reconciled AND current_digest=a.digest
   AND NOT EXISTS (SELECT FROM accounting_closes c WHERE (c.entity,c.book,c.period)=(r.entity,r.book,r.period)) THEN
   INSERT INTO accounting_closes(entity,book,period,closed_by) VALUES (r.entity,r.book,r.period,session_user);
   INSERT INTO accounting_snapshots(entity,book,period,report,journal_csv,csv_format)
   VALUES (r.entity,r.book,r.period,m.report||'{"closed":true}',m.journal_csv,osl_csv_format());
   outcome := 'CLOSED';
  END IF;
 END IF;
 INSERT INTO close_results(run_id,outcome,digest) VALUES (run,outcome,current_digest);
 RETURN outcome;
END $$;

DO $$
DECLARE f regprocedure; t regclass;
BEGIN
 -- Pin every function to this schema's search path (pg_catalog first,
 -- pg_temp last), including trigger functions running as osl_app. Only the
 -- core's own objects: the schema may hold others.
 FOR f IN SELECT p.oid::regprocedure FROM pg_proc p
  WHERE p.pronamespace=current_schema()::regnamespace AND p.proowner=current_user::regrole LOOP
  EXECUTE format('ALTER FUNCTION %s SET search_path FROM CURRENT', f);
 END LOOP;
 FOR t IN SELECT c.oid::regclass FROM pg_class c
  WHERE c.relnamespace=current_schema()::regnamespace AND c.relowner=current_user::regrole AND c.relkind IN ('r','v') LOOP
  EXECUTE format('GRANT SELECT ON %s TO osl_app', t);
 END LOOP;
 FOR t IN SELECT c.oid::regclass FROM pg_class c
  WHERE c.relnamespace=current_schema()::regnamespace AND c.relowner=current_user::regrole AND c.relkind='S' LOOP
  EXECUTE format('GRANT USAGE ON SEQUENCE %s TO osl_app', t);
 END LOOP;
 EXECUTE 'REVOKE EXECUTE ON FUNCTION osl_lock_entity(text), osl_prepare_close(text,text,text,date,timestamptz),
  osl_decide_close(text,text,boolean,text), osl_confirm_close(text) FROM PUBLIC';
 EXECUTE 'GRANT EXECUTE ON FUNCTION osl_lock_entity(text), osl_prepare_close(text,text,text,date,timestamptz), osl_confirm_close(text) TO osl_app';
 EXECUTE 'GRANT EXECUTE ON FUNCTION osl_decide_close(text,text,boolean,text) TO osl_approver';
 EXECUTE 'REVOKE EXECUTE ON FUNCTION osl_dismiss_conflict(text,text,text,text,text,text) FROM PUBLIC';
 EXECUTE 'GRANT EXECUTE ON FUNCTION osl_dismiss_conflict(text,text,text,text,text,text) TO osl_approver';
 EXECUTE 'REVOKE EXECUTE ON FUNCTION osl_decide_reinstatement(text,text,text,text,boolean) FROM PUBLIC';
 EXECUTE 'GRANT EXECUTE ON FUNCTION osl_decide_reinstatement(text,text,text,text,boolean) TO osl_approver';
 EXECUTE 'REVOKE EXECUTE ON FUNCTION osl_withdraw_reinstatement(text,text,text,text,text) FROM PUBLIC';
 EXECUTE 'GRANT EXECUTE ON FUNCTION osl_withdraw_reinstatement(text,text,text,text,text) TO osl_approver';
 EXECUTE 'REVOKE EXECUTE ON FUNCTION osl_resolve(text,text,text,text,integer,text,date,bigint,text,text) FROM PUBLIC';
 EXECUTE 'GRANT EXECUTE ON FUNCTION osl_resolve(text,text,text,text,integer,text,date,bigint,text,text) TO osl_approver';
 EXECUTE 'REVOKE EXECUTE ON FUNCTION osl_dismiss_deferral(text,text,text,text,text) FROM PUBLIC';
 EXECUTE 'GRANT EXECUTE ON FUNCTION osl_dismiss_deferral(text,text,text,text,text) TO osl_approver';
 EXECUTE 'GRANT INSERT(entity,book,schedule_id,due_date,purpose,item,amount) ON deferrals TO osl_app';
 EXECUTE 'GRANT INSERT ON backfill_requests, reinstatement_requests, event_quarantine, event_types, accounting_entities, accounting_books, accounting_policies, accounting_events, event_references,
  event_processing, accounting_decisions, accounting_recognitions, recognition_coverage, journal_entries, journal_lines,
  allocations, counterparties, counterparty_roles, counterparty_refs TO osl_app';
 EXECUTE 'GRANT SELECT ON close_reviews, close_approvals, close_results TO osl_approver';
END $$;
