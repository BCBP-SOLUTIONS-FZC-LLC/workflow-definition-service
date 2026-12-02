#!/usr/bin/env bash
# Enforces the Enterprise Platform Database Access Standard: every database connection, setting and
# operation in this service goes through platform-pgcommon.
#
# It complements golangci-lint's depguard and forbidigo rules (.golangci.yml) with a plain source scan,
# so the enforcement survives a linter upgrade that changes how a rule resolves a qualified identifier.
#
# Rules:
#   1. No database/sql, lib/pq, sqlx or pgx/stdlib import in production code: pools and queries go
#      through pgcommon and pgx only.
#   2. No pgxpool.New / NewWithConfig / Connect / ParseConfig and no pgx.Connect / ConnectConfig /
#      ParseConfig call: connections are built by pgcommon.NewPool.
#   3. pgcommon.NewPool is called only by the composition root that owns the pools.
#   4. No pgcommon.Config{...} struct literal: every pool's config starts from pgcommon.ConfigFromEnv.
#   5. pgcommon.RunInTx / RunInTxWithRetryOpts is called only inside the postgres adapter, the one
#      transaction seam (Transactor and the per-call helpers).
#   6. migrate.Runner (schema migration) is built only in cmd/server/migrate.go.
#
# Scope: cmd/ and internal/, production Go files. Tests are excluded (an integration test legitimately
# uses pgx types), and so is the sqlc-generated internal/adapter/outbound/postgres/db/.
set -euo pipefail

python3 - <<'PYEOF'
import re
import sys
from pathlib import Path

ROOTS = ["cmd", "internal"]
GENERATED = "internal/adapter/outbound/postgres/db/"
errors = []


def production_files():
    for root in ROOTS:
        for path in sorted(Path(root).rglob("*.go")):
            posix = path.as_posix()
            if posix.endswith("_test.go") or posix.startswith(GENERATED):
                continue
            yield posix, path.read_text(encoding="utf-8")


def scan(pattern, message, allowed=()):
    regex = re.compile(pattern)
    for posix, text in production_files():
        if posix in allowed or any(posix.startswith(a) for a in allowed if a.endswith("/")):
            continue
        for number, line in enumerate(text.splitlines(), 1):
            if line.strip().startswith("//"):
                continue
            if regex.search(line):
                errors.append(f"{posix}:{number}: {message}")


scan(r'"(database/sql|github\.com/lib/pq|github\.com/jmoiron/sqlx|github\.com/jackc/pgx/v5/stdlib)"',
     "forbidden database driver import; database access goes through platform-pgcommon and pgx only")
scan(r'\bpgxpool\.(New|NewWithConfig|Connect|ParseConfig)\s*\(|\bpgx\.(Connect|ConnectConfig|ParseConfig)\s*\(',
     "direct pool or connection construction; build pools with pgcommon.NewPool")
scan(r'\bpgcommon\.NewPool\s*\(',
     "pgcommon.NewPool outside a composition root that owns a pool",
     allowed=("cmd/server/infra.go",))
scan(r'\bpgcommon\.Config\{',
     "pgcommon.Config literal; start every pool's config from pgcommon.ConfigFromEnv")
scan(r'\bpgcommon\.RunInTx(WithRetryOpts|WithRetry)?\s*\(',
     "pgcommon transaction helper outside the postgres adapter",
     allowed=("internal/adapter/outbound/postgres/",))
scan(r'\bmigrate\.Runner\s*\{',
     "schema migration runner outside cmd/server/migrate.go",
     allowed=("cmd/server/migrate.go",))

if errors:
    for e in errors:
        print(f"::error::{e}")
    print(f"\n{len(errors)} violation(s). See .github/scripts/check-database-access.sh for the rules.")
    sys.exit(1)

print("  ok  database access: pools only through pgcommon.NewPool and pgcommon.ConfigFromEnv, no other driver, "
      "transactions only through the postgres adapter")
PYEOF
