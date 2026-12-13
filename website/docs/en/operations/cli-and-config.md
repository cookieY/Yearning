# CLI Commands & Environment Reference

Yearning v4 ships as a single `yearning` binary with strict configuration precedence:

`built-in defaults < YAML config (--config) < YEARNING_* environment variables`

## Subcommands

| Command | Purpose | Key Flags |
| :--- | :--- | :--- |
| `yearning serve` | Run control plane HTTP server, scheduler, SSE hub, and embedded Web UI | `--config`, `--listen`, `--bootstrap-admin-password-file`, `--migration-mode` |
| `yearning migrate` | Run PostgreSQL schema migrations and v3 -> v4 data cutover | `preflight` / `dry-run` / `apply` / `verify`, `--config`, `--run-id`, `--migrations-dir`, `--catalog`, `--report-dir` |
| `yearning reset-admin-password` | Reset locked built-in `admin` password out-of-band (also `--reset-admin-password`) | `--config` |
| `yearning mock` | Contract-driven mock server with zero external dependencies | Uses `api/openapi/yearning-v4.yaml` |
| `yearning version` | Print build version, commit, OS/arch, and Go version | None |

## Key `YEARNING_*` Environment Variables

| Variable | Description |
| :--- | :--- |
| `YEARNING_ENVIRONMENT` | Runtime mode (`development` or `production`; required for non-loopback listen) |
| `YEARNING_SERVER_LISTEN_ADDRESS` | Listen address (default `127.0.0.1:8080`, container `0.0.0.0:8080`) |
| `YEARNING_TRUSTED_PROXIES` | Comma-separated trusted reverse proxy IPs / CIDRs |
| `YEARNING_DATABASE_HOST` / `PORT` / `USER` / `PASSWORD` / `DBNAME` | PostgreSQL metadata database connection settings |
| `YEARNING_DATABASE_SSLMODE` / `SSLROOTCERT` | TLS verification mode (`verify-full` recommended) and CA file path |
| `YEARNING_RETENTION_DATABASE_DSN` | **Required in production**: dedicated `yearning_retention` role DSN |
| `YEARNING_KEY_PROVIDER_KIND` / `PATH` | AEAD keyring provider (`file`) and path to `keyring.json` |
| `YEARNING_SESSION_COOKIE_NAME` / `SECURE` | Session cookie name (`yearning_session`) and HTTPS `Secure` flag |
| `YEARNING_LOGGING_LEVEL` / `FORMAT` | Structured logging level (`info`) and format (`json` / `console`) |
| `YEARNING_OBSERVABILITY_SERVICE_NAME` / `DEPLOYMENT_ID` / `INSTANCE_ID` | Service telemetry identifiers |
| `YEARNING_SCHEMA_MIGRATIONS_DIR` | Migration directory validated by `exact_schema_version` readiness probe |
| `YEARNING_OUTBOUND_ALLOWED_HOSTS` | Comma-separated plain DNS hostnames (`outbound.allowed_hosts`) allowlisted for outbound SSRF relaxation; relaxes RFC 2544 `198.18.0.0/15` (including NAT64-wrapped) only while keeping cloud metadata, loopback, other reserved ranges, and SelfGuard unconditionally blocked |
| `YEARNING_OUTBOUND_ALLOW_LOOPBACK_DATASOURCE` | Allow `datasource` and `osc` targets on loopback addresses (`outbound.allow_loopback_datasource`, default `false`) without relaxing AI, notification, OIDC, or LDAP egress |
| `YEARNING_OUTBOUND_RELEASE_FEED_PROXY` | Dedicated `http://` or `https://` egress proxy URL used exclusively by `release_feed` (`outbound.release_feed_proxy`) |
| `YEARNING_ALLOW_LOOPBACK_TARGETS` | Dev-only loopback target override (rejected at startup in `production`) |

## Outbound SSRF Host Allowlist

If internal AI gateways, OIDC/LDAP, or webhook endpoints sit behind an enterprise ZTNA/proxy hostname resolving to RFC 2544 `198.18.0.0/15`, allowlist the exact hostname via environment variable or `config.yaml`:

```bash
export YEARNING_OUTBOUND_ALLOWED_HOSTS="gateway.corp.example,llm-proxy.corp.example"
```

```yaml
outbound:
  allowed_hosts:
    - gateway.corp.example
    - llm-proxy.corp.example
  allow_loopback_datasource: false
  release_feed_proxy: ""
```

Security invariant: only plain DNS hostnames are accepted (IP literals, `*` wildcards, ports, and URLs are rejected by startup validation and runtime `addrguard`). Allowlisted hostnames only relax `198.18.0.0/15` (and NAT64-wrapped equivalent); cloud metadata (`169.254.0.0/16`, `100.100.100.200`, IMDSv6), loopback, other reserved ranges, and SelfGuard remain unconditionally denied.
