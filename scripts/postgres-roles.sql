-- Development logins for the roles of the accounting core (ADR 0007).
-- `opensubledger init` runs as the database superuser and makes osl_owner
-- own the schema; the CLI and the worker log in as osl_app, approvals as
-- osl_approver.
CREATE ROLE osl_owner NOLOGIN;
CREATE ROLE osl_app LOGIN PASSWORD 'localdev';
CREATE ROLE osl_approver LOGIN PASSWORD 'localdev';
