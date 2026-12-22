# Security policy

OpenSubledger is an early developer preview and is not ready for production. Only the latest commit on `main` receives fixes.

## Reporting a vulnerability

Do not open a public issue. Use [private vulnerability reporting](https://github.com/6igtree/opensubledger/security/advisories/new) on GitHub, in English or Japanese. Include the version or commit, the steps to reproduce it and the impact. Use synthetic data.

If that form is unavailable, open an issue that only asks for a private contact, with no details of the vulnerability.

Ways to change posted records, bypass a period lock, approve a close without the approver role or recognize something twice are in scope.

## Known limits

These are documented and do not need a private report:

- The review screens and the Temporal development server have no authentication. Compose publishes them on `127.0.0.1` only.
- Compose uses development passwords, and the review screen connects as the database administrator.
- Reviewer IDs are self-reported.
- A database superuser can bypass every check.
