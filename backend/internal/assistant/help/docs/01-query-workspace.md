---
id: help-query-access
title: Query Workspace & Ephemeral Query Sessions
source_ref: docs/features/06-query-prd.md
route_path: /query
admin_only: false
keywords: query, select, workspace, cursor, export, session, read-only, grant, request, timeout, page, limit, rows, xlsx, explain, schema, autocomplete, metadata, sse, events/stream, real-time, 5000, 21600, 30000, 300000, 4001, 4002, 4003, 4004, 4005, 4006, 4007, 4008, 4009, 4010, 4011
summary: In Query Workspace (/query), request or use an active query session (query_access) to run read-only SELECT batches (up to 16 statements, plus plain EXPLAIN SELECT / EXPLAIN WITH ... SELECT for estimated plans on MySQL and PostgreSQL) with 1 to 5,000 rows per page, 6-hour cursor TTL, 30,000 ms default timeout, and client-side XLSX export when permitted.
---

## Steps
- Open `/query`, select an authorized `query_access` flow and target datasource/schema, or submit a Query Access Request if you do not have an active session yet.
- Enter one or more semicolon-separated read-only statements (`SELECT`, `WITH ... SELECT`, or plain `EXPLAIN SELECT` / `EXPLAIN WITH ... SELECT` on MySQL or PostgreSQL datasources; up to `16` statements per batch) in the editor and click Run (up to `5,000` rows per page, `30,000 ms` default timeout).
- Browse paginated results via the `6-hour` (`21,600 seconds`) streaming cursor, or export to `XLSX` in the browser when `can_export` is granted.

## Detailed Guide
- **Access & Query Permission Request (`/query`)**:
  - Querying a datasource requires an active **Query Session** or **Query Grant** authorized through a `query_access` flow (`/admin/flows`) granted to your Permission Group (`/admin/permission-groups`).
  - If you do not have access yet, click **Request Query Access** in `/query`, select the query flow and target datasource, choose the requested duration and whether **Export Permission (`can_export`)** is needed, and fill in the reason. Once approved in `/approvals` (or auto-approved if `approval_required = false`), your time-bounded session becomes active immediately.
- **Allowed SQL Statements (Strictly Read-Only)**:
  - **Supported on MySQL & PostgreSQL**: `SELECT`, read-only `WITH ... SELECT` (CTEs), and plain `EXPLAIN SELECT ...` / `EXPLAIN WITH ... SELECT ...` for estimated execution plans (MySQL tabular plan columns and PostgreSQL `QUERY PLAN` output are validated at runtime and not value-masked), including semicolon-separated batches of up to **`16` statements** (validated individually; final statement's result set is returned).
  - **Rejected (`4007 QUERY_ONLY_SINGLE_SELECT`)**: `EXPLAIN ANALYZE` / `EXPLAIN ANALYSE`, MySQL `EXPLAIN FORMAT=JSON|TREE|TRADITIONAL`, `EXPLAIN FOR CONNECTION`/`FOR SCHEMA`, PostgreSQL `EXPLAIN (...)` option lists, `EXPLAIN <table>`, `EXPLAIN` on DML, `SHOW`, `DESCRIBE` / `DESC`, locking reads (`SELECT ... FOR UPDATE`, `LOCK IN SHARE MODE`), DML (`INSERT`, `UPDATE`, `DELETE`), DDL (`CREATE`, `ALTER`, `DROP`, `TRUNCATE`), and batches exceeding `16` statements. Data or schema changes must be submitted via Change Orders in `/changes/new` (`/orders/new`).
- **Exact Limits (Pagination, Rows, Cursor TTL & Timeout)**:
  - **Rows per page (`page_size`)**: `1` to **`5,000` rows per page**.
  - **Maximum online query result rows (`max_result_rows`)**: Configurable in `/admin/settings/query` (`1..100,000` rows, default **`1,000` rows**); once reached, the online query stops reading and immediately releases the database connection, while streaming exports remain unbounded (`unlimited_by_product`).
  - **Pagination cursor lifetime (`cursor_ttl`)**: **`6 hours` (`21,600 seconds`)**, bound to the current user with HMAC signature verification (`1009` / `4010` when expired or invalid).
  - **Default statement timeout**: **`30,000 ms` (`30 seconds`)**, configurable by administrators in `/admin/settings/query` (`1..300,000 ms`; returns `4009 QUERY_TIMEOUT` when exceeded).
- **Client-Side Streaming Data Export (`XLSX`)**:
  - Supported format: **`XLSX`**, generated incrementally in the browser from server cursor pages (`purpose=export`) without creating server-side export files.
  - Every page fetch re-verifies live `can_export` authorization on your active grant/session (`4003 QUERY_EXPORT_NOT_GRANTED` if export permission is not granted).
- **Schema Browser & Editor Productivity**:
  - The left sidebar lets you switch authorized datasources and schemas, inspect table columns, primary/unique keys, and indexes, and use schema-aware SQL autocomplete.
- **Real-Time Session & Grant Updates (`GET /api/v4/events/stream`)**:
  - Authenticated sessions maintain a single shared Server-Sent Events (SSE) subscription on `GET /api/v4/events/stream` (`Accept: text/event-stream`, returning `{"status":"ready","transport":"sse"}` for JSON handshake requests, with 25-second `: keepalive` pings).
  - When an active grant or session is revoked, relinquished, closed, or expired, the workspace receives the participant-scoped metadata event (`{id, type, subject, aggregate_id, state, occurred_at}`) immediately and locks the editor without polling.
