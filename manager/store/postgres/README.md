# PostgreSQL Storage Implementation

This package provides a PostgreSQL implementation of the MaEVE CSMS storage interfaces, offering a production-ready, open-source, self-hostable database option as an alternative to Firestore.

## Features

- ✅ Complete implementation of `store.Engine` interface
- ✅ Type-safe SQL queries via [sqlc](https://sqlc.dev/)
- ✅ High-performance [pgx/v5](https://github.com/jackc/pgx) driver
- ✅ Database migrations with [golang-migrate](https://github.com/golang-migrate/migrate)
- ✅ Connection pooling for optimal performance
- ✅ JSONB support for flexible schema (settings, meter values)

## Prerequisites

- **PostgreSQL 13+** (tested with PostgreSQL 15)
- **Go 1.26+**
- **golang-migrate CLI** (for running migrations)
- **sqlc CLI** (only needed for development/regenerating queries)

### Install Development Tools

```bash
# Install sqlc (for query generation)
go install github.com/sqlc-dev/sqlc/cmd/sqlc@latest

# Install golang-migrate (for migrations)
go install -tags 'postgres' github.com/golang-migrate/migrate/v4/cmd/migrate@latest

# Verify installations
sqlc version
migrate -version
```

## Database Setup

### 1. Create Database and User

```sql
-- Connect to PostgreSQL as superuser
psql -U postgres

-- Create database
CREATE DATABASE maeve_csms;

-- Create user
CREATE USER maeve WITH PASSWORD 'your_secure_password';

-- Grant privileges
GRANT ALL PRIVILEGES ON DATABASE maeve_csms TO maeve;

-- Connect to the new database
\c maeve_csms

-- Grant schema privileges (PostgreSQL 15+)
GRANT ALL ON SCHEMA public TO maeve;
```

### 2. Run Migrations

```bash
# Set connection string
export DATABASE_URL="postgres://maeve:your_secure_password@localhost:5432/maeve_csms?sslmode=disable"

# Run migrations
cd ~/Projects/Personal/Go/maeve-csms/manager
make postgres-migrate-up

# To rollback (if needed)
make postgres-migrate-down
```

**Manual migration (without Make):**

```bash
migrate -path store/postgres/migrations -database "$DATABASE_URL" up
```

## Configuration

### Manager Configuration

Add to your `config/manager/config.toml`:

```toml
[storage]
type = "postgres"

[storage.postgres]
host = "localhost"
port = 5432
database = "maeve_csms"
user = "maeve"
password = "your_secure_password"
ssl_mode = "disable"  # Use "require" or "verify-full" in production
```

### Environment Variables (Alternative)

You can also use environment variables:

```bash
export STORAGE_TYPE="postgres"
export STORAGE_POSTGRES_HOST="localhost"
export STORAGE_POSTGRES_PORT="5432"
export STORAGE_POSTGRES_DATABASE="maeve_csms"
export STORAGE_POSTGRES_USER="maeve"
export STORAGE_POSTGRES_PASSWORD="your_secure_password"
export STORAGE_POSTGRES_SSL_MODE="disable"
```

### SSL Modes

| Mode | Description |
|------|-------------|
| `disable` | No SSL (development only) |
| `require` | SSL required, no verification |
| `verify-ca` | SSL required, verify CA |
| `verify-full` | SSL required, verify CA and hostname |

**⚠️ Production:** Always use `require`, `verify-ca`, or `verify-full` in production.

## Connection Pooling

The PostgreSQL store uses pgxpool for connection pooling with the following defaults:

- **Max Connections:** 25
- **Min Connections:** 5
- **Connection Timeout:** 30s
- **Idle Timeout:** 10m

These can be tuned via the connection string:

```go
connStr := "postgres://user:pass@host:5432/db?sslmode=disable&pool_max_conns=50&pool_min_conns=10"
```

## Development

### Directory Structure

```
store/postgres/
├── migrations/           # SQL migration files
│   ├── 000001_create_tokens_table.up.sql
│   ├── 000001_create_tokens_table.down.sql
│   ├── 000002_create_charge_stations.up.sql
│   ├── 000002_create_charge_stations.down.sql
│   └── ...
├── queries/             # SQL query files for sqlc
│   ├── tokens.sql
│   ├── charge_stations.sql
│   ├── transactions.sql
│   ├── certificates.sql
│   ├── ocpi.sql
│   └── locations.sql
├── sqlc.yaml           # sqlc configuration
├── db.go               # Generated sqlc code
├── models.go           # Generated sqlc models
├── querier.go          # Generated sqlc interface
├── store.go            # Store implementation
├── tokens.go           # TokenStore implementation
├── charge_stations.go  # Charge station stores
├── transactions.go     # TransactionStore implementation
├── certificates.go     # CertificateStore implementation
├── ocpi.go            # OcpiStore implementation
├── locations.go       # LocationStore implementation
└── *_test.go          # Tests
```

### Regenerate sqlc Code

After modifying SQL queries or schema:

```bash
cd ~/Projects/Personal/Go/maeve-csms/manager
make postgres-generate

# Or directly:
cd store/postgres
sqlc generate
```

### Create New Migration

```bash
cd ~/Projects/Personal/Go/maeve-csms/manager/store/postgres

# Create a new migration
migrate create -ext sql -dir migrations -seq add_new_feature

# This creates:
# migrations/NNNNNN_add_new_feature.up.sql
# migrations/NNNNNN_add_new_feature.down.sql
```

### Run Tests

```bash
cd ~/Projects/Personal/Go/maeve-csms/manager
make postgres-test

# With coverage:
go test -v -cover ./store/postgres/...

# With race detection:
go test -v -race ./store/postgres/...
```

Tests use [testcontainers-go](https://github.com/testcontainers/testcontainers-go) to spin up a PostgreSQL container automatically.

## Performance Considerations

### Indexes

The schema includes indexes for common query patterns:

- **Tokens:** `uid`, `contract_id`, `valid`, `cache_mode`
- **Charge Stations:** `charge_station_id`
- **Transactions:** `charge_station_id`, `token_uid`, `start_timestamp`, `stop_timestamp`
- **Meter Values:** `transaction_id`, `timestamp`

### JSONB Columns

Settings and meter values are stored as JSONB for flexibility:

- Efficient storage and querying
- GIN indexes available if needed
- Supports partial updates

### Connection Pooling

Tune pool settings based on your workload:

```toml
# For high-traffic deployments
[storage.postgres]
# ... other settings ...
connection_string = "postgres://...?pool_max_conns=100&pool_min_conns=20"
```

### Partitioning

The OCPP message log, `ocpp_message_log`, is partitioned by range of its timestamp, one
UTC day per partition, named `ocpp_message_log_pYYYYMMDD`. There is no default
partition. The store manages the partitions itself (`message_log_partitions.go`), not the
migrations: it creates a missing day (a table made `LIKE` the parent, then attached, which
does not block the writes and the reads of the log), and the prune detaches the old days
`CONCURRENTLY` and drops them. This needs PostgreSQL 14 or later. The job
`message-log-maintenance` keeps the days ahead and the retention; see
[the configuration](../../config/README.md#the-message-log). Do not create or detach these
partitions by hand: a table of a day that is not a partition stops the creation of that
day with an error until it is dropped or attached again.

The status history, `connector_status_history`, is not partitioned: it gets a row for each
change of a status or of a connection, far fewer than the message log gets frames. The
daily job `status-history-prune` deletes the rows older than the retention with a plain
`DELETE` that uses the index on `effective_at`; see
[the configuration](../../config/README.md#the-status-history).

The presence ledger, `connector_presence_days`, is not partitioned either: it has one row
for each connector of an org and UTC day on which the connector was present, which a
sighting of its charge station inserts or widens (`first_seen` the earliest time,
`last_seen` the latest) with one upsert. Its checks keep the times of a row within the
day of the row. The index on `(day, org_id)` serves the read of a day of an org and the
hourly job `presence-prune`, which deletes the days older than the retention; the rows of
one org are deleted through the primary key. See
[the configuration](../../config/README.md#the-presence-ledger).

For large deployments, consider partitioning the `transactions` table by date as well:

```sql
-- Example: partition by month
CREATE TABLE transactions_2026_01 PARTITION OF transactions
FOR VALUES FROM ('2026-01-01') TO ('2026-02-01');
```

### Station PKI

The station PKI is kept in three tables: `platform_issuing_cas` (the issuing CAs that the
offline root signed), `tenant_trust_anchors` (for each org its intermediates and the CA
certificates that it uploaded) and `issued_station_certificates` (the register of the
charge station certificates that the manager issued, with their revocations). They hold
certificates and, for the CAs that the manager runs, the reference of the key (`key_ref`,
for example `vault-transit://transit/station-issuing-g1?version=1`). No key is ever in the
database. Fingerprints are the SHA-256 of the DER encoding in lowercase hex and serial
numbers lowercase hex without leading zeros; checks keep both in that form. Unique indexes
keep one active issuing CA, and per org one signing intermediate and one intermediate of a
generation. An intermediate is never deleted, only revoked.

The store reads these tables from the primary also when a read replica is configured: a
revocation must be seen by the next read.

The code that creates or rotates the CA of an org runs under a lock of that org
(`WithTenantCALock`), a session-level advisory lock that one connection of the pool holds
for as long as the work takes. At most 4 callers of an instance wait for or hold such a
lock at a time, so that the work always finds connections in the pool. Like the prune of
the message log, it needs connections that reach PostgreSQL directly or through a pooler
in session mode: a pooler in transaction mode does not keep the locks of a session.

### Files

The files that the manager keeps for the orgs (firmware images, the diagnostics and logs
of the charge stations, and the exports of the data of a tenant) are in two tables. `files` has what is known about a file:
its org, kind, status, name, size, SHA-256, expiry, and the key under which its content
is in the object store. The content itself is never in the database. The key starts with
the id of the org and is unique. A row is not deleted when its content is: it gets the
status `deleted` and stays. `file_credentials` has the logins with which a charge
station transfers one file over FTP or FTPS: one for a file and a command, used once,
before it expires. Only the SHA-256 of a password is stored, and nothing of it once the
credential was used or revoked.

The status of a file only changes from the status that the writer has read (a compare
and swap in `UpdateFile`), so that of an upload, a delete and the retention one wins.
The job `files-retention` finds the files whose time is over through the partial index
on `expires_at`, and deletes the credentials that expired more than 7 days ago. Lookups
and changes read from the primary also when a read replica is configured; the list of
the files of an org reads from the replica. See
[the configuration](../../config/README.md#the-file-store).

### The jobs on the data of a tenant

`tenant_data_jobs` has the jobs that the control plane asks for on the data of a tenant:
an export, a legal archive or a purge. A job belongs to one org, and an org has one queued or running job of a kind
at most (a partial unique index), so that a request that is sent twice gets the same job.

An instance claims the oldest job with `FOR UPDATE SKIP LOCKED`, sets it running, and
writes a heartbeat while it works. A running job whose heartbeat is old is claimed again
and starts from the beginning; `attempts` counts the claims, and a job that was claimed
as often as it may be ends failed. The heartbeat and the end of a job are only written
for the attempt of the instance that writes them, so an instance whose job was claimed
again changes nothing. The row keeps the id and the object key of the file of an export,
its size and SHA-256 and the number of rows of each dataset; never a URL to the file,
and in `error` never what a database or an object store said. Of a legal archive it
keeps the key of the manifest, the size and SHA-256 of the manifest, and the number of
rows of each of its files; `params` holds until when the archive is retained and the
reason that the caller gave.

What an export reads is said in one place, the registry of the datasets
(`store.TenantDatasets`): for each dataset its table, how its rows belong to an org, the
columns that are exported and the columns that are left out, with the reason. The
statement of a dataset names exactly those columns and filters by the org of the job. A
table without a dataset is in `store.TenantDataExcludedTables` with its reason. The
integration test `TestEveryTableAndColumnIsExportedOrLeftOutOnPurpose` reads the schema
and fails when a table or a column is in neither, and when a dataset names a column
that the table does not have: **a migration that adds a table or a column also says
whether an export has it.** A column that holds a secret is left out, never exported.

Each dataset is read in a read-only transaction of its own, with the time zone UTC, from
the read replica when one is configured. See
[the configuration](../../config/README.md#the-export-of-the-data-of-a-tenant).

What a legal archive reads is said in the same way (`store.TenantArchiveSets`): every CDR
of the org, the rows of `transactions` that these CDRs name, and the versions of the
tariffs of the org that they name. Each set is a subset of the columns of a dataset
above, so a column that an export leaves out for being a secret can never be in an
archive; the identifiers of tokens are not masked. All three sets are read in **one**
read-only transaction with the isolation level repeatable read, on the primary and never
on the read replica: the sessions and tariff versions are those of exactly the CDRs that
were read. The transaction stays open while the archive is written to the object store,
and holds back the cleanup of rows that change meanwhile. See
[the configuration](../../config/README.md#the-legal-archive-of-a-tenant).

`SetTenantStatus` is one conditional statement: a tenant that is cancelled is not
suspended by it (the row stays as it is), every other change of the status is written,
and `updated_at` moves only when the status changes.

**The purge** deletes the rows of one org (`store/postgres/tenant_purge.go`), and nothing
else in the store deletes the data of a tenant. Which tables it deletes from, in which
order and by which rule is said in one place, the registry of the purge
(`store.TenantPurgeTables`): a table that refers to another one comes before it, so that
no foreign key deletes or changes a row on its own, and a row that a row of another org
refers to is left (a purge is refused while there is one). The one exception: a file
credential of another org to a file of the org goes with the file (`ON DELETE CASCADE`),
on purpose: it opens nothing once the file is gone. The CDRs are not in it: they
go only with `DeleteTenantCdrs`, in one transaction that compares their number with the
legal archive and records in the purge job that they went. The tables that a purge
deletes nothing from are in `store.TenantPurgeKept` with their reason (the row of the
tenant stays as a tombstone). Every delete has the org as `$1`, deletes at most one batch
(5 000 rows, picked by `ctid` and checked against the org again) in a transaction of its
own, and deletes only while the tenant is `purging`: the statement looks at the status
itself. Rows belong to an org as they do for an export: by `org_id`, by the charge
station (the org that has it now, or the tenant whose org key starts the key of a station
that is not registered any more), by the session or by the tariff.

Two integration tests read the schema: `TestEveryTableIsPurgedOrKeptOnPurpose` fails for
a table that the purge neither deletes from nor keeps with a reason, and
`TestEveryForeignKeyIsDecidedForThePurge` for a foreign key whose `ON DELETE` rule has not
been decided for the purge. **A migration that adds a table or a foreign key also says
what a purge does with it.** `TestPurgeDeletesEveryRowOfTheOrgAndNoRowOfAnother` fills
every table for two orgs, purges one through the job and compares every row of the other
before and after, with a charge station transferred in each direction.

The statuses `purging` and `purged` (migration `000063`) are set only by
`BeginTenantPurge` (from `cancelled`), `RevertTenantPurge` (back to `cancelled`, refused
once a purge job has recorded that the CDRs went) and `FinishTenantPurge`; `PutTenant` and
`SetTenantStatus` change no tenant that has one of them. The down migration makes such a
tenant `cancelled`.

## Troubleshooting

### Connection Issues

**Error:** `FATAL: password authentication failed for user "maeve"`

**Solution:** Check credentials and `pg_hba.conf` settings.

```bash
# Allow local connections (pg_hba.conf)
host    maeve_csms    maeve    127.0.0.1/32    md5
```

### Migration Issues

**Error:** `Dirty database version`

**Solution:** Force version and retry:

```bash
migrate -path store/postgres/migrations -database "$DATABASE_URL" force 1
migrate -path store/postgres/migrations -database "$DATABASE_URL" up
```

### Test Container Issues

**Error:** Tests hang at testcontainer startup

**Solution:** Check Docker is running:

```bash
docker ps
# Ensure Docker daemon is accessible
```

## Comparison with Firestore

| Feature | PostgreSQL | Firestore |
|---------|-----------|-----------|
| **Self-hosted** | ✅ Yes | ❌ No (GCP only) |
| **Open source** | ✅ Yes | ❌ No |
| **Cost** | Infrastructure only | Per-operation + storage |
| **Transactions** | ACID | Limited |
| **Query flexibility** | SQL | Limited |
| **Scalability** | Vertical + horizontal | Auto-scale |
| **Latency** | Low (local) | Variable (network) |
| **Backup** | Standard tools | GCP snapshots |

## Production Deployment

### Docker Compose

See `docker-compose.yml` in the repository root for a complete example.

```yaml
services:
  postgres:
    image: postgres:15-alpine
    environment:
      POSTGRES_DB: maeve_csms
      POSTGRES_USER: maeve
      POSTGRES_PASSWORD: ${DB_PASSWORD}
    volumes:
      - postgres_data:/var/lib/postgresql/data
    ports:
      - "5432:5432"
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U maeve"]
      interval: 10s
      timeout: 5s
      retries: 5

  manager:
    depends_on:
      postgres:
        condition: service_healthy
    environment:
      STORAGE_TYPE: postgres
      STORAGE_POSTGRES_HOST: postgres
      # ... other config
```

### Kubernetes

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: postgres-credentials
stringData:
  password: your-secure-password

---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: maeve-manager
spec:
  template:
    spec:
      containers:
      - name: manager
        env:
        - name: STORAGE_TYPE
          value: "postgres"
        - name: STORAGE_POSTGRES_HOST
          value: "postgres-service"
        - name: STORAGE_POSTGRES_PASSWORD
          valueFrom:
            secretKeyRef:
              name: postgres-credentials
              key: password
```

### Backup & Restore

```bash
# Backup
pg_dump -U maeve -h localhost maeve_csms > backup.sql

# Restore
psql -U maeve -h localhost maeve_csms < backup.sql

# Backup with compression
pg_dump -U maeve -h localhost -Fc maeve_csms > backup.dump

# Restore compressed
pg_restore -U maeve -h localhost -d maeve_csms backup.dump
```

## License

This implementation follows the same Apache-2.0 license as the main MaEVE CSMS project.

## Support

For issues or questions:
- Open an issue on GitHub
- Check the main MaEVE CSMS documentation
- Review PostgreSQL best practices: https://wiki.postgresql.org/wiki/Don%27t_Do_This
