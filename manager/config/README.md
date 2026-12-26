# Configuration

Configuration is defined in TOML.

## Table of Contents

* [General settings](#general-settings)
  * [OCPI](#ocpi)
* [Service settings](#service-settings)
* [Transport](#transport-settings)
  * [NATS connection](#nats-connection)
  * [Domain events](#domain-events)
  * [Background jobs](#background-jobs)
* [Storage](#storage)
* [Contract certificate validator](#contract-certificate-validator)
* [Contract certificate provider](#contract-certificate-provider)
* [Charge station certificate provider](#charge-station-certificate-provider)
* [Tariff service](#tariff-service)
* [Root certificate provider](#root-certificate-provider)
* [Http auth service](#http-auth-service)
* [Example configuration](#example-configuration)

## General settings

| Section       | Key                         | Type   | Description                                                          |
|---------------|-----------------------------|--------|----------------------------------------------------------------------|
| api           | addr                        | string | Address that API server will listen on, e.g. localhost:9410. It serves only `/api/v0`, to callers with a token (see [API authentication](#api-authentication)) |
| api           | internal_addr               | string | Address that the internal listener will listen on. Default "localhost:9412". It serves the control plane of the platform (`/_control/v1`, only for tokens of a platform service with the permission `cpms.tenant.manage`; closed in "dev" auth mode), the lookups of the gateway (`/_internal/v1`, see [the internal API](../internalapi/README.md)), the health check (`/health`), the metrics (`/metrics`), the OpenAPI document of the API (`/api/openapi.json`) and the legacy pages that are enabled. The lookups of the gateway need its client certificate when `[api.internal_tls]` is set (see [Internal TLS](#internal-tls)); everything else except the control plane is served without authentication, so the listener must only be reachable from inside the deployment (the platform, the gateway, health probes, the metrics scraper) |
| api.internal_tls | cert_file                | string | PEM file of the server certificate of the internal listener (followed by the intermediate CAs that a client needs). Required in the section. Read again when it changes. See [Internal TLS](#internal-tls) |
| api.internal_tls | key_file                 | string | PEM file of the key of the server certificate. Required in the section. Read again when it changes |
| api.internal_tls | client_ca_files          | array of strings | PEM files of the CAs that the client certificate of the gateway must chain to. At least one; read at startup only |
| api.internal_tls | gateway_client_names     | array of strings | Identities that may call the internal API (`/_internal/v1`): a URI SAN, a DNS SAN or the common name of the client certificate, compared exactly, e.g. `["spiffe://example.org/maeve-gateway"]`. At least one |
| api           | enable_transactions_page    | bool   | Serve the legacy page `/transactions`, which lists the transactions of every org, on the internal listener. Default "false". For local development only: the page has no authentication |
| api           | enable_admin_ui             | bool   | Serve the legacy admin pages `/adminui`, which register charge stations and tokens and issue client certificates, on the internal listener. Default "false". For local development only: the pages have no authentication |
| api           | external_addr               | string | The Externally visible URL that the server is available on           |
| api.auth      | mode                        | string | How the callers of `/api/v0` are authenticated: "jwt" (default) or "dev". See [API authentication](#api-authentication) |
| api.auth      | jwks_url                    | string | URL of the key set (JWKS) with the public keys that sign the tokens of the platform. Required in "jwt" mode; an http or https URL without credentials |
| api.auth      | issuer                      | string | The only accepted issuer (`iss`) of a token. Default "platform"      |
| api.auth      | audience                    | string | The audience (`aud`) that a token must have. Default "maeve"         |
| api.auth      | min_refresh_interval        | string | Shortest time between two requests for the key set, e.g. "5m" (the default) |
| api.auth      | clock_skew                  | string | Leeway for the time claims of a token (`exp`, `iat`, `nbf`), e.g. "5s" (the default) |
| api.auth      | max_token_lifetime          | string | Longest accepted time between `iat` and `exp` of a token, e.g. "120s" (the default) |
| api.auth.dev  | org_id                      | string | "dev" mode: org (UUID) of the caller. Default: `default_org_id` of `[tenancy]` |
| api.auth.dev  | org_scope                   | string | "dev" mode: "self" or "subtree" (default)                             |
| api.auth.dev  | perms                       | array of strings | "dev" mode: permissions of the caller. Default: all permissions |
| api           | org_name                    | string | Deprecated, single-tenant mode only: the organization name in the client certificates that the admin pages issue. With `[tenancy] mode = "multi"` the first `accepted_cert_org_names` of the tenant config is used, and this value only for a charge station whose tenant has none. The [`tenant_local` provider](#tenant-local-charge-station-certificate-provider) accepts it in the certificate request of a charge station whose org is no tenant, as the gateway accepts its `--org-name` |
| ocpp          | heartbeat_interval          | string | Frequency to request charge station heartbeat messages at, e.g. "5m". A tenant can set its own with `heartbeat_interval_s` of its config (see below) |
| ocpp          | ocpp16_enabled              | bool   | Is OCPP 1.6 support enabled, e.g. "true"?                            |
| ocpp          | ocpp201_enabled             | bool   | Is OCPP 2.0.1 support enabled, e.g. "true"?                          |
| jobs          | runner                      | string | What runs the background jobs: "nats_kv" (default) runs each job on one instance of the manager at a time, coordinated through leases in a NATS KV bucket, and needs the [`[nats]`](#nats-connection) section whatever the transport; "local" runs every job in this process, for a single instance without NATS. See [Background jobs](#background-jobs) |
| jobs          | lease_bucket                | string | KV bucket of the job leases. Default "maeve_job_leases" |
| jobs          | lease_ttl                   | string | How long a lease lasts after its last renewal, e.g. "15s" (the default, at least "100ms"). It is renewed every third of it. A provisioned bucket must have this TTL: one with a shorter TTL, or none, is refused (logged, the jobs do not run) |
| jobs          | ensure_bucket               | bool   | Create or update the bucket at startup. Default "false": the bucket is provisioned by the infrastructure and must exist. The configurations for local runs set "true" |
| jobs          | bucket_replicas             | int    | Replicas of the bucket that `ensure_bucket` creates (1 to 5). Default 1 |
| jobs          | sync_interval               | string | Pause between two runs of each sync job, which sends the pending settings, certificates and trigger messages to the charge stations, e.g. "1m" (the default) |
| jobs          | sync_retry_after            | string | A setting, certificate or trigger message that was sent and is still pending is sent again after this, e.g. "2m" (the default) |
| jobs          | reservation_expiry_interval | string | How often reservations past their expiry date are expired, e.g. "1m" |
| tenancy       | default_org_id              | string | Org (UUID) that owns the data from before orgs and everything created without a tenant. Default "00000000-0000-0000-0000-000000000000" (the legacy org). With PostgreSQL storage, the rows of the legacy org are moved to this org at startup; a token of the legacy org stays there when this org already has a token with the same country code, party id and UID (a warning in the log names it) |
| tenancy       | mode                        | string | Either "single" (default) or "multi". In single mode a charge station is known by the id it connects with and the host it connects to is ignored. In multi mode the host names the tenant, a charge station is known as `{org_key}.{stationId}` and a host that no tenant has is refused. Multi mode needs PostgreSQL or in-memory storage |
| tenancy       | cache_ttl                   | string | How long a tenant that was looked up by host, org key or org id is kept in memory, e.g. "30s" (the default). It is also how long another instance of the manager takes to see that the platform suspended or resumed a tenant |
| tenancy       | bootstrap_tenants           | array of tables | Tenants that are created or updated at startup, for deployments without a platform that provisions them. Only allowed in multi mode. See [Bootstrap tenants](#bootstrap-tenants) |
| events        | enabled                     | bool   | Store domain events in the transactional outbox of the storage, in the same transaction as the change they describe. Default "true". Always off with Firestore storage, which has no outbox (a warning in the log at startup) |
| events        | relay_enabled               | bool   | Publish the stored events to JetStream. Default "true". Needs the [`[nats]`](#nats-connection) section, whatever the transport. Off when `enabled` is off and with Firestore storage. See [Domain events](#domain-events) |
| events        | subject_prefix              | string | First token of the subjects of the events, `<subject_prefix>.<type>.<org_id>`. Default "cpms" |
| events        | stream                      | string | JetStream stream that captures `<subject_prefix>.>`. Default "CPMS_EVENTS" |
| events        | ensure_stream               | bool   | Create or update the stream at startup. Default "false": the stream is provisioned by the infrastructure and only checked. The configurations for local runs set "true" |
| events        | stream_replicas             | int    | Replicas of the stream that `ensure_stream` creates (1 to 5). Default 1 |
| events        | stream_max_age              | string | How long the stream that `ensure_stream` creates keeps an event, e.g. "720h" (the default, 30 days) |
| events        | relay_interval              | string | Pause between two runs of the relay, e.g. "1s" (the default) |
| events        | relay_batch_size            | int    | Events published per batch (1 to 1000). Default 100; one run publishes at most 50 batches |
| events        | outbox_retention            | string | Published events are deleted from the outbox this long after they were published, e.g. "720h" (the default, the retention of the stream, so that a replay from the outbox covers what the stream holds) |
| events        | purge_interval              | string | Pause between two runs of the purge of the published events, e.g. "1h" (the default). The purge also runs when events are disabled, not with Firestore storage |
| connectivity  | last_seen_write_interval    | string | The OCPP messages of a station update its last seen time at most once per interval, e.g. "30s" (the default). The alive events of the gateway always update it |
| connectivity  | stale_after                 | string | A connected station that has shown no sign of life (connection event, OCPP message, heartbeat) for this long is marked disconnected, e.g. "5m" (the default). Must be longer than `last_seen_write_interval`. It must also exceed the alive interval of the gateways (`--conn-alive-interval`, default "2m") with a margin: more than twice that interval tolerates one lost alive event. The manager cannot read the setting of the gateways, so it only warns at startup when `stale_after` is not more than twice the gateway default. A station marked disconnected is not disconnected; only its status changes. Not tracked with Firestore storage (a warning in the log at startup) |
| connectivity  | sweep_interval              | string | How often the stations without a sign of life are searched for, e.g. "30s" (the default) |
| commands      | response_timeout            | string | How long a command sent to a charge station waits for its answer (CallResult or CallError) before it is marked `timeout` and the next command of the station is sent, e.g. "30s" (the default). An answer that comes later is still recorded (`late` in its `command.completed` event). Keep it above 10 s plus `sweep_interval`: the gateway holds a further call for up to 10 s while a station has not answered the one before, so a shorter timeout marks commands `timeout` that the station has not even received yet. The command queue is not available with Firestore storage (a warning in the log at startup; the command operations of `/api/v0` answer `501`, and the operations that send something to a charge station, such as reset or trigger, store their requests as they do for OCPP 2.0.1 charge stations) |
| commands      | connect_dispatch_delay      | string | Pause between the connection of a station and the first command sent to it, so that a rebooting station can send its BootNotification first, e.g. "5s" (the default); "0s" sends at once. A BootNotification (or a Heartbeat) on the new connection also sends the queued commands; until then neither a new command nor the sweep sends anything to the station |
| commands      | sweep_interval              | string | Pause between two runs of the job `commands-sweep`, which times out the commands that expired in the queue or got no answer, sends the queued commands of the connected stations and ends the waits of the accepted commands whose window (`remote_start_window`, `remote_stop_window`, `availability_window`) passed, e.g. "5s" (the default) |
| commands      | default_ttl                 | string | How long a command may wait in the queue for its station to connect, unless its caller, `ttl` or the action says otherwise, e.g. "1h" (the default). Reset, UnlockConnector and RemoteStartTransaction wait 5 minutes, GetDiagnostics, GetLog, UpdateFirmware, SignedUpdateFirmware and PublishFirmware 24 hours |
| commands      | max_ttl                     | string | The longest time a command may wait in the queue, e.g. "168h" (the default). The expiry of every action (`default_ttl`, `ttl` and the defaults of the actions) must not be longer |
| commands      | retention                   | string | Completed commands are deleted this long after they completed, by the hourly job `commands-purge`, e.g. "2160h" (the default, 90 days) |
| commands      | remote_start_window         | string | How long after an OCPP 1.6 charge station accepted a remote start the transaction it began is waited for, e.g. "5m" (the default). The transaction that the station starts for the idTag (and the connector, when the command names one) is linked in the `progress` of the command (`transaction_started`); after the window the progress is `no_transaction`. Each change of the progress emits `command.progress` |
| commands      | remote_stop_window          | string | How long after an OCPP 1.6 charge station accepted a remote stop the end of the transaction is waited for, e.g. "2m" (the default): `transaction_stopped` with the stop reason, else `stop_not_confirmed` |
| commands      | availability_window         | string | How long after an OCPP 1.6 charge station accepted a change of availability the connector status it asks for is waited for, e.g. "2m" (the default): `applied` once the station reports it, else `not_applied`. A change that the station scheduled (it waits for the running transaction to end) has no window |
| cdr           | finalize_delay              | string | How long after its end a transaction gets its CDR, e.g. "0s" (the default): the CDR is made when the transaction ends. With a delay, e.g. "15m", the CDR is made by the job `cdr-sweep` once the transaction has ended for longer than that, with the meter values that came in until then (a charge station that was offline sends them late). See [the CDR of a transaction](#the-cdr-of-a-transaction). No CDRs are made with Firestore storage |
| cdr           | sweep_interval              | string | Pause between two runs of the job `cdr-sweep`, which makes the CDRs of the ended transactions that have none, e.g. "1m" (the default). It is also the time after which a transaction whose CDR could not be made is tried again first |
| session_rules | enabled                     | bool   | Whether the session rules of the orgs are applied, e.g. `true` (the default): the energy limits refuse the authorization of a token that has used up its energy and stop a session that crosses its limit, and the time limits stop a session that charges longer than its location allows. See [the session rules](#the-session-rules). Not with Firestore storage |
| session_rules | fail_closed                 | bool   | What an authorization gets when the session rules cannot be evaluated (the database fails), e.g. `false` (the default): it is allowed. With `true` it is refused with the status `Invalid` |
| session_rules | stop_command_ttl            | string | How long the `RemoteStopTransaction` that stops a session over its energy or time limit may wait in the queue for the charge station, e.g. "1h" (the default). Positive, and not longer than `commands.max_ttl` |
| session_rules | time_limit_interval         | string | The pause between two passes of the time limits over the sessions that run, e.g. "1m" (the default). Positive |
| session_rules | event_retention             | string | How long the events of the session rules are kept, e.g. "8760h" (a year, the default). Positive. A job deletes the older ones once a day |
| ocpp201       | cost_updated_interval       | string | The shortest time between two `CostUpdated` messages that give an OCPP 2.0.1 charge station the cost so far of one of its transactions, e.g. "60s" (the default). 0 or more; "0s" sends every change. See [the cost of a transaction](#the-cost-of-a-transaction) |
| ocpp201       | cost_updated_min_delta      | float  | How much the cost so far (with VAT, in the currency of the tariff) must have changed since the last `CostUpdated` of the transaction before another one is sent, e.g. `0.01` (the default). 0 or more. Write zero as `0.0`: the integer `0` is refused with an error at start |
| ocpp201       | auto_base_report            | bool   | Whether an OCPP 2.0.1 charge station whose device model the manager does not have yet is asked for it, e.g. `true` (the default): after a BootNotification answered `Accepted`, a station without device model variables gets one `GetBaseReport` with `FullInventory` through the command queue, unless a report request of the last hour still waits for it. A failure to queue it is logged and never changes the answer to the boot. Not with Firestore storage or without the command queue |
| ocpp201       | total_cost_fallback_message | string | The text that the `TariffCostCtrlr` of an OCPP 2.0.1 charge station shows when it does not get the final cost of a transaction (`TotalCostFallbackMessage`), e.g. "Final cost will be shown in your receipt." (the default). At most 512 characters; "" leaves the text that the station has. See [the tariff and the cost on the charge station](#the-tariff-and-the-cost-on-the-charge-station) |
| ocpp201       | tariff_display_message      | bool   | Whether an OCPP 2.0.1 charge station without a `TariffCostCtrlr` shows the text of its default tariff while it is idle, as a display message, e.g. `false` (the default). Not with Firestore storage or without the command queue |
| ocpp201       | tariff_display_message_id   | int    | The id of that display message, e.g. `9001` (the default). Above 0 |
| charging_profiles | session_limit_stack_level | int  | The `stackLevel` of the TxProfile that limits a session that runs (`PUT /cs/{csId}/transaction/{transactionId}/limit`), e.g. `0` (the default). 0 or more. The profile is a TxProfile of the transaction: `chargingProfileId` and `transactionId` are the OCPP transaction id, `chargingProfileKind` is `Absolute`, and the schedule has one period from 0 with the limit. A charge station refuses a level above its `ChargeProfileMaxStackLevel`. OCPP 1.6 charge stations only |
| message_log   | enabled                     | bool   | Whether the OCPP frames are recorded in the message log, e.g. `true` (the default). With `false` nothing is recorded; the log that exists is kept until its retention. See [the message log](#the-message-log). Not with Firestore storage |
| message_log   | max_payload_bytes           | int    | The largest payload of a frame that is kept, in bytes, e.g. `131072` (128 KiB, the default). Of a larger payload only the size and the SHA-256 are kept. At least 1 |
| message_log   | buffer_size                 | int    | How many frames can wait to be written, e.g. `10000` (the default). A frame that finds the buffer full is dropped and counted. At least 1 |
| message_log   | batch_size                  | int    | How many frames are written together at most, e.g. `500` (the default). At least 1 |
| message_log   | flush_interval              | string | The longest time that a frame waits for its batch to fill, e.g. "250ms" (the default). Positive |
| message_log   | retention_days              | int    | How many days of the OCPP message log are kept besides today, e.g. `90` (the default). At least 1. The hourly job `message-log-maintenance` drops the older days. See [the message log](#the-message-log). Not with Firestore storage |
| message_log   | precreate_days              | int    | How many days after today get their partition of the message log ahead of time, e.g. `3` (the default). At least 1 |
| message_log   | memory_capacity             | int    | How many messages the in-memory storage keeps (the newest), e.g. `10000` (the default). At least 1 |
| status_history | retention_days              | int    | How many days of the history of the statuses of the connectors and of the connections of the charge stations are kept, e.g. `400` (the default). At least 1. The daily job `status-history-prune` deletes the older entries. See [the status history](#the-status-history). Not with Firestore storage |
| presence      | throttle                    | string | How often, at most, an instance of the manager writes the sightings of one charge station to the presence ledger within a day, e.g. `"15m"` (the default). A positive duration. The first sighting of a UTC day is always written. See [the presence ledger](#the-presence-ledger). Not with Firestore storage |
| presence      | retention_days              | int    | How many days of the presence ledger are kept besides today, e.g. `400` (the default). At least 1. The hourly job `presence-prune` deletes the older days. See [the presence ledger](#the-presence-ledger). Not with Firestore storage |
| usage         | completeness_lag            | string | How long after the end of a UTC day the usage facts of that day are answered as complete, e.g. `"10m"` (the default). Longer than "5m10s", the time in which the presence ledger can still write a row of a day that has ended. See [the usage facts](#the-usage-facts) |
| vault         | address                     | string | The URL of HashiCorp Vault, which holds the keys of the CAs of the station PKI, e.g. `"https://vault.vault.svc:8200"`. Empty (the default): the manager has no connection to Vault. See [the keys of the station PKI](#the-keys-of-the-station-pki) |
| vault         | ca_cert_file                | string | A PEM file with the CA certificates that the certificate of Vault may chain to. Empty (the default): the CA certificates of the operating system |
| vault         | namespace                   | string | The namespace of Vault Enterprise that every request names. Empty (the default): none |
| vault         | auth_method                 | string | How the manager logs in to Vault: "kubernetes" (the default; with the token of its Kubernetes service account) or "token" (a token from the environment variable that `token_env` names). "token" is for development: the manager does not start with it unless the `ENVIRONMENT` environment variable is "dev" |
| vault         | kubernetes_role             | string | The role of the Kubernetes auth method of Vault that the manager logs in as, e.g. `"maeve-manager"` (the default) |
| vault         | kubernetes_mount            | string | Where the Kubernetes auth method is mounted in Vault, e.g. `"kubernetes"` (the default) |
| vault         | service_account_token_file  | string | The file with the token of the Kubernetes service account, e.g. `"/var/run/secrets/kubernetes.io/serviceaccount/token"` (the default). It is read again at every login |
| vault         | token_env                   | string | The name of the environment variable with the token of the "token" auth method, e.g. `"VAULT_TOKEN"` (the default) |
| vault         | request_timeout             | string | How long a request to Vault may take, and with it a signature or the creation of a key, the login that it may need included, e.g. `"5s"` (the default). A positive duration |
| pki           | key_backend                 | string | Where the keys of new tenant CAs are created: "vault-transit" (the default; in the Transit engine of the Vault of `[vault]`) or "file" (PEM files in `file_key_dir`). "file" is for development: the manager does not start with it unless the `ENVIRONMENT` environment variable is "dev". See [the keys of the station PKI](#the-keys-of-the-station-pki) |
| pki           | transit_mount               | string | Where the Transit engine is mounted in Vault, e.g. `"transit"` (the default) |
| pki           | transit_key_type            | string | The type of the Transit keys that the manager creates: "ecdsa-p256" (the default), "ecdsa-p384" or "ecdsa-p521" |
| pki           | file_key_dir                | string | The directory of the key files of the "file" key backend. Required with it, not used otherwise |
| pki           | tenant_key_prefix           | string | What the names of the keys of the tenant CAs start with, e.g. `"station-tenant-"` (the default): 1 to 64 letters, digits, `_`, `-` and `.`, the first not `-` or `.`. The policy of the manager in Vault allows it the keys of this prefix |
| pki           | intermediate_validity       | string | How long the certificate of a tenant CA is valid, e.g. `"43800h"` (the default, 5 years). A positive duration. It must be longer than the certificate of a charge station is valid (a year): with less no tenant CA is created |
| pki           | rotate_before               | string | How long before the end of its certificate a tenant CA gets its next one, e.g. `"4380h"` (the default, half a year). A positive duration, shorter than `intermediate_validity` |
| pki           | auto_provision              | bool   | Whether a tenant gets its CA as soon as it needs one (`true`, the default) or only when its first certificate is signed. See [the CAs of the tenants](#the-cas-of-the-tenants) |
| pki           | ca_organization             | string | The organization (`O`) in the subject of the certificates of the tenant CAs, e.g. `"Example Charging"`: 64 characters at most. Empty (the default): the subject has no organization |
| files         | enabled                     | bool   | Whether the manager keeps files: the firmware images that operators upload and the diagnostics and logs that charge stations upload. Default `false`: nothing of the section is read or checked, and no secret is read. See [the file store](#the-file-store). Not with Firestore storage: the manager does not start with both |
| files         | backend                     | string | Where the content of the files is: "s3" (the default; a bucket of an S3 object store such as MinIO, see `[files.s3]`) or "memory" (the memory of the manager, for development: lost when the manager stops) |
| files         | public_base_url             | string | The URL under which the charge stations and the operators reach the file endpoints of the manager, e.g. `"https://files.example.com"`: an http or https URL without credentials, query or fragment and without a slash at its end. Required. The manager warns at its start when it is not an `https` URL |
| files         | http_addr                   | string | The address of the listener of the file endpoints (`GET`/`HEAD /d/{token}`, `PUT`/`POST /u/{token}`), e.g. `":9413"` (the default): plain HTTP, behind an ingress that ends TLS for the host of `public_base_url`. Empty starts no listener. See [the file store](#the-file-store) |
| files         | signing_key                 | string | A [secret reference](#the-file-store) to the key that signs the tokens in the URLs of the file endpoints: at least 32 bytes. Default `"file:/vault/secrets/maeve-files-signing-key"` |
| files         | download_mode               | string | How the URL of an HTTPS download is made: "presigned" (the default; a URL that the object store signed, so the download goes to the object store) or "endpoint" (a URL of the manager with a token, so the download goes through the manager). The "memory" backend always uses the endpoint |
| files         | operator_upload_mode        | string | How an operator uploads a firmware image: "presigned" (the default; a `PUT` to a URL that the object store signed) or "endpoint" (to the manager). The "memory" backend always uses the endpoint |
| files         | operator_url_ttl            | string | How long the upload URL of an operator is valid, e.g. `"15m"` (the default). Positive, 168 hours at most, and not longer than `retention.pending` |
| files         | firmware_url_ttl            | string | How long the URL (or FTP credential) of a firmware image that a command hands to a charge station works after the retrieve date of the command, e.g. `"24h"` (the default). Positive, 168 hours at most; the whole lifetime is cut at 168 hours. See [the commands that move files](#the-file-store) |
| files         | upload_url_ttl              | string | How long the upload URL (or FTP credential) that a `GetDiagnostics` or `GetLog` hands to a charge station works, plus its retries, e.g. `"24h"` (the default). Positive, 168 hours at most; the whole lifetime is cut at 168 hours |
| files.default_upload_protocol | GetDiagnostics | string | How a charge station uploads its diagnostics when the request names no protocol: `"https"`, `"ftp"` or `"ftps"`. Default `""`: `"ftp"` with `[files.ftp] enabled`, else `"https"`. `"ftp"` and `"ftps"` need `[files.ftp] enabled`: the manager does not start otherwise |
| files.default_upload_protocol | GetLog    | string | The same for the logs (`GetLog`, of OCPP 1.6 and 2.0.1; an OCPP 2.0.1 charge station uploads its diagnostics with a `GetLog`). Default `"https"` |
| files.default_download_protocol | UpdateFirmware | string | How a charge station downloads a firmware image of the file store when the request names no protocol (`UpdateFirmware` of OCPP 1.6 and 2.0.1): `"https"` (the default), `"ftp"` or `"ftps"`. `"ftp"` and `"ftps"` need `[files.ftp] enabled` |
| files.default_download_protocol | SignedUpdateFirmware | string | The same for `SignedUpdateFirmware`. Default `"https"` |
| files.max_upload_bytes | firmware           | int    | The most bytes of a firmware image, e.g. `536870912` (512 MiB, the default). 1 to 83886080000 (the most that fits into 10000 parts of 8 MiB) |
| files.max_upload_bytes | station            | int    | The most bytes of a file that a charge station uploads (diagnostics, logs), e.g. `104857600` (100 MiB, the default). 1 to 83886080000. An upload is cut off at the limit |
| files.retention | diagnostics               | string | How long a diagnostics file is kept after its upload, e.g. `"720h"` (the default, 30 days). `"0s"` keeps the files until they are deleted through the manager |
| files.retention | log                       | string | How long a log file is kept after its upload, e.g. `"720h"` (the default). `"0s"` keeps the files |
| files.retention | firmware                  | string | How long a firmware image is kept after its upload. Default `"0s"`: firmware is kept until it is deleted through the manager |
| files.retention | pending                   | string | How long a file may wait for its upload before it is given up and deleted, e.g. `"48h"` (the default). Positive |
| files.s3      | endpoint                    | string | Host and port at which the manager reaches the object store, without a scheme, e.g. `"minio.minio.svc:9000"`. Required with the "s3" backend |
| files.s3      | use_ssl                     | bool   | Whether the manager talks TLS to `endpoint`. Default `true` |
| files.s3      | public_endpoint             | string | Host and port under which the charge stations and the operators reach the object store, without a scheme, e.g. `"files-s3.example.com"`: the pre-signed URLs are made for it. Required with the "s3" backend, also when it is the same as `endpoint` |
| files.s3      | public_use_ssl              | bool   | Whether the pre-signed URLs are `https` URLs. Default `true`; the manager warns at its start when it is `false` |
| files.s3      | region                      | string | The region of the bucket. Default `"us-east-1"`, which MinIO takes |
| files.s3      | bucket                      | string | The bucket of the files. Required with the "s3" backend. It must exist: the manager never creates a bucket, and does not start when the object store answers that there is none |
| files.s3      | path_style                  | bool   | Whether the bucket is in the path of a URL (`https://host/bucket/key`, the default `true`, as MinIO has it) or in the name of the host (`https://bucket.host/key`) |
| files.s3      | key_prefix                  | string | What every object key starts with, e.g. `"prod/"`, for a bucket that is shared: path segments of letters, digits, `.`, `_` and `-`, each ended by a slash. Default `""`: none |
| files.s3      | access_key_id               | string | A [secret reference](#the-file-store) to the id of the access key of the object store. Default `"file:/vault/secrets/maeve-files-s3-access-key-id"` |
| files.s3      | secret_access_key           | string | A [secret reference](#the-file-store) to the secret of the access key. Default `"file:/vault/secrets/maeve-files-s3-secret-access-key"` |
| files.ftp     | enabled                     | bool   | Whether there is an FTP ingress (`manager ftp`), through which the charge stations that cannot use HTTPS upload and download files. Default `false`: the manager hands out no FTP URL and nothing else of the section is read. See [the FTP ingress](#the-ftp-ingress). The settings below are read by the manager (`public_host_name`) and by `manager ftp` (all) |
| files.ftp     | listen_addr                 | string | The address of the control port: plain FTP and explicit FTPS (`AUTH TLS`). Default `":21"` |
| files.ftp     | public_host_name            | string | The host that the FTP URLs name, with a port when it is not 21, e.g. `"ftp.example.com"`. No default: required with `enabled = true` |
| files.ftp     | public_ip                   | string | The IPv4 address that a `PASV` reply announces: the address of the load balancer, e.g. `"203.0.113.10"`. Default `""`: `manager ftp` looks `public_host_name` up when it starts and does not start when it has no IPv4 address |
| files.ftp     | passive_port_start          | int    | The first port of the passive data connections. Default `30000`. 1024 to 65535 |
| files.ftp     | passive_port_end            | int    | The last port of the passive data connections. Default `30049`. 1024 to 65535, not below `passive_port_start` |
| files.ftp     | tls_mode                    | string | "optional" (the default: plain FTP and explicit FTPS), "required" (explicit FTPS only: a plain login is answered with `421`) or "disabled" (plain FTP only) |
| files.ftp     | tls_cert_file               | string | The PEM file of the certificate (chain) of FTPS. Default `"/tls/tls.crt"`. Read again when it changes, at most once a minute. Required unless `tls_mode = "disabled"` |
| files.ftp     | tls_key_file                | string | The PEM file of its key. Default `"/tls/tls.key"` |
| files.ftp     | implicit_tls_addr           | string | The address of a control port of implicit FTPS, e.g. `":990"`. Default `""`: none. Not with `tls_mode = "disabled"` |
| files.ftp     | max_clients                 | int    | The most control connections at the same time. Default `200`; one more is answered with `421` |
| files.ftp     | idle_timeout                | string | How long a control connection may wait without a command, e.g. `"60s"` (the default). 1s at least |
| files.ftp     | max_session                 | string | How long a control connection may be open, e.g. `"15m"` (the default). Positive |
| files.ftp     | max_failed_logins_per_minute | int   | How many logins from one IP address may fail in a minute; after them every login from that address is refused until the minute is over. Default `10` |
| files.ftp     | health_addr                 | string | The address of the HTTP listener of `manager ftp` with `/health` and `/metrics`. Default `":9414"`. Empty starts none |
| tenant_data   | export_url_ttl              | string | How long the URL to an export of the data of a tenant works, e.g. `"24h"` (the default). Positive, `"168h"` (7 days) at most. See [the export of the data of a tenant](#the-export-of-the-data-of-a-tenant) |
| tenant_data   | export_retention            | string | How long the file of an export is kept after it was written, e.g. `"720h"` (the default, 30 days). Positive: an export is never kept for ever |
| legal_archive | enabled                     | bool   | Whether the manager has a legal archive: a bucket with an object lock into which it writes what has to be kept of a cancelled tenant when the platform asks for it. Default `false`: the section is checked for its form, no secret is read and nothing connects. See [the legal archive of a tenant](#the-legal-archive-of-a-tenant). With Firestore storage the manager starts without it (a warning in the log) |
| legal_archive | prefix                      | string | What the key of every object of an archive starts with, e.g. `"cpms/"` (the default): empty, or path segments of letters, digits, `.`, `_` and `-`, each ended by a slash |
| legal_archive | default_retention           | string | How long the objects of an archive are locked when the request names no date, e.g. `"87600h"` (the default: 3650 days, which is two or three days less than ten calendar years). Positive, `"262800h"` (30 years of 365 days) at most |
| legal_archive.s3 | endpoint                 | string | Host and port at which the manager reaches the object store of the archive, without a scheme, e.g. `"minio.minio.svc:9000"`. Required with `enabled = true` |
| legal_archive.s3 | use_ssl                  | bool   | Whether the manager talks TLS to `endpoint`. Default `true` |
| legal_archive.s3 | region                   | string | The region of the bucket. Default `"us-east-1"`, which MinIO takes |
| legal_archive.s3 | bucket                   | string | The bucket of the archive. Required with `enabled = true`. Not the bucket of `[files.s3]`: the same bucket at the same endpoint (also the public one of the files) stops the manager at its start. The manager never creates it and never changes how it is set up |
| legal_archive.s3 | path_style               | bool   | Whether the bucket is in the path of a URL (the default `true`, as MinIO has it) or in the name of the host |
| legal_archive.s3 | access_key_id            | string | A [secret reference](#the-file-store) to the id of the access key that writes the archive. Default `"file:/vault/secrets/maeve-legal-archive-s3-access-key-id"` |
| legal_archive.s3 | secret_access_key        | string | A [secret reference](#the-file-store) to the secret of that access key. Default `"file:/vault/secrets/maeve-legal-archive-s3-secret-access-key"` |
| commands.ttl  | `<Action>`                  | string | How long a command of the OCPP action may wait in the queue, e.g. `Reset = "10m"`. Overrides the default of the action and `default_ttl` |
| ocpi          | mode                        | string | `"legacy"` (the default, also when the key is missing: the single-party OCPI 2.2 server of before) or `"multi_party"` (the OCPI 2.2.1 server of the CPO parties of every tenant). See [OCPI](#ocpi) |
| ocpi          | addr                        | string | Address that the OCPI server listens on, e.g. `":9411"`. Required in the section |
| ocpi          | external_url                | string | `legacy` only, and required there: the URL at which peers reach the server |
| ocpi          | country_code                | string | `legacy` only, and required there: the country code of the one party |
| ocpi          | party_id                    | string | `legacy` only, and required there: the party id of the one party |
| ocpi          | public_url_template         | string | `multi_party` only, and required there: the public URL of the parties of a tenant, with `{slug}` once in its host for the slug of the tenant, e.g. `"https://{slug}.ocpi.example.com"`. No path, query or credentials. The URLs of a party are below `<url>/{country code}{party id}/cpo` |
| ocpi          | max_request_bytes           | int    | The largest body of a request of a peer. Default `1048576` (1 MiB); a larger one is answered `413` |
| ocpi.peer     | egress_proxy_url            | string | The HTTP proxy through which every call to a peer goes, e.g. `"http://egress-proxy.example.com:3128"`. Required in `multi_party` mode unless `allow_direct = true` |
| ocpi.peer     | allow_direct                | bool   | Development only: call the peers without a proxy when `egress_proxy_url` is empty. Default `false` |
| ocpi.peer     | allow_http                  | bool   | Development only: call peers at `http://` URLs. Default `false`: only `https://` |
| ocpi.peer     | timeout                     | string | How long a call to a peer may take, e.g. `"30s"` (the default) |
| ocpi.peer     | max_response_bytes          | int    | The largest answer of a peer that is read. Default `16777216` (16 MiB) |
| ocpi.peer     | internal_host_suffix        | string | The suffix of the hosts of the parties of this deployment, e.g. `".ocpi.example.com"`: a peer URL with it is a party of another tenant (internal connections). Empty or starting with a dot |
| ocpi.tokens   | keys                        | string | A [secret reference](#the-file-store) (`file:`, `env:` or `vault-kv://`) to the keys that seal the tokens that the manager calls the peers with: `"k1:<base64 of 32 bytes>,k2:..."`. Default `"env:OCPI_TOKEN_KEYS"`. `multi_party` only |
| ocpi.tokens   | active_key                  | string | The id of the key of `keys` that seals new tokens, e.g. `"k1"`. Required in `multi_party` mode |
| ocpi.tokens   | token_a_lifetime            | string | How long a token A that the manager issued works, e.g. `"720h"` (the default) |
| ocpi.pagination | default_limit             | int    | The number of objects in a page when a peer asks for no limit. Default `100` |
| ocpi.pagination | max_limit                 | int    | The largest page a peer gets, whatever limit it asks for. Default `100`; not below `default_limit` |
| ocpi.push     | enabled                     | bool   | `multi_party` only: push the changes of the objects of the parties to the peers. Default `true` |
| ocpi.push     | workers                     | int    | How many pushes one replica sends at once. Default `16`; keep it above `per_connection_in_flight`, so that a peer that does not answer holds up no other |
| ocpi.push     | batch_size                  | int    | How many results of commands, which a driver waits for, are taken from the queue at once. The other pushes are taken one by one. Default `50` |
| ocpi.push     | per_connection_in_flight    | int    | How many pushes are sent to one connection at once, by all replicas together. Default `4` |
| ocpi.push     | poll_interval               | string | The pause before the queue is read again when nothing was due. Default `"1s"` |
| ocpi.push     | lease                       | string | How long a push that was taken is held; one that is not done by then is taken again (by any replica). Default `"2m"`; longer than `ocpi.peer.timeout`, else a peer can get a push twice |
| ocpi.push     | initial_backoff             | string | The wait before a failed push is sent again, doubled on every failure. Default `"10s"` |
| ocpi.push     | max_backoff                 | string | The longest wait between two tries. Default `"1h"`; not below `initial_backoff` |
| ocpi.push     | defer_while_held            | string | The wait of a push to a connection that is not connected (suspended, failed) or of a party that is not active. Default `"5m"` |
| ocpi.push     | max_age                     | string | A push that still fails this long after it was queued, or was to be sent when it was queued for later, is failed for good. Default `"24h"`; `"0s"`: never |
| ocpi.push     | sync_failed_after           | int    | The failures in a row of a module of a connection that write the event `ocpi.module.sync_failed`. Default `10` |
| ocpi.push     | failed_retention            | string | How long failed pushes are kept. Default `"720h"`; `"0s"`: kept until the connection is closed |
| ocpi.push     | consumer_durable            | string | The name of the durable JetStream consumer of the events that make pushes. Default `"maeve-ocpi-push"` |
| ocpi.sessions | push_min_interval           | string | The least time between two pushes of a session that runs; the changes in between make one `PATCH`. Default `"60s"`; `"0s"`: every change |
| ocpi.sessions | default_currency            | string | The currency of a session without a price (ISO 4217, 3 capital letters). Default `"EUR"` |
| ocpi.authorization | ttl                    | string | `multi_party` only: how long the authorization of a token of an eMSP waits for the start of the session. Default `"10m"`; positive |
| ocpi.authorization | realtime_timeout       | string | How long the question to an eMSP whether a driver may charge takes at most. Default `"5s"`; positive. A charge station waits for it, and with MQTT every station does |
| ocpi.authorization | hub_fallback           | bool   | Ask the hub of the party about a token that no eMSP sent. Default `true` |
| ocpi.authorization | token_pull_interval    | string | `multi_party` only: the time between two pulls of the tokens of a peer. Default `"24h"`; `"0s"`: the tokens are pulled after a registration and by a `:sync` only |
| ocpi.commands | result_timeout              | string | `multi_party` only: how long after a command of an eMSP its result is known (the `timeout` of the answer). Default `"60s"`; at least `"1s"`, at most `commands.max_ttl` |
| ocpi.commands | callback_max_age            | string | `multi_party` only: how long the result of a command is sent to the eMSP again while its platform does not answer. Default `"15m"`; positive |
| observability | log_format                  | string | Either "json" or "text"                                              |
| observability | otel_collector_addr         | string | Address of the OpenTelemetry collector, e.g. "localhost:4317"        |
| observability | tls_keylog_file             | string | File where TLS session keys will be written for use with Wireshark   |

### API authentication

"The platform" in this document is the system that the manager is deployed under: it signs the tokens
of the callers of the API and provisions the tenants through the control plane (`/_control/v1`). The manager
knows it only by its key set, its issuer name and the tokens it signs.

Every request to `/api/v0` must carry a token of the platform: `Authorization: Bearer <JWT>`. In "jwt" mode
the manager only accepts a compact JWS that is signed with EdDSA by an Ed25519 key of the key set at `jwks_url`,
with the configured issuer and audience, the claims `sub`, `jti`, `iat` and `exp` (not expired, not issued in the
future, at most `max_token_lifetime` between `iat` and `exp`), `org` (a UUID) and `org_scope` ("self" or
"subtree"); `perms` (a list of strings) and `act` are optional. Anything else is answered with `401`. The key set
is loaded at startup and refreshed in the background; a token with an unknown key id makes the manager load it
again, at most once per `min_refresh_interval`. While no key set could be loaded (the platform may start after the
manager) requests are answered with `503`.

In "dev" mode nothing is verified: every request to `/api/v0`, with any token or with none, is accepted as the
caller `user:dev` of `[api.auth.dev]`. The manager refuses to start in this mode unless the `ENVIRONMENT`
environment variable is `dev`, and logs the warning `API authentication disabled (dev mode)` at every startup.
Never use it on a deployment that others can reach. The control plane (`/_control/v1` on the internal listener)
stays closed in this mode: it only serves services of the platform, and `user:dev` is not one, so every request to
it is answered with `403`. Tenants of a deployment without a platform come from `[[tenancy.bootstrap_tenants]]`.

A caller needs the permission of the operation (`x-permission` in the API spec), otherwise the answer is `403`,
and only reaches the data of the orgs in its scope. With `[tenancy] mode = "single"` the only org is
`default_org_id`: a caller of any other org reaches nothing. With `mode = "multi"` a caller with `org_scope`
"self" reaches its own org and a caller with "subtree" the tenants at and below its org (its own org only when
it is a tenant here). A charge station, a token or an org outside the scope is answered like one that does not
exist (`404`). In "dev" mode with `mode = "multi"` set `[api.auth.dev] org_id` to the org of a tenant: the
default org is not a tenant, so the dev caller would reach nothing.

While the platform has suspended a tenant (`mode = "multi"`), the operations that create or change what the
tenant owns (the ones with the permission `cpms.station.write`, `cpms.token.write`, `cpms.tariff.write`
or `cpms.cdr.write` that do not only read) are answered with `403` and the error `tenant_suspended`. Reading, commands to
charge stations (`cpms.connector.command`) and the station PKI of the tenant (`cpms.pki.manage`: its CA
certificates and the certificates of its charge stations) stay possible, and the charge stations of the tenant connect,
authorize and charge as before. The instance of the manager that the platform called applies a suspension or a
resumption at once, any other instance within `[tenancy] cache_ttl`. A suspended tenant cannot create or register
an OCPI connection (`403 tenant_suspended`); it lists, changes, rotates and closes the connections it has, and they
keep working (see [OCPI](#ocpi)).

A tenant that has ended its contract is cancelled by the platform (`POST /_control/v1/tenants/{orgId}:cancel`,
from active or from suspended). For the API a cancelled tenant is like a suspended one: the same operations are
answered with `403` and the error `tenant_suspended`, and everything else stays possible. Its charge stations
connect, authorize and charge as before, and nothing of the tenant is deleted. Suspending a cancelled tenant
changes nothing: it stays cancelled. `POST /_control/v1/tenants/{orgId}:resume` makes a tenant active again,
whether it was suspended or cancelled. A cancelled tenant is what
[the legal archive](#the-legal-archive-of-a-tenant) is written for, and what
[a purge](#the-purge-of-a-tenant) deletes. A tenant that is being purged (`purging`) or
is purged (`purged`) is the only one whose charge stations are refused; the API answers
its charge stations and every write for it with `404`.

The entitlements that the platform sends with a tenant (`mode = "multi"`) can limit its connectors with
`cpms.connectors.max`. While the `enforcement` of that limit is `hard`, a new charge station is not registered
(`POST /api/v0/cs/{csId}` is answered with `403` and an error that starts with `entitlement_limit_exceeded`),
and a pending charge station is not approved (`POST /api/v0/cs/{csId}/approve`, `409` and the error
`entitlement_exceeded`) when its connectors would go beyond the limit, once the connectors that the active
charge stations of the tenant have reported use up the limit (a pending or decommissioned charge station takes up
nothing). A limit with the
`scope` `subtree` is shared by the org in its `pool_org_id` and the tenants below that org. A `soft` limit
refuses nothing, and a changed limit applies to the next request on every instance of the manager. Only
registering a new charge station is limited: the charge stations that are registered connect, report
connectors and charge as before, and registering one of them again is always possible.

#### Tenant config

With `mode = "multi"` the platform sends a config document with each tenant. Its JSON Schema is
[`tenancy/config_schema.json`](../tenancy/config_schema.json), published as `config_schema` in the manifest
of the control plane; a document that does not fit it is refused (`400`, error `invalid_config`) and nothing
of the request is stored. The settings apply without a restart: at once on the instance of the manager that
the platform called, within `[tenancy] cache_ttl` on any other instance, and for the gateway after its own
`--registry-cache-ttl` on top of that.

| Setting                    | Applies to | Default |
|----------------------------|------------|---------|
| `default_security_profile` | A charge station that is registered through the API without `securityProfile`: `SP1`, `SP2` or `SP3` (stored as `0`, `1`, `2`). A `securityProfile` in the request always wins | `SP2` (TLS with basic auth) |
| `accepted_cert_org_names`  | The organisation names (`O`) that the gateway accepts in the client certificate of a charge station of the tenant (OCPP security profile 3, `securityProfile` `2`), instead of its `--org-name`. The first name is the organization of the client certificates that the admin pages issue | empty: the organisation is not checked |
| `heartbeat_interval_s`     | The interval in the answer to a BootNotification of a charge station of the tenant, 60 to 86400 seconds | `[ocpp] heartbeat_interval` |
| `default_tariff_ref`       | The id of the tariff that a transaction of the tenant is charged with when no other tariff is found for it (see [the tariff of a transaction](#the-tariff-of-a-transaction)) | none |
| `adhoc_emsp_parties`       | The parties that issue the tokens of ad hoc payment, each as country code, `*` and party id (`XX*PAY`), at most 50. A transaction with a token of one of these parties is an ad hoc session, like one with a token of the type `AD_HOC_USER` | empty |
| `onboarding_mode`          | A charge station that connects to a host of the tenant without being registered: `pending_approval` admits it as a pending station that cannot charge until it is approved, `preregistered_only` refuses it (as before there was onboarding) | `pending_approval` |
| `onboarding_open_sp1`      | With `pending_approval`: such a station may connect without TLS and without a password (OCPP security profile 1) | `true` |
| `onboarding_password_sha256` | With `pending_approval`: the base64 encoded SHA-256 hash of the onboarding password, with which such a station may connect (any username, with or without TLS) | none |
| `onboarding_max_pending`   | The most pending charge stations of the tenant, 0 to 10000; a new one beyond it is refused (the gateway answers `429`) | `50` |
| `onboarding_boot_interval_s` | The interval in the answer `Pending` to a BootNotification of a pending charge station, 10 to 86400 seconds | `60` |
| `emsp_max_reservation_s`   | How far ahead a reservation of an eMSP (`RESERVE_NOW` of multi-party OCPI) may end, 0 to 604800 seconds (7 days). With `0` the eMSPs cannot reserve. Reservations that run already stay, and an eMSP can always cancel its own | `86400` (24 hours) |

A tenant that was never sent a config has the defaults, and so has an org that is not a tenant and every org
in `mode = "single"`. The onboarding of charge stations that are not registered only exists for a tenant: in
`mode = "single"`, and for a tenant whose stored config cannot be read, such a station is refused.

An operator approves a pending charge station (`POST /api/v0/cs/{csId}/approve`, with its location and its
EVSEs) or rejects it (`POST /api/v0/cs/{csId}/reject`: it is decommissioned and can no longer connect). An
approved charge station gets a password of its own: by default (`rotate`) a new one is sent to it through the
command queue (OCPP 1.6 `ChangeConfiguration` of `AuthorizationKey`, OCPP 2.0.1 `SetVariables` of
`SecurityCtrlr.BasicAuthPassword`) and it becomes active once it has taken it; until then it may connect with
either password. A charge station that does not take it stays pending (`credentials_failed`) and is approved
again with `manual` (a new password that the answer shows once and that is set on the charge station by hand)
or `keep_onboarding` (it keeps the onboarding password of the tenant, which it shares with the other charge
stations that do so). The new password is stored only as its hash; the command that sends it keeps it until it
is sent (or ends without being sent) and the API never shows it.

What that means for client certificates: for a charge station of a tenant the `--org-name` of the gateway no
longer applies, and a tenant whose `accepted_cert_org_names` is empty or missing (also a tenant without a
config) has no check of the organisation. Until the certificate of a charge station is bound to its station
id and to the certificate authority of its tenant, such a tenant accepts, for each of its charge stations with
OCPP security profile 3, every client certificate that the gateway trusts: a tenant that uses client certificates
should list its organisation names. The gateway keeps checking against its own `--org-name` list where there
is no tenant config to follow: in `mode = "single"`, for a charge station whose org is not a tenant, and for a
tenant whose stored config cannot be read (which is logged as an error; such a tenant has the defaults for
the other settings).

```toml
[api.auth]
mode = "jwt"
jwks_url = "http://platform.internal:8080/.well-known/jwks.json"
```

### Bootstrap tenants

Each `[[tenancy.bootstrap_tenants]]` table is one tenant. The manager does not start when one of them is not valid
or clashes with another tenant.

| Key       | Type             | Description                                                                              |
|-----------|------------------|------------------------------------------------------------------------------------------|
| org_id    | string           | Id of the org (lowercase UUID)                                                           |
| slug      | string           | Name of the tenant in URLs, `^[a-z0-9-]{3,32}$`. Cannot be changed once the tenant exists |
| org_key   | string           | Prefix of the station keys of the tenant, `^[a-z0-9]{4,8}$`. Cannot be changed once the tenant exists |
| hostnames | array of strings | Hosts that the charge stations of the tenant connect to: lowercase DNS names without a port. A host belongs to one tenant |

e.g.

```toml
[tenancy]
mode = "multi"

[[tenancy.bootstrap_tenants]]
org_id = "0193b2c4-0000-7000-8000-000000000001"
slug = "acme"
org_key = "acme"
hostnames = ["acme.ocpp.example.com"]
```

### Internal TLS

The lookups of the gateway (`/_internal/v1` on the internal listener) give the password hashes and the trust of the
charge stations of every tenant. With `[api.internal_tls]` the internal listener speaks TLS (1.2 or newer) and the
internal API answers only a client certificate of the gateway: a certificate that chains to a CA of
`client_ca_files` and whose identity (one of its URI SANs, one of its DNS SANs or its common name, looked at in this
order and compared exactly) is one of `gateway_client_names`. Every other request below `/_internal/v1` is answered
with `403` `{"status":"Forbidden","error":"client certificate required"}`. A client certificate is asked for but
not required on the listener: the health check, the metrics, the OpenAPI document and the control plane (with its
token) are served without one. A certificate that is given and does not chain to a CA of `client_ca_files` fails the
TLS handshake.

```toml
[api.internal_tls]
cert_file = "/etc/maeve/internal-tls/tls.crt"
key_file = "/etc/maeve/internal-tls/tls.key"
client_ca_files = ["/etc/maeve/internal-ca/ca.crt"]
gateway_client_names = ["spiffe://example.org/maeve-gateway"]
```

* With `[tenancy] mode = "multi"` the section is required: the manager does not start without it, unless the
  `ENVIRONMENT` environment variable is `dev`, where it logs the warning `internal API is unauthenticated (dev mode)`
  instead. Single-tenant mode works with and without it.
* The manager does not start when the section has no `gateway_client_names`, no `cert_file`, `key_file` or
  `client_ca_files`, or when one of the files cannot be read or used (a key that does not belong to the
  certificate, a CA file without a certificate). The message names the key of the setting.
* `cert_file` and `key_file` are read again when they change, checked at most once a minute when a client connects,
  so a renewed certificate is served without a restart. A pair that cannot be used (a file that is half written, a
  key of another certificate) is not served: the last good certificate stays and a warning is logged until the next
  check.
* `client_ca_files` is read at startup only: to add or replace a CA, restart the manager (put the new CA next to the
  old one first, so that the certificates of both are accepted while the gateway changes over).
* The gateway calls the manager at an `https://` address with `--manager-client-cert`, `--manager-client-key` and
  `--manager-ca-cert` (see [the gateway](../../docs/gateway.md#calls-to-the-manager)). How the certificates are issued
  and renewed in a deployment, and the local certificates (`make internal-certs` in `config/certificates`), are
  described in [the manager documentation](../../docs/manager.md#internal-tls-between-the-gateway-and-the-manager).

### OCPI

The `[ocpi]` section turns the OCPI server on, at `addr`. Without it the manager serves no OCPI. It runs in one of
two modes:

* `legacy` (the default, and what a section without `mode` is): the single-party OCPI 2.2 server of before, with
  `external_url`, `country_code` and `party_id`.
* `multi_party`: an OCPI 2.2.1 server for the CPO parties of every tenant. The legacy keys are not needed, and the
  legacy routes of the API that register OCPI parties answer `404` as they do without OCPI.

```toml
[ocpi]
mode = "multi_party"
addr = ":9411"
public_url_template = "https://{slug}.ocpi.example.com"

[ocpi.peer]
egress_proxy_url = "http://egress-proxy.example.com:3128"
internal_host_suffix = ".ocpi.example.com"

[ocpi.tokens]
keys = "env:OCPI_TOKEN_KEYS"   # "k1:<base64 of 32 bytes>,k2:..."
active_key = "k1"
```

In `multi_party` mode:

* The host of a request names the tenant: it must be one of the hostnames that the platform sent with the tenant
  (the public URL of the template for its slug, e.g. `acme.ocpi.example.com`). The first segment of the path names
  the CPO party of the tenant: `/{country code}{party id}/cpo/versions`, e.g. `/DEACM/cpo/versions`, in any case.
  An unknown host, an unknown party, a party that is not `active` and a tenant whose data is being purged or was
  purged are answered with a plain `404`. A suspended or a cancelled tenant is served: roaming is charging.
* The parties are those of the tenant document that the platform puts (`PUT /_control/v1/tenants/{orgId}`), with
  the role `CPO`, including the internal identities with the country code `XX`.
* A request needs the token of a connection of the party of its path (`Authorization: Token <base64 of the
  token>`; a token that is not base64-encoded works too). A token of another party, also of the same tenant, a
  connection that is suspended, closed or failed, and a token A that expired (`token_a_lifetime`) are answered
  `401`. A token A works only for the registration: `GET /versions`, `GET /2.2.1` and the credentials module
  (`POST /2.2.1/credentials` registers; `PUT` and `DELETE` answer `405` until then). The token of a suspended
  connection works only for `GET`, `PUT` and `DELETE /2.2.1/credentials`: the peer can still read, change and end
  its registration.
* `GET /{party}/cpo/2.2.1` lists the modules of the party with their URLs, and the credentials module
  (`/{party}/cpo/2.2.1/credentials`, both `SENDER` and `RECEIVER`) runs the registration of OCPI 2.2.1 in both
  directions. The platform manages the connections through the API (`cpms.roaming.read` to read,
  `cpms.roaming.write` for the rest):
  * `GET /api/v0/ocpi/parties` lists the parties of an org with their `versions_url`;
  * `POST /api/v0/ocpi/parties/{partyRef}/connections` creates a `pending` connection and returns token A (this
    once) and the versions URL of the party, for the peer to register with;
  * `POST /api/v0/ocpi/parties/{partyRef}/connections:register` registers with a peer from its versions URL and its
    token A; a failure keeps the connection as `failed` and answers `502`;
  * `GET /api/v0/ocpi/parties/{partyRef}/connections`, `GET`, `PATCH` (name, disabled modules, suspend and resume)
    and `DELETE` (closes it, telling the peer) `/api/v0/ocpi/connections/{connectionId}`, and
    `POST /api/v0/ocpi/connections/{connectionId}:rotate-token`.

  No answer holds a token but token A of a create, and no token is logged, put into an event or into
  `last_error`. A connection of the kind `internal` (a peer of the platform) needs `internal_host_suffix`: every
  URL of such a peer must have a host that ends with it; without the setting the kind is refused. The changes of
  the connections are the events `ocpi.connection.established`, `ocpi.connection.failed` and
  `ocpi.connection.closed` (see [Domain events](#domain-events)). The calls to a peer of one registration,
  rotation or closing take at most 30 s together; a registration goes on when the caller of the API goes away.
  During a rotation the old and the new token of the peer both work. The old one stops when the peer takes the
  new credentials; when the peer refuses them (HTTP 4xx or an OCPI error status) the new one stops instead; when
  the peer does not answer in time or answers HTTP 5xx, both keep working until the next rotation, new
  credentials of the peer or the close of the connection (`last_error` says so).
* The locations module (`/{party}/cpo/2.2.1/locations`, `SENDER`) serves the locations of the party: the list
  (`date_from`, `date_to`, `offset`, `limit` and the `Link` header of OCPI pagination), a location, an EVSE and a
  connector. A peer sees the locations with `publish` on; a connection of the kind `internal` sees all of them. A
  deleted location or EVSE stays in the tables (`deleted_at`) with its connectors: it is served with its EVSEs
  `REMOVED`, and the API of the assets no longer shows it. A location created again with its OCPI id, or an EVSE
  with its OCPP EVSE id, comes back with its id. A deleted connector is gone. An EVSE without connectors is left
  out. Once a location is in the OCPI location index (the first change or status of the location that the
  manager handled for an OCPI party, or a `:sync`), a peer may have it under its `ocpi_id` and party: the API of
  the assets then refuses to change its `ocpi_id` or its `party_ref` (`409 ocpi_id_published`). The transfer of its
  station to another org still moves it; the peers of the old party keep it as they last got it. A suspended or
  cancelled tenant is served, like every other module; a connection with the module disabled gets `404`.
  The `tariff_ids` of a connector have the OCPI id of the tariff that a session of the peer would start with
  now (see [the tariff of a transaction](#the-tariff-of-a-transaction); no token group is looked at, and the ad
  hoc tariff of the connector comes first only for the ad hoc connection of the next item). A tariff that the
  connection cannot read is left out, and no other tariff is named in its place.
* The tariffs module (`/{party}/cpo/2.2.1/tariffs`, `SENDER`) serves the tariffs of the party that are not
  deleted, each as the OCPI Tariff of its current version (see [the tariffs](#tariffs-and-token-groups) for how the
  extensions are said), with `date_from`, `date_to`, `offset`, `limit` and `Link`; `last_updated` is when the
  version was stored. Every peer of the party sees the same tariffs. Only those of the type `AD_HOC_PAYMENT` are
  for one connection alone: that of the kind `internal` with the purpose `adhoc`, which sells the ad hoc sessions
  of the platform.
* The changes are pushed to the peers (`[ocpi.push]`): a change of a location, an EVSE or a connector (the event
  `location.updated`) queues a `PUT` of the location, and a change of the status of a connector or of the
  connection of a station queues a `PATCH` of the status of its EVSEs, for every `connected` connection whose
  peer takes the module (a `RECEIVER` endpoint, module not disabled) and that sees the location. A location
  whose `publish` is turned off gets a last `PUT` (`publish: false`) to every peer. The `PUT` of a location with a
  tariff that starts or ends later queues another one for that time. A new or changed tariff (`tariff.updated`) is
  a `PUT` of the tariff, and a deleted one (`tariff.deleted`), or one that got the type `AD_HOC_PAYMENT`, a `DELETE`
  at the peers that saw it before; a peer that does not know it has nothing to delete. A new version that is valid
  at other times or has another type, and another default tariff of the tenant
  (`tenant.default_tariff_changed`), write a `location.updated` event for every location whose `tariff_ids` can
  change, in one transaction for each 200 locations. A suspended connection keeps
  its pushes until it is connected again; a closed one drops them. Pushes of one object go in their order; the
  queue keeps one pending push of an object, so twenty changes of a status in a row make one call. A peer that
  does not know an EVSE of a `PATCH` gets the whole location. A push that fails is tried again with a growing
  wait; one that the peer refuses (`4xx`, an OCPI error status) is `failed` at once, any other one when it still
  fails `max_age` after it was queued. The pushes of a suspended or cancelled tenant are sent; those of a tenant whose
  data is being purged are dropped. The changes come from the domain events through the durable consumer
  `consumer_durable` of the stream of `[events]`: without NATS or with events disabled only the sync below
  pushes (a warning says so at the start). The consumer starts at the events that come after it was created.
  The API:
  * `POST /api/v0/ocpi/connections/{connectionId}:sync` with `{"module": "locations"}` queues a `PUT` of every
    location of the party that the connection sees (`202`, with how many), with `{"module": "tariffs"}` one of
    every tariff that it sees, with `{"module": "cdrs"}` a `POST` of
    every CDR of the party for the eMSPs of the connection that was never delivered (through a hub, of the
    sessions that came through it), and with `{"module": "tokens"}` or `{"module": "hubclientinfo"}` pulls the
    tokens of the peer or the parties of the hub (see below); `409` when the connection is not `connected` or its
    peer does not take (or offer) the module, or when the pushes are off (not for the two that are pulled);
  * `GET /api/v0/ocpi/connections/{connectionId}/pushes?status=pending|failed&limit=` lists the queued pushes
    with their tries and last error, and `POST /api/v0/ocpi/connections/{connectionId}/pushes/{pushId}:retry`
    queues a failed one again (`409` when it is not failed).
* The sessions and cdrs modules (`/{party}/cpo/2.2.1/sessions` and `/cdrs`, `SENDER`) serve the sessions and
  the CDRs of the roaming tokens at the locations of the party, as they were last pushed (`date_from`, `date_to`,
  `offset`, `limit`, `Link`). A peer sees those of its EMSP roles, also when they came through another
  connection of it. Through a hub, a party sees its own that came through this hub, and the hub itself (its code
  in the `OCPI-from` headers) all that did. `PUT /sessions/{session_id}/charging_preferences` answers `NOT_POSSIBLE`;
  a session that the peer does not see is `404` with `2003`. The sessions come from the domain events
  `session.started`, `session.updated` and `session.completed`, and the CDRs from `cdr.created`, through the
  consumer of `[ocpi.push]`: a transaction at a location of an OCPI party of its org whose token an eMSP
  authorized there (an authorization that has not expired and that no other session took, the newest first) or
  sent for the party is an OCPI session with the id of its own; the session of a local token is not one. A new
  session and its end are a `PUT` to the eMSP of the token (`OCPI-to-*`, also through a hub); the changes while
  it runs are one `PATCH` (without the charging periods) at most every `push_min_interval`, and a session whose
  rendering did not change is not written or sent. Every CDR of such a session (also the credit CDR and the new
  CDR of a correction) is a `POST` of the CDR with its OCPI id, as it was rendered when it was made; it is never
  given up while it fails (not even after `max_age`), and the `Location` header of the answer is kept. The
  `tariffs` of a CDR have the version of the tariff that it was priced with, also when the tariff was changed or
  deleted since; a CDR with the fallback price, or stored before the manager sent tariffs, has none. The charging
  periods name the tariff by its OCPI id, those of a session only when the peer can read it. The transactions,
  the CDRs and the charge stations are never changed by this, and an error only makes the event come again later.
  Without NATS nothing is projected and the GETs serve what was stored. The sessions and CDRs of a suspended or cancelled tenant are projected, served and pushed; nothing
  new is projected for a tenant whose data is being purged. The authorizations, and the commands that
  eMSPs sent, are deleted a week after they were made, once a day; the reservations of eMSPs a week after they
  expired.
* The tokens module (`/{party}/cpo/2.2.1/tokens/{country_code}/{party_id}/{token_uid}?type=`, `RECEIVER`) takes the
  tokens of the drivers of the eMSPs: `PUT` stores one, `PATCH` changes fields of one (`404` with `2004` when it is
  not there) and `GET` answers one. An eMSP reaches the tokens of its own parties only; through a hub, those of
  the party of the `OCPI-from` headers. The hub itself, which sends on the tokens of its eMSPs with its own code in
  these headers (a broadcast), reaches those of every party that may send through it. The tokens belong to the
  party that the connection is one of, and the uid is compared without case. A token with an older `last_updated`
  than the stored one changes nothing. The manager also pulls the list of the tokens of a peer with a `SENDER` endpoint for them: all of it after a
  registration, and what changed since the start of the last pull that ended without an error every
  `token_pull_interval` (the job `ocpi-token-pull`) and on a `:sync` with `{"module": "tokens"}`, which works
  with `[ocpi.push] enabled = false` too and goes on in the background after a minute. A pull that fails keeps
  what it stored, is in the `modules` of the connection and is tried again within 15 minutes. A link to the next
  page is followed only on the scheme and host of the tokens module of the peer. The tokens of a connection are
  deleted when it is closed. `GET /api/v0/ocpi/connections/{connectionId}/tokens?offset=&limit=` lists them, with
  their number in `X-Total-Count`. The uid of a token is not in the request log of
  the OCPI server, and the log and the traces of the manager have only the last 4 characters of the uid of a card.
* A token that the token store of the org does not have may be one of an eMSP (OCPP 1.6 `Authorize`,
  `StartTransaction` and `StopTransaction`; OCPP 2.0.1 `Authorize` and `TransactionEvent`), also when the tenant is
  suspended or cancelled. The party is the one of the location of the EVSE; a charge station without a location in
  the asset model works as before. In this order:
  * An authorization of the token at the station that no session took yet: accepted. So an `Authorize` and the
    start after it ask once.
  * A token that an eMSP sent on a `connected` connection of the party, the newest first. One that is not `valid`
    is refused, and so is one at a location that the connection does not see (`publish = false`): its eMSP could
    not know the place of the session. `ALWAYS` and `ALLOWED` are accepted at once. For `ALLOWED_OFFLINE` and
    `NEVER` the eMSP is asked (`POST` on its tokens module, with the location and the EVSE); when it does not
    answer, `ALLOWED_OFFLINE` is accepted and `NEVER` refused.
  * A token that no eMSP sent: the hub of the party is asked, unless `hub_fallback = false` or the charge station
    accepts any token. Without a hub the token is unknown, as before.

  A peer that does not answer (a timeout, no connection, HTTP 5xx) is not asked for 30 seconds by this replica: the
  answer is then the one of a peer that does not answer. A token that an eMSP allows is accepted only once its
  authorization is stored, which gives the session and the CDR to that eMSP, with its `authorization_reference`.
  Nobody is asked about a token that stops a transaction, or that a station presents again during one. The
  statuses `BLOCKED`, `EXPIRED`, `NO_CREDIT` and `NOT_ALLOWED` are `Blocked`, `Expired`, `NoCredit` and
  `NotAtThisLocation` in OCPP 2.0.1 (`Invalid` for the last two in 1.6), with the text of the eMSP for the driver
  in 2.0.1. The charge station may keep only a token with the whitelist `ALWAYS`: every other answer expires at
  once. With `allow_any_token` a token that its eMSP refuses is accepted as an unknown one is.
  A session of an eMSP has the tariff that the `tariff_ids` of the connector name for the peer (the override tariff
  of a token group with a matching prefix is not used), no session rule refuses or stops it, and its CDR has the
  token of the eMSP. The tokens are authorized with `[ocpi.push] enabled = false` too, but then no session or CDR
  is made for the eMSP: turn the pushes off only on replicas next to others that have them.
* The commands module (`POST /{party}/cpo/2.2.1/commands/{command}`, `RECEIVER`) takes `START_SESSION`,
  `STOP_SESSION`, `UNLOCK_CONNECTOR`, `RESERVE_NOW` and `CANCEL_RESERVATION` of the eMSPs for OCPP 1.6 and 2.0.1
  charge stations, also when the tenant is suspended or cancelled. An `ACCEPTED` command is a command
  of the command queue (`[commands]`) with the actor `ocpi:{connectionId}`.
  * The `response_url` must have the scheme, the host and the port of the versions URL or of an endpoint of the
    connection (`2001` otherwise): the call to it carries the token of the connection. It is never logged.
  * The token must be one of the eMSP that sends the command. Whether it is `valid` is up to that eMSP, and the token
    is not stored. It is authorized at the station until `ocpi.authorization.ttl` after the `result_timeout`, and
    for a reservation until its `expiry_date`, in both cases for at least 15 minutes. The session has the
    `auth_method` `COMMAND` and the `authorization_reference` of the command (one of ours when it has none).
  * A `START_SESSION` or `RESERVE_NOW` of a hub itself is one of the eMSP of its token, when that may send through
    the hub: the session, the CDR and the result go to this eMSP. A hub does not own the sessions and reservations
    of its eMSPs, so it cannot stop or cancel them.
  * A location that the connection does not see is unknown (`2003`). The answer is `REJECTED`, with a
    `message`, for a station that is offline, has not started yet or may not charge, for an EVSE that is planned or
    deleted, and without an `evse_uid` at a location with more than one EVSE (a reservation takes any EVSE when all
    are of one station).
  * A uid that a token of the org has too is `REJECTED`: the station would charge the token of the org.
  * An eMSP stops, unlocks and cancels only what is its own: a session of another eMSP is `UNKNOWN_SESSION`, a
    reservation of another eMSP is unknown, and no connector is unlocked while a session of somebody else runs at
    the EVSE.
  * A `RESERVE_NOW` with the id of a reservation that runs replaces it at the same station and is `REJECTED` at
    another one. A reservation costs nothing. It is `REJECTED` when it ends further ahead than
    `emsp_max_reservation_s` of the tenant config (24 hours by default), and `NOT_SUPPORTED` when that is `0`.
  * An OCPP 1.6 `idTag` has at most 20 characters: a longer uid is sent as an alias (`O` and 19 characters). The
    sessions and the CDRs have the uid of the token.
  * The result is a `POST` of a `CommandResult` to the `response_url`: `ACCEPTED`, `REJECTED`, `EVSE_OCCUPIED`,
    `EVSE_INOPERATIVE`, `UNKNOWN_RESERVATION`, `NOT_SUPPORTED`, or `FAILED` for any other answer of the charge
    station, whose text is not passed on. `TIMEOUT` is a station that did not answer within
    `commands.response_timeout`, and any command without an answer after `result_timeout` (the job `commands-sweep`).
    An eMSP gets one result: an answer that comes later changes nothing for it. This needs neither NATS nor the
    domain events.
  * A start or a reservation that the station refuses, and a reservation that is cancelled, do not authorize the
    token any more. After a `TIMEOUT` they still do: the station may start all the same.
  * A driver waits for the result, so it does not wait for the other pushes: it leaves within `poll_interval` of the
    answer of the station. It is sent again after no answer and HTTP 5xx, until `callback_max_age`; any other answer
    of the peer is final. The result for a connection that is suspended waits as long, for one that is closed it is
    dropped. It goes only to a `response_url` that is still one of the connection.
  * With `[ocpi.push] enabled = false` a replica leaves the results to the others. When no replica sends, the eMSPs
    get none and take their commands for timed out; the results stay in the push queue, and the first replica that
    sends drops those older than `callback_max_age`.
* The hubclientinfo module (`/{party}/cpo/2.2.1/hubclientinfo/{country_code}/{party_id}`, `RECEIVER`) takes the
  parties that are connected to a hub: `PUT` stores one, for its role, and `GET` answers one (`404` with `2003` when
  it is not there; one with several roles as `EMSP` first). Only a connection of the kind `hub` has the module, any
  other is answered `2000`. A party with an older `last_updated` than the stored one changes nothing;
  without `last_updated` it is the time of the request. The manager also pulls the whole list of a hub with a
  `SENDER` endpoint for it: after a registration, once a day (the job `ocpi-hub-client-info-pull`) and on a `:sync`
  with `{"module": "hubclientinfo"}`. An entry that is not valid is skipped, and a party that the list no longer
  names stays: a hub suspends a party, it does not delete it. A pull that fails is in the `modules` of the
  connection and is tried again within 15 minutes.
  `GET /api/v0/ocpi/connections/{connectionId}/hub-parties?offset=&limit=` lists the parties, with their number in
  `X-Total-Count`.
* `X-Request-ID` and `X-Correlation-ID` are taken from the request (new ones when it has none) and sent back with
  the answer and logged. The functional modules check and set the routing headers (`OCPI-from-*`, `OCPI-to-*`);
  the configuration modules (versions, credentials and hubclientinfo) have none. `OCPI-to-*` is the party of the
  path or left out, and `OCPI-from-*` a party of the connection or left out (`2001` otherwise).
* A request through a hub must have `OCPI-from-*`. The hub itself may send, and every party of its list in any
  role, unless it is `SUSPENDED` in all of them. A party that is `OFFLINE` in the list may send: its request shows
  that it is online. Any other sender is refused (`2001`, "unknown sender party"), and the list of the
  hub is pulled in the background then, at most once in 5 minutes, so that a party that is new at the hub gets in
  soon. Until the whole list of the hub was pulled once, a party that is missing in it may send too, because single
  parties that the hub pushed say nothing of the others. That is always so for a hub that offers no list to pull. The
  log has one warning for each such party.
* What the manager sends has the party that it is for in `OCPI-to-*`: sessions, CDRs, the results of commands and
  the question about a known token go to the eMSP, also through a hub. Locations and tariffs go to the hub itself,
  which sends them to its parties, and so does the pull of the tokens. The question about a token that nobody sent
  has no `OCPI-to-*`: the hub finds the eMSP. The status of a party at the hub holds nothing back: when the hub
  answers that it does not reach the party (`4001` to `4003`), a session or a CDR is tried again. The result of a
  command is not, as for any other answer below HTTP 5xx.
* The guide [Connecting OCPI peers](../../docs/ocpi-roaming-onboarding.md) says how to connect an eMSP or a hub and
  how to test every module with it.
* Every call to a peer goes through `egress_proxy_url`, never follows a redirect, goes to `https://` URLs only
  (unless `allow_http`) and reads at most `max_response_bytes` of the answer. The tokens that the manager calls
  the peers with are stored sealed (AES-256-GCM) with the key `active_key` of `keys`; tokens that peers call the
  manager with are stored as hashes only. To change the key, add a new one to `keys` and make it `active_key`:
  the tokens sealed with the old key are still read while it is in `keys`.
* The manager does not start when `public_url_template` is missing or has no `{slug}` in its host, when there is
  no egress proxy and `allow_direct` is not set, when `active_key` is missing, or when the keys cannot be read or
  are not right (a key that does not have 32 bytes, an `active_key` that is not among them). The message names the
  key of the setting and never shows a key. The Firestore storage has no OCPI parties: `multi_party` does not start
  with it.
* A request that is refused by its content is answered with HTTP 200 and the OCPI status code (`2000` to `2004`), as
  OCPI 2.2.1 asks for: look at the `status_code` of the answer, not at the HTTP status. An HTTP error says that the
  request did not get that far: `400` for a body that is not JSON, `401` for a token, `404` for an object, a module or
  a URL that does not exist, `405`, `413`, and `500` for a failure of the manager. The log has a line "ocpi: a request
  was refused" with the `ocpi_status`, the `connection_id` and the `request_id` for each answer that is not a success.
* `maeve_ocpi_requests_total{module,method,status_code}` counts the requests of the peers by module, method and
  the OCPI status code of the answer (`none` for a plain `404`).
* `maeve_ocpi_push_total{module,outcome}` counts the pushes by outcome (`delivered`, `retried`, `failed`,
  `skipped`), `maeve_ocpi_push_due` is the number of due pushes (counted every minute) and
  `maeve_ocpi_push_latency_seconds{module}` is the time from the queueing of a push to its delivery.

## Transport settings

This section consists of a `type` parameter and a set of parameters specific to that type prefixed by the type name.
The type is `nats` (the default) or `mqtt`; the gateway must use the same transport (its `--transport` flag,
see [docs/gateway.md](../../docs/gateway.md)).

e.g.

```toml
[transport]
type = "nats"

[nats]
urls = ["nats://nats.example.com:4222"]
```

To run with MQTT instead, select it here and start the gateway with `--transport mqtt`. The MQTT
settings have defaults (broker `mqtt://localhost:1883`, prefix `cs`), so `type = "mqtt"` alone is
enough for a local broker:

```toml
[transport]
type = "mqtt"
mqtt.urls = ["mqtt://mqtt-server.example.com:1883"]
```

### MQTT

Configures the MQTT transport.

| Section | Key                 | Type             | Description                                            |
|---------|---------------------|------------------|--------------------------------------------------------|
| mqtt    | urls                | array of strings | List of MQTT broker URLs, e.g. [mqtt://localhost:1883] |
| mqtt    | prefix              | string           | MQTT topic prefix, e.g. "cs"                           |
| mqtt    | group               | string           | MQTT subscriber group name, e.g. "manager"             |
| mqtt    | connect_timeout     | string           | MQTT connection timeout, e.g. "10s"                    |
| mqtt    | connect_retry_delay | string           | MQTT connection retry delay, e.g. "1s"                 |
| mqtt    | keep_alive_interval | string           | MQTT keep alive interval, e.g. "10s"                   |

### NATS

Configures the NATS transport (`type = "nats"`). The manager subscribes to
`<subject_prefix>.in.<ocpp16|ocpp201>.<org_key>.<station>` in a queue group, so that each
message is handled by one manager replica, and publishes to
`<subject_prefix>.out.<ocpp16|ocpp201>.<org_key>.<station>`. A station key without an org
part (single tenancy mode) uses `_` as `<org_key>`; the station id is one subject token in
which every byte outside `[A-Za-z0-9_~:@=+-]` is written as `%XX`. The connection itself
is configured in the [`[nats]`](#nats-connection) section. This is the default transport.
The gateway uses the same subjects; its `--nats-subject-prefix` must match `subject_prefix`.

| Section | Key            | Type    | Description                                                                                          |
|---------|----------------|---------|------------------------------------------------------------------------------------------------------|
| nats    | subject_prefix | string  | First token of the subjects, default "ocpp"                                                          |
| nats    | queue_group    | string  | Queue group of the manager replicas, default "maeve-manager"                                         |
| nats    | workers        | integer | Messages handled at the same time per OCPP version (1 to 1024), default 16; one station stays in order |

```toml
[transport]
type = "nats"
nats.queue_group = "maeve-manager"

[nats]
urls = ["nats://nats.cpms.svc:4222"]
creds_file = "/vault/secrets/nats.creds"
tls_ca_file = "/vault/secrets/nats-ca.pem"
```

### NATS connection

The `[nats]` section configures the one connection to NATS that the manager opens when
something uses NATS: the NATS transport, the relay of the domain events (see
[Domain events](#domain-events)) or the leases of the background jobs (see
[Background jobs](#background-jobs)). It is only read and validated then.

Credentials and keys are files: in Kubernetes they come from the secret store and are
mounted into the pod; the TOML only holds their paths. `user`, `password` and `token` are
meant for local development. Secrets are never logged.

| Section | Key            | Type             | Description                                                                                 |
|---------|----------------|------------------|---------------------------------------------------------------------------------------------|
| nats    | urls           | array of strings | NATS server URLs, default ["nats://localhost:4222"]                                         |
| nats    | name           | string           | Client name shown in NATS monitoring, default "maeve-manager"                               |
| nats    | creds_file     | string           | File with the user JWT and nkey seed (production)                                           |
| nats    | nkey_seed_file | string           | File with an nkey seed, for servers that authenticate nkeys without JWTs                    |
| nats    | user           | string           | User name (local development)                                                               |
| nats    | password       | string           | Password (local development)                                                                |
| nats    | token          | string           | Token (local development)                                                                   |
| nats    | tls_ca_file    | string           | CA certificates that sign the certificate of the server                                     |
| nats    | tls_cert_file  | string           | Client certificate, together with `tls_key_file`                                            |
| nats    | tls_key_file   | string           | Key of the client certificate, together with `tls_cert_file`                                |
| nats    | connect_timeout | string          | Timeout of one connection attempt, default "5s"                                             |
| nats    | reconnect_wait | string           | Pause between two connection attempts, default "2s"                                         |
| nats    | max_reconnects | integer          | Connection attempts after the connection is lost or the first attempt fails, default -1 (forever) |

The manager does not fail when NATS cannot be reached at startup: the connection keeps
trying in the background, but the transport needs the server within 5 seconds to register
its subscriptions, otherwise the manager stops with an error.

The NATS server accepts messages up to its `max_payload` (1 MiB by default). An OCPP
message above it cannot be published: the manager logs `message is larger than the max
payload of the NATS server` with the sizes. Raise `max_payload` on the server if stations
send larger frames.

### Domain events

The manager stores its domain events in a transactional outbox, in the transaction of the
change they describe, and a background job (`outbox-relay`) publishes them to JetStream in
outbox order:

* subject `<subject_prefix>.<type>.<org_id>`, e.g. `cpms.session.completed.<org_id>`;
* body: a CloudEvents 1.0 JSON envelope (`Content-Type: application/cloudevents+json`)
  with `source` "urn:cpms", `type` "cpms.<type>", `subject` the URN of the resource and
  the extensions `orgid`, `actor` and `traceparent` (when the change had a trace);
* header `Nats-Msg-Id` = event id: within the duplicate window of the stream (2 minutes
  for the stream that `ensure_stream` creates) a message that a retry sends again is
  not stored twice. Consumers must still be idempotent: delivery is at least once.

An event is marked published only after JetStream acknowledged it (5 s timeout per
message). A publish that fails stops the batch; the event and the later ones stay in the
outbox and the next run starts with it, so events never overtake each other. Charging is
never blocked: nothing on the OCPP path waits for JetStream, and an outage of NATS or of
the stream leaves the events in the outbox and logs the failed runs (`job failed`,
`job=outbox-relay`).

At startup the manager creates or updates the stream (`ensure_stream = true`, local
development: limits retention, file storage, oldest events discarded) or checks that it
exists and captures `<subject_prefix>.>` (`ensure_stream = false`, production, where the
stream is provisioned by the infrastructure and the NATS user of the manager only needs
publish rights on `<subject_prefix>.>`). A stream that is missing or cannot be created,
or NATS not being connected at startup, is logged as an error and does not stop the
manager; the relay keeps trying and publishes as soon as the stream exists.

A second job (`outbox-purge`) deletes the events published more than `outbox_retention`
ago. The metrics `maeve_outbox_published_total` and `maeve_outbox_publish_errors_total`
are served on `/metrics`.

The platform can read the published events again from the outbox with
`GET /_control/v1/events?after=<cursor>` on the internal listener: the same CloudEvents, in
the order in which they were published, for the org of its token and, with the org scope
`subtree`, the orgs below it that are tenants here. The cursor is `next_cursor` of the
previous page (`0` for the oldest event that is kept). With Firestore storage it answers
`501`. The actor of an event caused through `/api/v0` (or `/_control/v1`) is the subject
of the token of the caller.

The OCPI connections of `[ocpi] mode = "multi_party"` write `ocpi.connection.established` (a
registration or an update of the credentials, in either direction: `reason` is
`registered` or `updated`), `ocpi.connection.failed` (a registration with a peer that
failed, with the reason) and `ocpi.connection.closed` (`by` is `peer` or `us`), with the
party and the roles of the peer and never a token. `ocpi.module.sync_failed` is written when the
pushes of a module of a connection failed `sync_failed_after` times in a row, and when a push
is failed for good, with the connection, the module, the object and the error.

A `PUT` of a tenant through the control plane whose config names another `default_tariff_ref`
than before writes `tenant.default_tariff_changed` with `tariff_id` and `previous_tariff_id`
(`null`: none).

```toml
[events]
ensure_stream = true  # local development only
```

### Background jobs

The manager runs its periodic work as named jobs: `sync-settings`, `sync-certificates`
and `sync-triggers` (send what is pending to the charge stations, every `sync_interval`),
`reservation-expiry`, `connectivity-sweep` (not with Firestore storage), `outbox-relay`
(when the relay is enabled), `outbox-purge`, `commands-sweep`, `commands-purge` and
`cdr-sweep` (these four not with Firestore storage), `message-log-maintenance` (every
hour, not with Firestore storage, see [the message log](#the-message-log)),
`status-history-prune` (every 24 hours, not with Firestore storage, see
[the status history](#the-status-history)), `presence-rollover` (every minute; it has
work to do once a UTC day) and `presence-prune` (every hour), both not with Firestore
storage, see [the presence ledger](#the-presence-ledger), `pki-rotate` (every hour,
only with a `[pki] key_backend` that creates keys, see
[the CAs of the tenants](#the-cas-of-the-tenants)), `files-retention` (every hour,
only with `[files] enabled`, see [the file store](#the-file-store)),
`ocpi-token-pull` (every 15 minutes, or every `token_pull_interval` when that is shorter)
and `ocpi-hub-client-info-pull` (every 15 minutes), both only with
`[ocpi] mode = "multi_party"`, see [OCPI](#ocpi), and
`tenant-data-jobs` (every 30 seconds, only with `[files] enabled` or
`[legal_archive] enabled` and not with Firestore storage, see
[the export of the data of a tenant](#the-export-of-the-data-of-a-tenant) and
[the legal archive of a tenant](#the-legal-archive-of-a-tenant)).
A job runs
one interval after it starts, then one interval after the end of each run. A run that
fails or panics is logged (`job failed`, `job panicked`) and the next one runs as usual.

With `runner = "nats_kv"` (the default) several instances of the manager share the jobs:
each job runs on one instance at a time, the one that holds its lease, the key
`job.<name>` in the KV bucket `lease_bucket`. Different jobs can run on different
instances. An instance takes a free lease (a create that only succeeds when the key is
absent, deleted or expired), renews it every third of `lease_ttl`, and deletes it when it
stops; both only succeed while the key still has the revision of its own last write, so
an instance never extends or deletes the lease of another. An instance that cannot renew
a lease (NATS unreachable, the lease taken over) cancels the job at once, and at the
latest one renewal interval before the lease could expire, starts no further run, and
tries to take the lease again every renewal interval. When an instance stops or loses
NATS, another one takes its jobs over within about one `lease_ttl`. A job that ignores
the cancellation can still be running when another instance starts it.

Charging is never blocked: the jobs run in the background, and an outage of NATS only
stops the jobs (logged as `job lease lost` and `job lease not available`) until the
leases can be taken again. A bucket that is missing or cannot be created at startup, or
NATS not being connected then, is logged as an error and does not stop the manager.

In production the bucket (TTL `lease_ttl`, history 1, file storage, 3 replicas) is
provisioned by the infrastructure together with the event stream, and the NATS user of
the manager needs read and write access to that bucket only. Use `runner = "local"` only
for a single instance: with several instances every job would run on all of them, and
every pending setting would be sent once per instance.

```toml
[jobs]
ensure_bucket = true  # local development only
```

## Service settings

The following types of service can be configured, each service has its own section:
* [`storage`](#storage) - configures the backing store will be used
* [`contract_cert_validator`](#contract-certificate-validator) - configures how contract certificates will be validated
* [`contract_cert_provider`](#contract-certificate-provider) - configures how contract certificates are provided
* [`charge_station_cert_provider`](#charge-station-certificate-provider) - configures how charge station certificates are provided
* [`tariff_service`](#tariff-service) - configures how tariffs are calculated

Each section consists of a `type` parameter and a set of parameters specific to that type prefixed by the type name.

e.g.

```toml
[storage]
type = "firestore"
firestore.project_id = "my-google-project"
```

### Storage

There are two storage implementations:
* [`firestore`](#firestore) - Google Firestore
* [`in_memory`](#in-memory) - in-memory storage for testing

#### Firestore

| Key        | Type   | Description             |
|------------|--------|-------------------------|
| project_id | string | Google Cloud project ID |

#### In-memory

There is no additional configuration for in-memory storage.

#### The message log

The message log is where the OCPP frames between the charge stations and the manager are
kept, by org and station: every call, result and error that a charge station sends and
that the manager sends to it, with either transport and both OCPP versions.

Recording never holds up the handling of a frame: a frame is put in a buffer of
`buffer_size` frames, and written in the background, at most `batch_size` together and at
the latest `flush_interval` after it was seen. The log is best effort; nothing is written
a second time:

* a frame that finds the buffer full is dropped;
* a batch that cannot be written (the database is down) is dropped;
* when the manager stops, it writes what is buffered for at most 5 seconds.

Each entry has the time at which the manager saw the frame (when it handed the frame to
the transport, for a frame that it sent), the direction, the OCPP version, the action, the
message id and the payload. The org is the one that owns the charge station when the frame
is written; it is looked up once and then kept for 5 minutes for each station, so the
frames of a station that moves to another org stay with its former org for that long. The
frames of a station that is not registered yet (it waits to be approved, or it is not
known at all) are kept under the org that it would belong to: the only org in single mode,
the org whose key its station key starts with in multi mode. Without such an org the
frames are not kept.

Secrets are replaced by `"***"` before a frame is buffered, so they are never stored:

| OCPP  | Message                         | What is replaced                                                      |
|-------|---------------------------------|-----------------------------------------------------------------------|
| 1.6   | `ChangeConfiguration` call      | `value` when `key` is `AuthorizationKey`                              |
| 1.6   | `GetConfiguration` result       | `value` of every configuration key                                    |
| 1.6   | `DataTransfer` result           | every `exiResponse` inside `data` (ISO 15118 certificates)            |
| 2.0.1 | `SetVariables` call             | `attributeValue` of the variable `BasicAuthPassword`                  |
| 2.0.1 | `GetVariables` result           | `attributeValue` of the variable `BasicAuthPassword`                  |
| 2.0.1 | `NotifyReport` call             | `value` of every variable attribute                                   |
| 2.0.1 | `SetNetworkProfile` call        | `apnPassword` of the APN, `password` and `key` of the VPN             |
| 2.0.1 | `Get15118EVCertificate` result  | `exiResponse`                                                         |

A payload of one of these messages that cannot be read is kept as
`{"_redaction_failed":true}`. A payload that is larger than `max_payload_bytes` after
that is kept as `{"_truncated":true,"bytes":<size>,"sha256":"<hash>"}` and its entry is
marked as truncated. The tokens of the drivers (`idTag`, `idToken`) are stored as they are.

The log of a charge station is read with `GET /api/v0/cs/{csId}/messages` (a list with
filters, one page at a time, with `pair=true` each call with its answer) and
`GET /api/v0/cs/{csId}/messages/{messageId}` (the messages of one exchange), both with the
permission `cpms.station.read`. The identifiers of the tokens in the payloads (`idTag`,
`parentIdTag`, `idToken`, `additionalIdToken`, `customerIdentifier`) are shown with only
their last 4 characters, unless the caller also has the permission
`cpms.message_log.read_sensitive`, which no other permission includes. A contract
certificate and free text are shown as they are. `enabled = false` does not change what
the API answers: it reads what the log holds. With Firestore storage both operations
answer 501.

The metrics of the recorder:

| Metric                                  | Type      | Counts                                                                                   |
|-----------------------------------------|-----------|------------------------------------------------------------------------------------------|
| `maeve_message_log_dropped_total`       | counter   | Frames that were not written: the buffer was full, their batch could not be written, or the manager was stopping |
| `maeve_message_log_unresolved_total`    | counter   | Frames that were not written because no org owns their charge station, or the org could not be looked up |
| `maeve_message_log_invalid_total`       | counter   | Frames that were not written because the log cannot hold them (a payload that is not JSON, a station key over 80 characters) |
| `maeve_message_log_write_errors_total`  | counter   | Batches that could not be written; their frames are also counted as dropped              |
| `maeve_message_log_batch_seconds`       | histogram | The time to look up the orgs of a batch and to write it                                  |

A loss is also logged, at most once a minute for each cause.

With PostgreSQL storage it is the table `ocpp_message_log`, partitioned by the UTC day of
a frame: each day is a table of its own, `ocpp_message_log_pYYYYMMDD`. PostgreSQL 14 or
later is needed. At startup and then every hour, on one instance of the manager, the job
`message-log-maintenance`:

* creates the partitions of yesterday, today and the `precreate_days` days after today
  that are missing. A frame of a day that has no partition gets one when it is written;
* drops the partitions of the days before today minus `retention_days`: the day
  `retention_days` days ago and the later ones are kept. A partition is first detached
  concurrently, which lets the writes and the reads of the log go on but waits for the
  transactions that started before it (a long `pg_dump`, for example), and then dropped.
  A detach that was interrupted is finished by the next run.

The run at startup must succeed, or the manager does not start. A table of a day that is
no partition (one that was detached by hand) stops the creation of the partition of that
day with an error: drop that table, or attach it again.

With in-memory storage the log keeps the newest `memory_capacity` frames, and the job
drops those of the days before the retention. Firestore storage has no message log:
nothing is recorded.

```toml
[message_log]
enabled = true
max_payload_bytes = 131072
buffer_size = 10000
batch_size = 500
flush_interval = "250ms"
retention_days = 90
precreate_days = 3
memory_capacity = 10000
```

#### The status history

The status history is where the changes of the statuses of the connectors and of the
connections of the charge stations are kept, by org and station. The current status of a
connector says what it is now; the history says what it was, and for how long.

An entry is written:

* when a connector reports a status (OCPP 1.6 `StatusNotification`) that differs from the
  one before in its status, its error code or its vendor error code. A report that repeats
  the status of the connector updates the current status and writes no entry. The entry
  is written in the transaction that stores the current status and the
  `connector.status_changed` event, so the three never differ. Connector 0 is the charge
  station as a whole;
* when a charge station connects or its connection ends, with the status `Connected` or
  `Disconnected`, in the transaction of the change and of its event
  (`station.connected`, `station.disconnected`). An event of the gateway that changes
  nothing (the late event of an older connection, a sign of life) writes no entry. A
  station that is found stale gets a `Disconnected` entry at the time of the sweep.

Each entry has the time at which the manager recorded it and the time from which it holds:
for a connector the time that the station gave, when it is at most 24 hours before and at
most 5 minutes after the time of the manager, else the time of the manager (a station
whose clock is wrong would otherwise put its statuses in another day); for a connection
the time that the gateway gave. The time that the station gave is kept beside it as it
was.

The org of an entry is the one that owns the charge station when the entry is written,
and the entry stays with that org: after a station moved to another org, the new org reads
the entries that were written since. The org is looked up once and then kept for 5 minutes
for each station, as for [the message log](#the-message-log). The entries of a station
that is not registered yet are kept under the org that it would belong to; without such an
org nothing is written, and the status of the connector is stored all the same.

The history is read with `GET /api/v0/cs/{csId}/status-history`: the newest first, one
page at a time, with the filters `kind` (`connector` or `connectivity`), `evseId`,
`connectorId`, `from` and `to`. Without a period it is the last 7 days; a period is at
most 366 days.

`GET /api/v0/cs/{csId}/availability` answers for how long each connector was in each
status in a period (the last 30 days without one, at most 366 days), in whole seconds:

* `offlineSeconds`: the charge station was not connected;
* `statusSeconds`: the time in each status while the station was connected. While the
  station as a whole (connector 0) is `Unavailable` or `Faulted`, that is the status of
  each of its connectors;
* `unknownSeconds`: the time before the first entry of the connector;
* `availabilityPct`: the time in which the connector could be used or was in use
  (`Available`, `Preparing`, `Charging`, `SuspendedEV`, `SuspendedEVSE`, `Finishing`,
  `Reserved`, `Occupied`) as a percentage of the time that is known;
* `occupancyPct`: the time in which it was in use (the same without `Available` and
  `Reserved`) as a percentage of the time that is known and in which the station was
  connected.

A percentage is `null` when there is no time to take it of. A period that reaches beyond
now ends now. Without `connectorId` the answer has a report for each connector that has
a current status, except connector 0.

Both operations need the permission `cpms.station.read`, and answer 501 with Firestore
storage, which has no status history: there the statuses of the connectors are stored and
nothing else.

The history starts with the first change after the manager was upgraded: a connector
that has not changed its status since then has no entry, and its time is unknown. The
OCPP 2.0.1 status notifications are not in the history yet.

With PostgreSQL storage it is the table `connector_status_history`, which is not
partitioned. Once a day, on one instance of the manager, the job `status-history-prune`
deletes the entries that hold from a time more than `retention_days` days ago. It first
runs 24 hours after an instance took the job. With a connector that keeps one status for
longer than the retention, its last entry is deleted and that time becomes unknown.

```toml
[status_history]
retention_days = 400
```

#### The presence ledger

The presence ledger says on which days a connector was present: for each org, charge
station, connector and UTC day on which the connector was registered to the org while its
charge station was connected to the manager or talked to it, it has one row, with the
first and the last time of that day at which the station was sighted. The usage of an org
is counted from the ledger, and from nothing else. It is not a log of what a station did.

The ledger only records. It is kept for every active charge station, whatever the status
of its tenant, and nothing reads it to decide about a station, a connection or a session.

A charge station is sighted:

* by every OCPP frame that it sends, of both OCPP versions, whether
  [the message log](#the-message-log) records or not;
* when a gateway reports that the station connected (a connection that was recorded), and
  with every sign of life that the gateway sends for the connection, every 2 minutes by
  default;
* by the job `presence-rollover`, when the station is marked connected: see below.

What a sighting writes:

* The time of a sighting is the time of the clock of the manager when it sees the frame
  or the event. A time that the station reports (the meter values or the transaction that
  it sends hours later, for example) and the time that a gateway gives to its event are
  not used: nothing that a station sends puts it in another day.
* Only an active charge station counts. One that is pending, decommissioned or not
  registered writes nothing. Its connectors are the ones in the inventory of its org: the
  connectors of its EVSEs in the asset model that are not `REMOVED`, each under its
  subject key (`{station}#{evse}`, or `{station}#{evse}.{connector}` when the EVSE has
  more than one connector). For a station that the asset model has no EVSE of, they are
  the connectors that reported a status, each as an EVSE with one connector. A station
  without a connector writes nothing.
* The rows are written under the org that owns the charge station when it is sighted, and
  stay with that org. The station and its connectors are read each time that a sighting
  is written, in the transaction of the write; nothing is kept in between. A station that
  moves to another org during a day has rows of that day with both orgs.
* The first sighting of a UTC day writes the rows of that day at once. After it an
  instance writes the sightings of a station at most once every `throttle`, which moves
  `last_seen`. Each instance throttles on its own, and writing a row again only widens it
  (`first_seen` is the earliest time, `last_seen` the latest): several instances and
  repeated sightings do no harm.

Sighting a station never waits and never fails: the station is put in a buffer of 10000
sightings, which one writer empties. A sighting that finds the buffer full, or that waited
more than 5 minutes to be written, is dropped and counted; one whose rows could not be
written is counted too. In each case the next sighting of the station is written, without
waiting for the throttle. A station that does not count is looked up again when its next
sighting is due, one `throttle` later: a station that is approved, or gets its first
connector, is in the ledger within that time. When the manager stops, the writer has 5
seconds to write what the buffer holds.

The job `presence-rollover` gives the stations that are connected their rows of a new
day, so that a station that stays connected over midnight and says nothing is in the
ledger of the new day without waiting for the next sign of life of its gateway. It runs
every minute, on one instance of the manager, and has work to do on its first run (the
instance may not have been running at midnight) and on the first run of each UTC day. The
rows of a new day therefore exist about a minute after midnight UTC, plus the time to
write them: one small transaction for each connected station. Their time is the time at
which they are written, not midnight. A rollover that could not write every station is
repeated on the next run. The stations are the ones that are marked connected at that
moment: a station whose gateway vanished shortly before midnight stays marked until the
sweep finds it stale (`connectivity.stale_after`), and gets its rows of the new day when
the rollover runs before that.

The rows of a day can change for a short time after the day has ended: a sighting of its
last moment is written at most 5 minutes after midnight, by a write that takes at most 10
seconds. Whoever reads a day as final waits that long: see
[the usage facts](#the-usage-facts).

The job `presence-prune` deletes the rows of the days before today minus
`retention_days`, every hour on one instance: today and the `retention_days` days before
it are kept.

The metrics of the tracker:

| Metric                              | Type    | Counts                                                                                       |
|-------------------------------------|---------|----------------------------------------------------------------------------------------------|
| `maeve_presence_writes_total`       | counter | Sightings that wrote the rows of the connectors of their charge station                      |
| `maeve_presence_dropped_total`      | counter | Sightings that were not written: the buffer was full, they waited more than 5 minutes, or the manager was stopping |
| `maeve_presence_write_errors_total` | counter | Sightings that were not written because the charge station or its connectors could not be looked up, or the rows could not be written |

A loss is also logged, at most once a minute for each cause.

The ledger starts with the first sighting after the manager was upgraded: the days before
have no rows, and on the day of the upgrade `first_seen` is not earlier than the upgrade.

With PostgreSQL storage it is the table `connector_presence_days`, which has a row for
each connector and day, and is not partitioned. With in-memory storage the ledger is kept
in memory. Firestore storage has no presence ledger: nothing is recorded, and the two
jobs do not run.

```toml
[presence]
throttle = "15m"
retention_days = 400
```

#### The usage facts

The usage of an org is what the platform bills it for. The platform reads it from the
control plane, as facts: for a meter and a UTC day, one row for each subject that counts
on that day, with its quantity.

`GET /_control/v1/tenants/{orgId}/usage?meter=cpms.active_connectors&date=YYYY-MM-DD`
(operation `getTenantUsage` of
[`controlplane-spec.yaml`](../controlplane/controlplane-spec.yaml)) answers them to a
service of the platform that has the permission `cpms.tenant.manage`, for every tenant,
whatever the org of its token. The meters are listed in the manifest
(`GET /_control/v1/manifest`).

The one meter is `cpms.active_connectors` (unit `connector-day`): one fact with the
quantity 1 for each connector that [the presence ledger](#the-presence-ledger) has for
the org and the day. What the ledger counts is therefore what is billed:

* The subject key of a fact is the subject key of the connector in the ledger, which is
  its id in the inventory of the org (`{station}#{evse}`, or
  `{station}#{evse}.{connector}` when the EVSE has more than one connector). Its `attrs`
  are `station` (the id of the charge station without the org key), `station_key`,
  `evse_id`, `connector_id`, and `first_seen` and `last_seen` of the row of the ledger.
* A connector is one fact, however many rows the ledger has with its subject key. When
  the one connector of an EVSE is replaced by a connector with another id during a day,
  the ledger has a row for each of the two with the subject key of the EVSE; they are
  answered as one fact, with the earliest `first_seen`, the latest `last_seen` and the
  ids of the row that was seen last.
* A charge station that moved to another org during a day has rows of that day with both
  orgs, and counts for both.
* Only the rows of the org itself are answered, never those of the orgs below it.

The platform reads a day more than once and compares what it got, so the answer is
stable: the rows are ordered byte by byte by subject key, and the same rows at the same
`as_of` are the same bytes.

`complete` says whether the facts of the day are final. It is `true` once the day has
ended (UTC) and `completeness_lag` has passed, and always `false` for today. Until then
the rows can still change: a station that is sighted later in the day gets its rows, and
`last_seen` moves. `completeness_lag` must be longer than 5 minutes and 10 seconds, the
time after midnight in which the presence ledger can still write a row of the day that
ended (see [the presence ledger](#the-presence-ledger)); the manager does not start with
less. That time is measured by the clock of the instance that writes the row, and
`complete` by the clock of the instance that answers: what the lag has above 5 minutes
and 10 seconds, 4 minutes and 50 seconds by default, must cover the difference between
the clocks of the instances. `as_of` is the time of the manager just before it read the
ledger.

With PostgreSQL storage the ledger is read in a transaction on the primary, also when a
read replica is configured: a day that is answered as complete does not miss a row that
the replica does not have yet. The tenant itself is looked up like everywhere else.

Which days are answered:

* today and the `retention_days` days of [`[presence]`](#the-presence-ledger) before it.
  A day before them is answered with 410 and the error `expired_date`, whether the job
  `presence-prune` already removed its rows or not;
* not a day after today (UTC): 400 with the error `future_date`;
* a day on which the ledger has no row of the org is answered with no rows. That is also
  so for the days before the ledger existed (before the manager was upgraded), which are
  complete and empty.

A meter that the manifest does not list is answered with 400 and the error
`unknown_meter`, an org that is not a tenant with 404. The status of the tenant is not
looked at: a tenant that is suspended or cancelled gets the facts of the days on which
its charge stations were served, like an active one.

Firestore storage has no presence ledger: the usage is answered with 501.

```toml
[usage]
completeness_lag = "10m"
```

#### The trust anchors of a tenant

A charge station whose security profile is TLS with a client certificate proves who it is
with that certificate. The trust anchors of an org are the CA certificates that the
client certificates of its charge stations may chain to: the intermediate CAs that the
platform keeps for the org (`platform_intermediate`), and the certificates of CAs of its
own that the org uploaded (`uploaded`). A trust anchor is trusted while it is not revoked
and its validity has not ended. The gateway reads the trusted ones, with the revoked
certificates of the org, from the
[internal API](../internalapi/README.md#look-up-the-trust-of-a-tenant).

An org manages the CA certificates that it uploaded through the API (`/api/v0`):

| Operation | Permission | What it does |
|-----------|------------|--------------|
| `GET /trust-anchors?orgId=` | `cpms.station.read` | Every trust anchor of the org in the order in which they were added, also the revoked and the expired ones: `id`, `kind`, `label`, `fingerprintSha256`, `subject`, `notBefore`, `notAfter`, `signing`, `generation` (a platform intermediate only), `revokedAt` (a revoked one only) and `createdAt`. Never a certificate, a key or the reference of a key. The list is complete, without pages |
| `POST /trust-anchors` | `cpms.pki.manage` | Uploads the certificate of a CA: `certificatePem`, and optionally `label` and `orgId`. Answers 201 with the trust anchor |
| `DELETE /trust-anchors/{anchorId}?orgId=` | `cpms.pki.manage` | Deletes a trust anchor that the org uploaded. A platform intermediate is not deleted: 409 with the error `invalid_state` |

The org is the one in `orgId`, and without it the org of the caller. An org outside the
scope of the caller, and a trust anchor that the org does not have, is answered with 404.

An upload is one PEM block of the type `CERTIFICATE`, at most 16384 characters with the
text around it, and nothing else: never a private key. It must be the certificate of a CA
whose key usage allows signing certificates, and its validity must not have ended; a
certificate whose validity has not started yet is taken. A certificate of the CA of the
platform itself (its root, an issuing CA, or what one of them signed, such as the
intermediate of any org) is refused: an org that trusted one would accept the client
certificates of charge stations of other orgs. An upload that breaks one of these rules is
answered with 422 and the field (`certificatePem`), and the answer never repeats the text
that was sent; one that breaks the schema of the request with 400. A certificate that the
org has as a trust anchor already is answered with 409 and the error `already_exists`; the
same certificate can be a trust anchor of several orgs. An org has at most 32 uploaded
trust anchors, and an upload beyond that is answered with 409 and the error
`limit_reached`; its platform intermediates do not count. The manager logs every upload
and every delete with the org, the id of the trust anchor and the caller.

A tenant that is suspended keeps managing its trust anchors: it reads them, uploads
them and deletes them like an active tenant. They decide whether its charge stations
can connect, and a suspension never stops charging: the tenant must be able to upload
the next CA certificate before one expires, and to delete one that is compromised.
Deleting a trust anchor disconnects no charge station. A charge station whose
certificate chains to that trust anchor only is refused when it connects again, once the
gateway has read the trust of the org again.

Trust anchors are only stored in PostgreSQL and in memory: with Firestore the three
operations answer 501. With PostgreSQL the uploads of an org run one at a time, under the
session advisory lock of the CA of the org, so that the limit holds on every instance of
the manager: the manager needs connections that reach PostgreSQL directly, or through a
pooler in session mode.

#### The keys of the station PKI

The CAs of the station PKI (the issuing CAs of the platform and the intermediate CAs of
the tenants) sign with keys that the manager does not store. The manager stores a key
reference with every CA and has the place that the reference names sign:

| Key reference | Where the key is |
|---------------|------------------|
| `vault-transit://{mount}/{key}?version={n}` | Version `n` of a key of the Transit engine of Vault that is mounted at `mount`. The key never leaves Vault: the manager sends what is to be signed, and Vault records every signature in its audit log. Used when `[vault] address` is set |
| `gcp-secret://projects/{project}/secrets/{secret}/versions/{number}` | A private key in PEM in a version of a secret of Google Secret Manager, read with the application default credentials of the manager each time the key is needed. Such a key is only used, never created. The version is a number: an alias such as `latest` is refused |
| `file://{absolute path}` | A private key in a PEM file. Used with the "file" key backend only, which is for development |

Without `[vault]` and `[pki]` nothing changes for a deployment: the manager makes no
connection to Vault and creates no keys. Whatever then needs a key in Vault, or a new
key, is told that there is no key backend; the manager starts and serves its charge
stations as before.

```toml
[vault]
address = "https://vault.vault.svc:8200"
ca_cert_file = "/etc/vault/ca.pem"
kubernetes_role = "maeve-manager"

[pki]
key_backend = "vault-transit"
transit_mount = "transit"
tenant_key_prefix = "station-tenant-"
```

**Vault.** With `auth_method = "kubernetes"` the manager logs in to Vault with the token
of its service account when it starts, renews the token that Vault gives it for as long
as Vault allows, and logs in again before that token ends, or when Vault refuses a token
that is older than five minutes (it may have been revoked). The policy and the role that
the manager needs in Vault are described in
[the manager overview](../../docs/manager.md#the-keys-of-the-station-pki-in-vault).

A Vault that cannot be reached, or that refuses the login, never stops the manager and
never delays its start: nothing is asked of Vault while the manager is put together. The
login that fails is logged as an error and tried again, first after 5 seconds and then
after twice the time of the try before, a minute at most. Until a login succeeds, what
needs a key in Vault fails with an error for its caller, and everything else goes on: the
charge stations stay connected and are served.

One thing is asked of Vault while the manager starts, and it is a choice of the
configuration: a secret of [the file store](#the-file-store) that is given as a
`vault-kv://` reference. It does not stop the manager either. When Vault does not give the
secret (it does not answer, it refuses, or it has no such secret), the manager starts
without the file service after one try, which takes `request_timeout` at most, and tries
again in the background until the secret can be read.

Every request to Vault takes `request_timeout` at most, and so does a signature or the
creation of a key as a whole, the login that it may need included. The manager sends a
request once: when a signature fails or is not answered in time, its caller gets the
error and decides, and nothing is signed a second time behind its back.

A key reference pins the version of the key, because the certificate of a CA is bound to
one public key: a key that is rotated in Vault still signs with the version of its
reference, and a reference without a version is refused. Before the manager uses a
signature of Vault, it checks it against the public key of that version; a signature of
another key (the key was replaced under its name) is refused.

The keys that the manager creates are of the type `transit_key_type` and cannot be
exported or backed up in plaintext. Creating a key of a name that Vault has already does
not change that key: it is used if it is of the same type and cannot be exported, and
refused otherwise. The manager signs with ECDSA keys only. The name of a key has 1 to 128
letters, digits, `_`, `-` and `.`, and is checked before anything is asked of Vault.

Where Vault is, how it is trusted and who the manager is come from `[vault]` only: the
`VAULT_*` environment variables of the command line of Vault (`VAULT_ADDR`,
`VAULT_CACERT`, `VAULT_SKIP_VERIFY`, `VAULT_NAMESPACE`, `VAULT_TOKEN` and the others) do
not change the connection, except that `VAULT_TOKEN` is the default of `token_env`. The
library of Vault still reads them: with `[vault] address` set, one that it cannot read
(a `VAULT_CACERT` file that does not exist, say) stops the manager at its start with an
error that names it. The manager warns at its start when the address is not an `https`
URL.

**Development.** Two settings are refused at startup unless the `ENVIRONMENT`
environment variable is "dev", like the API authentication mode "dev":

* `[vault] auth_method = "token"` uses the token in the environment variable that
  `token_env` names, e.g. the root token of a Vault in dev mode. Whoever configures the
  manager has that token, and it is not renewed.
* `[pki] key_backend = "file"` creates the keys as files: `{file_key_dir}/{name}.pem`, an
  ECDSA P-256 key in PKCS #8, readable by the user of the manager only (mode 0600) in a
  directory that the manager creates for that user only (mode 0700). A key file that
  exists is the key of its name and is never written again. Who can read the files has
  the keys of the CAs.

```toml
[pki]
key_backend = "file"
file_key_dir = "/var/lib/manager/dev-keys"
```

The manager never logs a token of Vault, the token of its service account, a key or a
whole answer of Vault. Its log names the key, the mount and the path of a request that
failed; the errors that it gives to its callers do not.

#### The CAs of the tenants

The certificates of the charge stations of a tenant are signed by a CA of that tenant.
The station PKI has three levels: a root that is kept offline, an issuing CA of the
platform that the root signed, and below it one CA for each tenant. The manager creates,
renews and replaces the CAs of the tenants by itself; only the issuing CA is set up by
hand, with the [pki commands](#the-pki-commands).

A deployment that does not run a station PKI does not notice any of this: without a
`[pki] key_backend` that creates keys, or without an active issuing CA, nothing is
created, no job runs for it and nothing is logged above the debug level. With Firestore
storage there is no station PKI.

**What a tenant CA is.** A certificate that the active issuing CA signed, and a key of
its own that the key backend created and keeps:

| | |
|---|---|
| Subject | Common name `Station CA <slug of the tenant> G<generation>`, organizational unit the org id of the tenant, and the organization of `ca_organization` when that is set. In single-tenant mode the CA of the default org, which is no tenant, is `Station CA G<generation>` |
| Validity | From now for `intermediate_validity`, and never longer than the issuing CA |
| Constraints | A CA that signs certificates of charge stations only: no CA below it (path length 0), for TLS client and server authentication |
| Key | Named `<tenant_key_prefix><org id without hyphens>-g<generation>`, one key for each generation |
| Generation | 1 for the first CA of a tenant, then 2, 3, ... A number is never used again, also not after a revocation |

A tenant has one CA that signs its new certificates. The earlier generations stay trust
anchors of the tenant until their certificates end, so the certificates that they signed
keep working. The state of a tenant (a suspension, its billing) is never looked at: its
CA is created and renewed all the same, and its charge stations keep their certificates.

**When it is created.** With `auto_provision = true` (the default) a tenant gets its CA
in the background as soon as it needs one:

* when the platform sends a tenant config whose `default_security_profile` is `SP3`
  (`PUT /_control/v1/tenants/{org_id}`);
* when a charge station of the tenant is registered with the certificate security
  profile (`POST /api/v0/cs/{csId}` with `securityProfile` 2, or without one in a tenant
  whose default is `SP3`).

Neither request waits for the CA, and neither fails with it: the request is answered
first. The manager creates two CAs at a time, each within 30 seconds, and keeps up to 64
tenants waiting; a request beyond that is dropped with a warning and made again by the
next request for the tenant. With `auto_provision = false` none of this happens, and a
tenant gets its CA when it is asked for (`manager pki tenant-ca ensure`). The CAs that
exist are renewed whatever `auto_provision` says.

Whatever `auto_provision` says, a tenant that has no CA gets it when a charge station of
the tenant asks for its certificate and the
[`tenant_local` provider](#tenant-local-charge-station-certificate-provider) signs it:
the CA is created in that request, before the certificate is signed.

Several instances of the manager never create two CAs for a tenant: a generation is
created under a lock of the tenant in the database, and the CA and its event are stored
in one transaction. A creation that failed half way is finished by the next one with the
same generation and the same key.

**When it is renewed.** The job `pki-rotate` runs every hour (see
[background jobs](#background-jobs)) and gives a tenant the next generation of its CA
when:

* the certificate of the signing CA ends within `rotate_before`;
* the signing CA was signed by an issuing CA that is not the active one any more;
* the signing CA was revoked and the tenant has none since.

A run creates 500 CAs at most; the rest is done by the next runs. A tenant for which it
fails is logged and tried again by the next run, and does not stop the others. A CA
whose certificate ends with the issuing CA cannot get a longer one from that issuing CA:
it is renewed when another issuing CA is active, and the job warns about it until then.
No CA is created under an issuing CA that ends within the validity of the certificate of
a charge station (`[charge_station_cert_provider.tenant_local] validity`, a year by
default): activate its successor before that. For the same reason the manager does not
start when `intermediate_validity` is not longer than that validity.

**Revocation** is an action of the platform, made with the
[pki commands](#the-pki-commands). A revoked CA of a tenant is no trust anchor any more:
the certificates that it signed are refused, and the charge stations need new ones. A
tenant whose signing CA is revoked gets the next generation at once. Revoking an issuing
CA revokes every tenant CA that it signed; the tenants get new CAs under the active
issuing CA, by the command and, for what is left, by the job. While no issuing CA is
active, no CA is created: the revocations are recorded all the same.

**The event.** Every new signing CA of a tenant, the first one and each renewal, is
stored with an event `pki.intermediate_rotated` in the same database transaction
(subject `cpms.pki.intermediate_rotated.<org_id>`, resource
`urn:cpms:<org_id>:trust_anchor/<anchor_id>`):

| Field                | Description |
|----------------------|-------------|
| `org_id`             | The org of the tenant |
| `anchor_id`          | The id of the new CA among the trust anchors of the tenant |
| `generation`         | Its generation |
| `fingerprint_sha256` | The SHA-256 fingerprint of its certificate, in lowercase hex |
| `not_after`          | When its certificate ends |
| `reason`             | Why the tenant got it: `created` (its first CA), `expiring`, `issuing_ca_changed`, `revoked` or `manual` (a command) |

#### The certificates of the charge stations

With the [`tenant_local` provider](#tenant-local-charge-station-certificate-provider) the
manager signs the client certificate of a charge station with the CA of the tenant that
owns the station, when the station asks for it: with an OCPP 2.0.1 `SignCertificate` for
the certificate type `ChargingStationCertificate`, with the same request in a Plug &
Charge `DataTransfer` of OCPP 1.6, or with the `SignCertificate` of the OCPP 1.6 security
extension (see [the certificate messages of OCPP 1.6](#the-certificate-messages-of-ocpp-16)).
The gateway then accepts the certificate for that tenant only: it checks a client
certificate against the trust anchors of the tenant of the station.

**What is checked.** The request is refused (the station is answered `Rejected`) unless:

* it is one certificate signing request (PKCS #10, one PEM block `CERTIFICATE REQUEST`)
  whose signature verifies with its own key, an ECDSA key on P-256 or P-384 or an RSA key
  of 2048 bits or more;
* it has exactly one common name, and that is the id of the charge station, byte for
  byte: the id with which the station connects, never with the org key of the tenant in
  front of it;
* one of its organizations (`O`) is accepted, as the gateway checks it: one of the
  `accepted_cert_org_names` of the [tenant config](#tenant-config), anything when that
  list is empty or the tenant was never sent a config, and `[api] org_name` for a charge
  station whose org is no tenant (always so in single-tenant mode) or whose tenant config
  cannot be read. Give `[api] org_name` of the manager and `--org-name` of the gateway
  the same name.

The certificate has the subject of the request (the attributes that a certificate name
usually has, with its one common name) and its public key, and nothing else of the
request: no extension, no alternative name, no key usage of the request. It is never a
CA. Its key usage is digital signature (and key encipherment for an RSA key), its
extended key usages TLS client and server authentication, and it is valid from five
minutes before it was signed for `validity`, never longer than the CA that signed it.
The station is given the certificate, the CA of its tenant and the issuing CA, never the
root.

The state of a tenant is never looked at: a charge station of a suspended or cancelled
tenant gets its certificate, so that it keeps charging. A tenant without a CA gets one in
the request (see [the CAs of the tenants](#the-cas-of-the-tenants)); without a key backend
that works or without an active issuing CA the request is refused, and the manager logs
one warning for it with the reason. There is no limit to the certificates that a charge
station can ask for.

**The register.** Every certificate is recorded before it is handed out, by its serial
number and the fingerprint of the CA that signed it, with its own fingerprint, the
charge station and its validity; a certificate that cannot be recorded is not handed
out. The certificate is also stored in the certificate table that the gateway looks up
when a proxy in front of it terminates TLS. Both are written with the event below in one
database transaction.

**List and revoke.** The API (`/api/v0`) lists the certificates of a charge station and
revokes one:

| Operation | Permission | What it does |
|-----------|------------|--------------|
| `GET /cs/{csId}/issued-certificates?limit=&cursor=` | `cpms.station.read` | The certificates of the charge station, the newest first, with the revoked and the expired ones, one page at a time (`limit` 1 to 200, 50 by default; `nextCursor` is the `cursor` of the next page and `null` after the last one): `serialNumber`, `chargeStationId` (without the org key), `issuerFingerprintSha256`, `fingerprintSha256`, `notBefore`, `notAfter`, `createdAt`, and for a revoked one `revokedAt`, `revocationReason` and `revokedBy` |
| `POST /cs/{csId}/issued-certificates/{serialNumber}/revoke` | `cpms.pki.manage` | Revokes the certificate with the serial number (lowercase hex digits; leading zeros are ignored). The body is `{"reason": "..."}` with `keyCompromise`, `cessationOfOperation`, `superseded` or `unspecified`. Answers 200 with the certificate |

A charge station outside the scope of the caller, and a serial number that the platform
did not issue to that charge station (also one of another charge station of the same
org), is answered with 404. A certificate that is revoked already is answered with 409
and the error `already_revoked`; a revocation cannot be undone. A tenant that is
suspended lists and revokes its certificates like an active tenant, as for its trust
anchors. The manager logs every revocation with the org, the charge station,
the serial number, the reason and the caller, who is also recorded as `revokedBy`.

A revoked certificate is refused when the charge station connects with it, once the
gateway has read the trust of the tenant again (`--trust-cache-ttl` of the gateway, 60
seconds by default). A charge station that is connected with it stays connected until it
disconnects: a revocation closes no connection. The CAs of the tenants are revoked by the
platform with the [pki commands](#the-pki-commands), not through this API.

The register is only kept in PostgreSQL and in memory: with Firestore the manager does not
start with `tenant_local`, and the two operations answer 501.

**The events.** Both are stored in the transaction of the change (resource
`urn:cpms:<org_id>:station_certificate/<serial_number>`):

* `pki.certificate_issued` (subject `cpms.pki.certificate_issued.<org_id>`), for every
  certificate that `tenant_local` signs; the actor is the charge station;
* `pki.certificate_revoked` (subject `cpms.pki.certificate_revoked.<org_id>`), for every
  revocation; the actor is the caller.

| Field                       | Description |
|-----------------------------|-------------|
| `org_id`                    | The org of the certificate |
| `station_key`               | The charge station, with the org key of its tenant in multi-tenant mode |
| `station_id`                | The id of the charge station, the common name of the certificate |
| `serial_number`             | The serial number of the certificate, in lowercase hex without leading zeros |
| `issuer_fingerprint_sha256` | The SHA-256 fingerprint of the CA that signed it, in lowercase hex |
| `fingerprint_sha256`        | The SHA-256 fingerprint of the certificate, in lowercase hex |
| `not_before`, `not_after`   | Its validity |
| `reason`                    | `pki.certificate_revoked` only: why it was revoked |
| `revoked_at`                | `pki.certificate_revoked` only: when |
| `revoked_by`                | `pki.certificate_revoked` only: the subject of the caller, followed by `;act=` and whoever acted as it when somebody did |

#### The certificate messages of OCPP 1.6

An OCPP 1.6 charge station handles certificates in one of two ways: with the OCPP 2.0.1
certificate messages inside `DataTransfer` messages of the vendor
`org.openchargealliance.iso15118pnc` (ISO 15118 Plug & Charge), or with the messages of
the security extension of OCPP 1.6 ("Improved security for OCPP 1.6-J"). The manager
speaks both. Which one it uses to send a certificate or a trigger to a charge station
depends on what it has recorded of the charge station.

**The charge station asks for its certificate.** A `SignCertificate` call of the security
extension is signed by the [charge station certificate provider](#charge-station-certificate-provider)
of the manager as a certificate of the charge station operator, for the charge station of
the connection: the request names no charge station, and with `tenant_local` its common
name must be the id of that charge station (see
[the certificates of the charge stations](#the-certificates-of-the-charge-stations)). A
request that is not signed is answered `Rejected`, with one warning in the log, and
nothing else happens. A request that is signed is answered `Accepted`, and once that
answer is sent the certificate chain is queued for the charge station as a
`CertificateSigned` command of the command queue (actor `system:sign-certificate`), in
the org of the charge station: it is sent after the answer, when the charge station has
no other command waiting for its answer, and its result (`GET /commands/{commandId}`,
event `command.completed`) says whether the charge station installed it. The state of
the tenant is never looked at, here or in the command queue: the charge station of a
suspended tenant gets its certificate.

The chain is never kept with the certificates that the certificate sync installs, so it
is never sent a second time in a `DataTransfer`. OCPP 1.6 allows 10 000 characters for
the chain: a chain that is longer, or that cannot be queued for another reason, is not
delivered, and the manager logs an error with the charge station and the serial number
of the certificate (never the request or the chain). With `tenant_local` that certificate
is in the register all the same and can be revoked. The charge station asks again after
its `CertSigningWaitMinimum`.

The Plug & Charge `SignCertificate` in a `DataTransfer` works as before, for every charge
station.

**What the manager records.** For every charge station the manager records whether it
speaks the security extension: yes, no, or not known. It is read as
`ocpp16SecurityExtension` (`true`, `false` or `null`) of `GET /cs/{csId}/status`.

* The manager records yes by itself, when nothing is recorded, as soon as the charge
  station sends a message that only the security extension has (`SignCertificate`,
  `SecurityEventNotification`, `SignedFirmwareStatusNotification`,
  `LogStatusNotification`) or reports one of its configuration keys
  (`CertificateStoreMaxLength`, `CertificateSignedMaxChainSize`) in the answer to a
  `GetConfiguration`.
* `PUT /cs/{csId}/ocpp16-security-extension` with `{"supported": true}`, `false` or
  `null` (permission `cpms.station.write`, answers 204) sets it by hand. The manager
  never changes a yes or a no: `false` switches the messages off for a charge station
  that does not handle them well, and `null` lets the manager find out again. A charge
  station outside the scope of the caller is answered with 404, and a suspended tenant
  cannot change it (403, `tenant_suspended`).
* Registering the charge station again, or changing its auth details, keeps the record.

**What the manager sends.** Only for an OCPP 1.6 charge station with a yes:

| Operation | With the security extension | Otherwise |
|-----------|-----------------------------|-----------|
| `POST /cs/{csId}/certificates` | A certificate of the type `CSMS` or `MF` becomes an `InstallCertificate` command (`CentralSystemRootCertificate`, `ManufacturerRootCertificate`), one for each certificate, and the answer is 202 with `{"commands": [...]}`. It is not kept for the certificate sync. A certificate with the status `Accepted` (installed already) and every certificate of another type (`V2G`, `MO`) is kept for the certificate sync as before, also in the same request; a request without a command is answered 200 | Every certificate is kept with the charge station, and the certificate sync sends what is not installed in a `DataTransfer` |
| `POST /cs/{csId}/trigger` | `SignChargingStationCertificate` becomes an `ExtendedTriggerMessage` command for `SignChargePointCertificate`, which makes the charge station send its `SignCertificate`. Every other trigger is sent as before | `SignChargingStationCertificate` is a `TriggerMessage` in a `DataTransfer` |

Every certificate of a request to `POST /cs/{csId}/certificates` is checked before
anything is kept or queued: a certificate of more than 5500 characters cannot be sent in
an `InstallCertificate` and is refused (400, `invalid_payload`). The commands are queued
one after the other; if one cannot be queued, the ones before it stay queued.

`GET /cs/{csId}/certificates` and `DELETE /cs/{csId}/certificate` become
`GetInstalledCertificateIds` and `DeleteCertificate` commands for every OCPP 1.6 charge
station, whatever is recorded.

With Firestore there is no command queue and nothing is recorded: the `SignCertificate`
of the security extension is answered `NotImplemented`, the record always reads `null`,
the `PUT` operation answers 501, and every certificate and trigger goes in a
`DataTransfer`, as before.

#### The pki commands

`manager pki` manages the CAs of the station PKI from the command line. The commands
read the config file of the manager (`--config-file`, as `manager serve`) and work on
its PostgreSQL storage and its key management; they start nothing else of the manager
and never run database migrations. No command prints the key of a CA: a key is created
and used where the key backend keeps it, and a command prints its reference. The one key
that a command writes to a file is the key of the root that `dev-bootstrap` makes for
development. A command that refuses what it is asked ends with an error and a status
that is not zero.

| Command | What it does |
|---------|--------------|
| `pki issuing-ca create-csr --name <key> --subject <subject> --out <file>` | Creates the key of a new issuing CA in the key backend and writes a certificate request (PKCS #10, PEM) for the root to sign. The subject is a list like `"CN=Station Issuing CA G2,O=Example"` (`CN`, `O`, `OU`, `C`, `L`, `ST`). A file that exists is not overwritten |
| `pki issuing-ca import --cert <file> --root <file> --key-ref <reference> [--activate]` | Checks and stores the certificate that the root signed. Refused unless the root signed it, both certificates are valid now, it is a CA that may sign certificates and allows a CA below it (path length 1 at least, or none; the root 2 at least, or none), and the key reference gives the key of the certificate, with which the manager can sign |
| `pki issuing-ca list` | Lists the issuing CAs with their state: `active`, `not active`, `revoked` or `ended` |
| `pki issuing-ca activate --id <id>` | Makes an issuing CA the one that signs the tenant CAs, after checking its key. The job then renews the tenant CAs of the other issuing CAs under it |
| `pki issuing-ca revoke --id <id> [--yes]` | Revokes an issuing CA and every tenant CA that it signed. Without `--yes` it only says what it would revoke, and for how many orgs |
| `pki tenant-ca ensure --org-id <org id>` | Creates the CA of a tenant that has none |
| `pki tenant-ca rotate --org-id <org id>` | Gives a tenant the next generation of its CA; nothing is revoked |
| `pki tenant-ca list --org-id <org id>` | Lists the CAs that the certificates of the charge stations of a tenant may chain to |
| `pki tenant-ca revoke --org-id <org id> --anchor-id <id> --reason <text> [--yes]` | Revokes one CA of a tenant. Without `--yes` it only says what it would revoke |
| `pki dev-bootstrap --dir <directory>` | For development: creates a root and an issuing CA, stores and activates the issuing CA, and writes `root.pem`, `root-key.pem` and `issuing-ca.pem` to the directory. Only with the `ENVIRONMENT` environment variable "dev" and `key_backend = "file"`, on a station PKI without an issuing CA |

How an issuing CA is set up with these commands is described in
[the manager overview](../../docs/manager.md#setting-up-an-issuing-ca).

#### The file store

With `[files] enabled = true` the manager keeps files for the orgs: the firmware images
that operators upload, the diagnostics and log files that charge stations upload, and
[the exports of the data of a tenant](#the-export-of-the-data-of-a-tenant) that the
manager writes itself.
The content of a file is an object in a bucket of an S3 object store (MinIO); what is
known about it (its org, kind, name, size, SHA-256, status and expiry) is a row in the
PostgreSQL storage. The Firestore storage keeps no such rows: with it and
`enabled = true` the manager does not start.

The section sets up the store, its rules, the file endpoints of the charge stations
(`http_addr`) and the file operations of the API (`/api/v0/files`). The commands that
hand a file to a charge station are other parts of the manager, which use it. With
`enabled = false` (the default) nothing of the section is read, no secret is read, no
connection is made, no listener is started and no job runs; the file operations of the
API answer `501`.

```toml
[files]
enabled = true
public_base_url = "https://files.example.com"
http_addr = ":9413"

[files.s3]
endpoint = "minio.minio.svc:9000"
public_endpoint = "files-s3.example.com"
bucket = "maeve-files"
```

**Secrets.** Nothing secret is written into the TOML file. `signing_key`,
`s3.access_key_id` and `s3.secret_access_key` are references that say where the secret
is, in one of three forms:

| Reference | Where the secret is |
|-----------|---------------------|
| `file:/absolute/path` | The content of a file, e.g. one that the Vault Agent or the Vault Secrets Operator renders into the pod (the defaults name `/vault/secrets/maeve-files-...`). One line break at the end of the file (`\n` or `\r\n`) is not part of the secret, because rendered files end with one; nothing else is trimmed. The file has 64 KiB at most |
| `env:NAME` | The value of the environment variable `NAME` |
| `vault-kv://<mount>/<path>#<key>` | The key `<key>` of the secret at `<path>` in the key/value engine (version 2) that is mounted at `<mount>`, e.g. `vault-kv://secret/maeve/files#signing_key`. It is read through the connection of [`[vault]`](#the-keys-of-the-station-pki), with the same login: the policy of the manager must allow `read` on `<mount>/data/<path>`. Without `[vault] address` such a reference is refused at startup, with an error that names the key of `[files]` |

The secrets are read once, when the manager starts: to rotate one, change it where it is
kept and restart the manager. A `file:` or `env:` reference that cannot be read (no such
file, a variable that is not set, an empty value) stops the manager at its start with an
error that names the key of `[files]` and the reference, never the value. A value that is
not one of the three forms is refused in the same way, without being repeated, so that a
secret that was written into the file by mistake does not end up in the log. The signing
key must have at least 32 bytes, e.g. `openssl rand -base64 48`. Whoever has it can make
upload and download URLs for every file; a new key ends every URL of the file endpoints
that was handed out before.

**When Vault does not give a secret.** A `vault-kv://` reference that Vault does not
resolve (Vault does not answer or refuses, or it has no such secret, no such key or an
empty value) never stops the manager, so that the charge stations are served whatever
state Vault is in. The manager starts without the file service and logs an error that
names the key of `[files]` and the reference. It then tries again on its own, first after
5 seconds and then after twice the time of the try before, a minute at most, and logs each
try that fails; the file service is on as soon as one succeeds, without a restart. Until
then files cannot be stored or read, and the retention deletes nothing. Every replica does
this for itself. Once the manager runs, nothing about the file service stops it any more:
a later try that fails for another reason (a signing key from Vault that is too short, a
bucket that does not exist, an access key that the object store refuses) is logged and
tried again too. The same findings do stop the manager when they are made at its start,
with Vault answering, and so does everything that is wrong with the section itself, which
is checked before a secret is read.

**The bucket.** The manager never creates a bucket and never changes the settings of
one. At its start it asks the object store whether the bucket is there:

* a bucket that is not there, and an access key that the object store refuses, stop the
  manager with an error that names `files.s3`;
* an object store that does not answer within 15 seconds, or that answers with a server
  error (a status from 500 on, as a proxy gives when the object store behind it is
  down), does not: the manager starts and logs an error, the charge stations are
  served, and the calls of the file store fail until the object store answers again.

The access key needs to read, write and delete the objects of the bucket, to abort
multipart uploads and to list the bucket, and nothing else (see
[the manager overview](../../docs/manager.md#the-object-store-of-the-files)). Every
object key starts with `key_prefix` and the id of the org that owns the file:

```
{key_prefix}{org id}/{kind}/{yyyy}/{mm}/{file id}/{file name}
```

`{kind}` is `firmware`, `diagnostics`, `log` or `export`, and the year and the month are
those of the creation of the file in UTC. Of the name that somebody gave the file only letters,
digits, `.`, `_` and `-` are kept (100 characters at most, no dots at its start and
never two in a row); the key is never made from a path that a caller or a charge station
sent.

An object is written once: the manager and the pre-signed upload URLs write with
`If-None-Match: *`, so that content that is there is never replaced. The object store
must honour that header on `PutObject` and `CompleteMultipartUpload` (MinIO and AWS S3
do); with one that ignores it, a second upload to the same pre-signed URL would replace
the first for as long as the URL is valid. The manager sends content in parts of 8 MiB
and holds one part in memory at a time, so an upload through the manager costs 8 MiB of
memory while it runs, whatever its size.

A write to the object store can end with an error although the object arrived: the
answer got lost, or the connection broke and the request was sent again, so that the
object store refused the second request because of the object of the first. The manager
therefore gives every object that it writes a random mark in the metadata of the object
(the header `x-amz-meta-write`), and after a write that ended with an error it asks the
object store whether the object under the key carries the mark of that write. If it
does, the write counts as done; if the object is of another writer, the key is taken,
as before. The mark has no meaning and is no secret: whoever downloads the object sees
it among the headers of the answer. An object that was uploaded with a pre-signed URL
has no mark.

**URLs.** A file is uploaded and downloaded with a URL that is valid for a limited time
and for that one file:

* the endpoint of the manager, `{public_base_url}/u/{token}` for an upload and
  `{public_base_url}/d/{token}` for a download. The token names the file, the direction
  and the end of its lifetime, is signed with `signing_key` (HMAC-SHA-256) and has 63
  characters at most;
* a pre-signed URL of the object store at `s3.public_endpoint`, for the downloads when
  `download_mode = "presigned"` and for the upload of an operator when
  `operator_upload_mode = "presigned"`. A charge station always uploads through the
  manager, which stops an upload at `max_upload_bytes.station`. A download falls back
  to the endpoint of the manager when the pre-signed URL is longer than the charge
  station can take.

Such a URL is a secret for as long as it is valid: the manager logs none.

**The file endpoints.** The listener at `http_addr` serves the URLs of the manager, in
plain HTTP; an ingress in front of it ends TLS for the host of `public_base_url` and
passes the path on unchanged (see [the manager overview](../../docs/manager.md#the-file-endpoints)).
It has no other authentication: the token is the credential. It listens also while the
file service waits for a secret, and answers `503` with `Retry-After: 30` meanwhile.

| Request | Answer |
|---------|--------|
| `GET /d/{token}` | `200` with the content, `Content-Type` (the one of the upload, else `application/octet-stream`), `Content-Length`, `ETag` (the SHA-256 of the content, quoted), `Accept-Ranges: bytes` and `Content-Disposition: attachment` with the name of the file. One range (`Range: bytes=0-9`, `bytes=10-`, `bytes=-10`) is answered with `206` and `Content-Range`; a range that starts after the end with `416`. A header with several ranges, one that cannot be read, or an `If-Range` that is not the `ETag` gets the whole file (`200`) |
| `HEAD /d/{token}` | The headers of the `GET`, without the content |
| `PUT /u/{token}`, `POST /u/{token}` | The body is the content, or, with `Content-Type: multipart/form-data`, the first part with a file name, whose name becomes the name of the file. `201` without a body when it is taken; `409` for a file that takes no upload (it has its content, failed or was deleted); `413` for more than `max_upload_bytes` of the kind; `400` for an empty upload or a multipart body without a file part; `422` for content that is not the size or the SHA-256 that was announced. A refused upload fails the file |

A token whose signature is wrong, a file that does not exist, the download of a file that
is not available, and the file of a tenant that is being purged or is purged are answered
with `404`; a token whose lifetime is over with `410`. The status of a tenant is not looked
at otherwise: the charge stations of a suspended or cancelled tenant keep downloading and
uploading. Every answer has `Cache-Control: no-store`. The log line of a request names its
route (`/d/{token}`, `/u/{token}`), never its path or its query.

**The file API.** Operators manage files through `/api/v0/files` (operations
`createFileUpload`, `completeFileUpload`, `listFiles`, `getFile` and `deleteFile` of the
[API spec](../api/api-spec.yaml)). Reading needs `cpms.station.read`, announcing,
completing and deleting `cpms.station.write`; a suspended or cancelled tenant cannot
change its files (`403 tenant_suspended`). An operator uploads firmware only: the
charge stations upload diagnostics and logs when a command asks them to. `getFile`
hands out a download URL valid for `operator_url_ttl`. The exports of the data of a
tenant are never listed, shown or deleted through the API, whatever the permissions of
the caller: the platform hands them out.

**Who may use a file.** A file belongs to one org. Only callers whose scope includes
that org manage it (complete its upload, delete it). Firmware can also be used by the
orgs below its owner in the tenant tree, so that an operator shares its firmware with
its customers by owning it: their charge stations can be told to download it, and their
operators read it through the API (`inherited: true`), but can neither complete nor
delete it (`403 inherited_file_read_only`). An org
next to the owner, and an org above it, never can, and diagnostics, logs and exports
never leave their org. The file store never looks at the status of a tenant: the files of a
suspended tenant are kept and expire like all others, and its charge stations keep
uploading and downloading.

**Uploads.** The upload of a firmware image is announced first, with its name and,
when they are known, its size and SHA-256; the file is `pending` until the content is
there and was checked. The manager reads the content, counts it and computes its
SHA-256: content that is empty, larger than `max_upload_bytes`, or not what was
announced fails the upload, and what arrived is deleted. A file takes one upload; one
that failed takes no second, and a new upload is announced instead.

**The commands that move files.** An OCPP 1.6 charge station downloads a firmware
image of the file store (`UpdateFirmware`, `SignedUpdateFirmware`), and uploads its
diagnostics and logs into it (`GetDiagnostics`, `GetLog`), and so does an OCPP 2.0.1
charge station (`UpdateFirmware` with `firmware.location`, `GetLog` with
`log.remoteLocation`, into a file of kind `log` also for its diagnostics), when a
command names the file store in its location instead of a URL: `cpms-file://{fileId}[?protocol=https|ftp|ftps]`
for a firmware image, `cpms-upload://new[?protocol=…]` for an upload (see the operations
of the [API spec](../api/api-spec.yaml): `fileId` of `updateChargeStationFirmware`, a
request of `requestChargeStationDiagnostics` or `requestChargeStationLogs` without a
location). When the command is queued, the firmware image must be available and usable
by the org of the charge station (its own, or inherited from an org above it), an upload
gets a pending file of the org of the charge station, and the stored command keeps the
reference (`cpms-upload://{fileId}`) with the file in its progress (`progress.fileId`).
The URL, or the FTP URL with a fresh credential, is made each time the command is sent;
it is not stored, not in the message log (which shows `***` for the location),
and not in the events. A firmware image that is no longer usable when the command is
sent fails the command (`PayloadResolution`). A firmware URL works for
`firmware_url_ttl` after the retrieve date, an upload URL for `upload_url_ttl` plus the
retries of the command; both are cut at 168 hours. The status notifications of the
charge station become the progress of its command (`FirmwareStatusNotification`,
`SignedFirmwareStatusNotification`, `DiagnosticsStatusNotification`,
`LogStatusNotification`; for OCPP 2.0.1 those with the request id of the command), and
the arrival of the upload makes it `Uploaded`. An upload
that the charge station reports failed, or reports done when nothing arrived
(`progress.fileMissing`), fails its file. The status of a tenant is never looked at: the
charge stations of a suspended or cancelled tenant get these commands as all others; the
files of an org that is being purged are not used. Without `[files]` a command that names
the file store is refused (`400 files_disabled`); while the file service waits for a
secret it is refused with `503` and nothing is queued.

**Retention.** The job `files-retention` runs every hour. It deletes the content of
the files whose `retention` is over (counted from the upload) and of the files that
waited for their upload longer than `retention.pending`, and marks their rows deleted;
the rows are kept. Firmware has no retention by default; an export is kept for
`[tenant_data] export_retention`. A change of a retention holds
for the files that are uploaded after it. A file that cannot be deleted (the object
store does not answer) is logged with the failed run and tried again by the next one.
An object that is written with a pre-signed upload URL after its file was deleted, which
the URL allows until its lifetime ends, is not found by the job: keep `operator_url_ttl`
short.

#### The FTP ingress

Charge stations that cannot use HTTPS upload their diagnostics and logs, and download
firmware, over FTP or FTPS. `manager ftp` is that FTP server: a process of its own, from
the same binary and the same configuration file as the manager, which works on the same
PostgreSQL storage and the same object store. It needs `storage.type = "postgres"`,
`[files] enabled = true` and `[files.ftp] enabled = true`, and does not start without
them. It never runs database migrations. With `[files.ftp] enabled = true` the manager
hands out `ftp://` and `ftps://` URLs that name `public_host_name`; the protocol of a URL
is chosen where a command asks for one.

```toml
[files.ftp]
enabled = true
public_host_name = "ftp.example.com"
# the address of the load balancer, which the PASV replies announce
public_ip = "203.0.113.10"
```

**Credentials.** An FTP URL carries a user name and a password that work for one file,
one transfer and a short time: `ftp://{user}:{password}@{public_host_name}/` for an
upload, `ftp://{user}:{password}@{public_host_name}/{file name}` for a firmware download.
The storage keeps the SHA-256 of the password, never the password. A login is taken only
when all of this holds:

* the user name is a credential that is not used, not revoked and not expired, and the
  password is its password;
* a credential of an `ftps://` URL logs in over a control connection with TLS
  (`AUTH TLS` first, or the port of implicit FTPS), and the data connections of that
  login must use TLS too (`PROT P`);
* its file is still what the credential was made for: for an upload a `pending` file of a
  charge station; for a download an `available` firmware file that the org of the
  credential may use (its owner or an org below it, looked at again at the login, so
  that a file that was deleted or a tenant that moved in the tree ends the access). An
  export is never served;
* the org of the file and the org of the credential are not being purged or purged.

Every login that is refused, whatever the reason, gets the same answer (`530
Authentication error: login incorrect`), so that nobody learns which user names exist.
The status of a tenant is not looked at otherwise: the charge stations of a suspended or
cancelled tenant keep uploading and downloading. After `max_failed_logins_per_minute`
failed logins from one IP address in a minute every login from it is refused until the
minute is over; charge stations behind one NAT address share that count.

**Transfers.** An upload login sees an empty directory, may create and enter directories
as charge stations often do, and takes one `STOR` of any name, from the start of the file
(no `APPE`, no `REST`). The credential is used up when the first data arrives; the content
goes through the file store into the object store, below `{key_prefix}{org id}/{kind}/`,
with the name that the charge station sent, and the file is `available` when it was
stored. More than `[files.max_upload_bytes] station` is answered with `552`, an empty
upload with `550`; both fail the file and leave nothing in the object store. A download
login sees the one firmware file in the root and takes `RETR` of it, also from a `REST`
offset; the credential is used up when the last byte was sent, so a download that broke
off can be resumed with the same URL until it expires. Everything else (deleting,
renaming, `SIZE`, `MDTM`, `SITE`, active mode) is refused. The connection is closed two
seconds after the transfer of the login. Passive data connections must come from the IP
address of the control connection. Transfers are binary; `TYPE A` is not converted.

**While the file service is not ready** (it waits for a secret of Vault, see above), every
new connection is answered with `421` and closed; the listener keeps running and the next
connection after the service is ready works.

**Logs and metrics.** The log names the user name of a login, never its password or an
FTP URL. `manager ftp` serves `/health` (`200 {"status":"OK"}` when the file service is
ready and the database and the bucket answer, `503` otherwise) and `/metrics` at
`health_addr`, with `maeve_ftp_sessions`, `maeve_ftp_refused_connections_total`,
`maeve_ftp_failed_logins_total`, `maeve_ftp_uploads_total`,
`maeve_ftp_failed_uploads_total`, `maeve_ftp_downloads_total`,
`maeve_ftp_received_bytes_total` and `maeve_ftp_sent_bytes_total`. How it is deployed is
described in [the manager overview](../../docs/manager.md#the-ftp-ingress).

#### The export of the data of a tenant

The platform can ask the manager for a copy of what the manager holds about one tenant:
for the tenant itself (data portability), and before the tenant is removed. The copy is
one file, written by a background job and handed out with a URL. What the law asks to be
kept of a tenant after its contract has ended is not an export: see
[the legal archive of a tenant](#the-legal-archive-of-a-tenant).

`POST /_control/v1/tenants/{orgId}:export` (operation `exportTenant` of
[`controlplane-spec.yaml`](../controlplane/controlplane-spec.yaml)) asks for it and is
answered at once with `202` and a job. `GET /_control/v1/tenants/{orgId}/jobs/{jobId}`
(operation `getTenantDataJob`) answers the job as it is now: `queued`, `running`,
`succeeded` or `failed`. Both are for a service of the platform that has the permission
`cpms.tenant.manage`, for every tenant, whatever the org of its token. An org that is
not a tenant is answered with 404 (`tenant_not_found`), a job that the tenant does not
have with 404 (`job_not_found`). The status of the tenant is not looked at: a tenant that
is suspended or cancelled is exported like an active one, and an export changes nothing
of the tenant and never stops its charge stations.

**One export at a time.** While an export of a tenant is queued or running, a second
request is answered with that same job (again `202`), so a caller can send its request
again without making a second file. After the job has ended, a request makes a new job.

**The file.** An export is a zip file `cpms-export-{job id}.zip` with one file for each
dataset and a `manifest.json` at its end:

* `{dataset}.ndjson` has one JSON object on each line, one for each row, with the columns
  of the dataset in a fixed order. A column without a value is `null`; times are in UTC.
  A dataset without rows is an empty file.
* `manifest.json` names the product (`cpms`), the version of the manager, the org, the
  job, when the export was made (`generated_at`), whether the identifiers of tokens are
  masked (`masked`), and for each file its name, its number of rows and the SHA-256 of
  its content.

The datasets, in the order of the file (what other rows refer to comes first):

| Dataset | What it holds |
|---------|---------------|
| `tenant`, `tenant_hostnames` | The tenant and its host names. Of its config only the settings that are no secret |
| `locations`, `evses`, `connectors` | The assets of the org |
| `stations`, `station_settings`, `station_runtime`, `station_status`, `connector_status`, `station_events`, `device_reports`, `variable_monitoring` | The charge stations of the org and what the manager knows about them |
| `token_groups`, `tokens` | The tokens of the org |
| `tariffs`, `tariff_versions` | The tariffs of the org |
| `transactions`, `transaction_meter_values`, `meter_values`, `cdrs` | The sessions of the org, their meter values and their CDRs |
| `reservations`, `charging_profiles`, `local_auth_list`, `local_auth_list_versions`, `display_messages` | What was set on the charge stations |
| `session_rules`, `session_rule_events` | The session rules of the org and when they fired |
| `commands` | The commands to the charge stations and their results |
| `status_history`, `presence` | The status history and the presence ledger of the connectors |
| `trust_anchors`, `station_certificates` | The CA certificates of the org and the certificates that were issued to its charge stations (certificates only, never a key) |
| `files` | What is known about the files of the org (not their content) |
| `ocpi_tenant_parties`, `ocpi_connections` | The CPO parties of the org in the multi-party OCPI role and their connections to OCPI peers, without their tokens |
| `ocpi_authorizations`, `ocpi_sessions`, `ocpi_cdrs` | The authorizations of roaming tokens by eMSPs (with the OCPI token that the eMSP sent), and the OCPI sessions and CDRs as they were sent |
| `ocpi_tokens` | The tokens that eMSPs sent to the CPO parties of the org |
| `ocpi_commands`, `ocpi_reservations` | The commands that eMSPs sent for the charge stations of the org, with their results (not the URL that a result went to), and the reservations that they made |
| `ocpi_locations`, `ocpi_parties`, `ocpi_registrations` | The OCPI data of the org (single-party mode) |

The rows are those of the org itself, never those of the orgs below or above it. A
session, with its meter values and its CDR, stays with the org that owned it when it
started, also after its charge station moved to another org. What the manager keeps for
each charge station without the org (its settings, its runtime details, its status) is
exported with the org that the charge station belongs to now.

**What is never exported.** No secret leaves the manager in an export, whoever asks:

* the hashes of the passwords of the charge stations, the hash of the onboarding
  password in the config of the tenant, and the user names and password hashes of the
  file transfers;
* the value of a setting of a charge station whose name says that it is a secret
  (`AuthorizationKey`, `BasicAuthPassword` and every name with `password`, `passphrase`,
  `secret`, `privatekey` or `psk` in it), and the values in the payload of a command
  that the command marked as secret: both are `"***"`;
* in what a command sent to a charge station and in what the charge station answered,
  the value of such a setting (`ChangeConfiguration`, `SetVariables` and the answers to
  `GetConfiguration` and `GetVariables`) and the location of a file transfer (`location`
  and `remoteLocation`, as in `UpdateFirmware`, `GetDiagnostics` and `GetLog`): a
  location can hold the user and the password of a file server, a signature or a token
  of a download, so the whole location is `"***"`, also in a command that an operator
  made and that marked nothing as secret;
* the OCPI credentials tokens (those of the connections of the multi-party OCPI role are
  stored only sealed or as a hash, and neither is exported), and the reference to the
  private key of a CA;
* where the content of a file is in the object store, and the identifier of the access
  token of the request that made a command or a file.

Not part of an export at all: the message log (it is large and is read through the
API), the requests to charge stations that wait to be sent, the requests for file
transfers (their locations can hold the credentials of a file server), the events that
wait for the message bus, the OCPI pushes that wait to be sent, the sync state of the
OCPI modules of a connection, the parties that an OCPI hub lists, the OCPI location index
(derived from the locations), and what belongs to the platform and not to one org (the
contract certificates, the issuing CAs of the platform). The content of the files of the
org (firmware, diagnostics, logs) is not copied into the export either; the dataset
`files` lists them, including the export itself as the file that it was while it was
written.

Every dataset names its columns: a column that is added to a table is not exported
until it is added to the dataset, and a test of the PostgreSQL storage fails when a
table or a column of the schema is neither exported nor left out with a reason.

**Masking.** The identifiers of tokens are masked like in the message log: of an
identifier only its last 4 characters are shown, and one of 4 characters or less not at
all. That holds for the uid, the contract id, the visual number and the group id of a
token, wherever they are: in the tokens, the sessions, the CDRs, the OCPI authorizations,
sessions and CDRs, the reservations, the local authorization lists, the session rules for a token and their events, and in the
payloads, results and progress of the commands. A request with the body
`{"unmasked": true}` asks for an export with the identifiers as they are. It needs the
permission `cpms.message_log.read_sensitive` on top; without it the request is answered
with 403. The manifest and the job say whether an export is masked. While an export of a
tenant is queued or running, a request for the other choice of masking is answered with
409 (`export_in_progress`). The secrets above stay out of an unmasked export too. The URL
to the file of an unmasked export is given only to a caller with that permission:
another caller gets the job without `download_url`.

**The job.** The job `tenant-data-jobs` looks for exports to write every 30 seconds. The
rows go from the database to the object store one by one, so an export costs the same
memory whatever its size (8 MiB for the part of the file that is being sent). Each
dataset is read on its own: an export is not one snapshot of the database, and a row
that is written while the export runs can be in one dataset and not yet in another. With
a read replica the datasets are read from it.

With several instances of the manager each export is written by one of them. While it
writes, the instance says so every 30 seconds; when it stops or dies, another instance
starts the export again from the beginning after 5 minutes, with a new file. An export
that was started 3 times and never ended is given up. An export whose data cannot be
read, or whose file cannot be written, fails at once and is not tried again: the job is
`failed` with an `error` in fixed words (never what the database or the object store
said, which is in the log), and a new request makes a new job. Nothing of a file that
failed is left in the object store; what an instance that died left behind is removed by
the retention of the file store after `[files.retention] pending`, which is also the
longest that writing one export may take.

**The download.** The answer for a job that succeeded has the number of rows of each
dataset (`counts`), the size and the SHA-256 of the file, and `download_url` with
`download_expires_at`: a URL to the file as [the file store](#the-file-store) makes it
(pre-signed, or the endpoint of the manager, by `[files] download_mode`), which works for
`export_url_ttl` and never longer than the file is kept. Every request for the job makes
a new URL. The URL is a secret: it is in that answer only (sent with
`Cache-Control: no-store`), never in a log, in the job or in an event. The file is
deleted `export_retention` after it was written, by the job `files-retention`; the job
stays and is answered without a URL from then on.

**Events.** When an export has ended, the manager emits `tenant.export_completed` (with
the job, the file, its size and SHA-256, the number of rows of each dataset, whether it
is masked and when the file expires; no URL) or `tenant.export_failed` (with the job
and the error), for the org of the tenant; see [domain events](#domain-events).

**Without a file store.** An export is a file of the file store. With
`[files] enabled = false` a request is answered with 503 (`export_not_configured`) and
no job is made. While the file store waits for a secret from Vault (see
[the file store](#the-file-store)), requests are taken and the jobs wait until it is
there. The section is read and checked in both cases: a value that is not valid stops
the manager at its start with an error that names the key. Firestore storage keeps no
jobs: both requests are answered with 501.

```toml
[tenant_data]
export_url_ttl = "24h"
export_retention = "720h"
```

#### The legal archive of a tenant

When a tenant has ended its contract, the law still asks for its invoicing records for
years. The platform can ask the manager to write them into a legal archive: a bucket of
an S3 object store with an object lock, in which what was written cannot be changed or
deleted until its retention ends. The manager only ever writes there. It has no call, no
job and no setting that deletes or changes an object of the archive.

**The order.** Cancel the tenant (`POST /_control/v1/tenants/{orgId}:cancel`), then ask
for the archive (`POST /_control/v1/tenants/{orgId}:archive`, operation `archiveTenant`
of [`controlplane-spec.yaml`](../controlplane/controlplane-spec.yaml)). The request is
answered at once with `202` and a job, which
`GET /_control/v1/tenants/{orgId}/jobs/{jobId}` follows like the job of an export. Both
are for a service of the platform with the permission `cpms.tenant.manage`. Only a
tenant with the status `cancelled` is archived: for another one the request is answered
with 409 (`tenant_not_cancelled`), and a job whose tenant was made active again before
it ran fails without writing. The charge stations of a cancelled tenant keep charging,
so CDRs can still be made after an archive was written: an archive holds what there was
at the moment it was read, and a later request writes a new, whole archive beside it.

**The request.** The body is optional:

```json
{"retain_until": "2036-12-31", "reason": "end of contract"}
```

* `retain_until` is the last day on which the objects are locked, as `YYYY-MM-DD`. They
  are locked through the whole of that day in UTC: until 00:00:00 UTC of the day after.
  The day must not be over, and it is 30 years from now at most: a date further away is
  taken for a typing mistake, because an object that is locked cannot be corrected.
  Without it the objects are locked for `default_retention` from the moment of the
  request (rounded up to a whole second).
* `reason` is free text of the caller, 500 characters at most. It is kept with the job
  and written into the manifest. The manager never logs it and puts it into no event.

A field that the request does not have (a misspelled `retain_until`, say) is refused
with 400 and not skipped, and a `retain_until` that is not a date, that is over or too
far away, and a `reason` that is too long are refused with 422 and the `field`. What is
checked, in this order: the org id (400), the body (400, 413), whether the storage keeps
jobs (501), whether the manager has a legal archive (503 `archive_not_configured`), the
fields (422), the tenant (404), its status (409 `tenant_not_cancelled`), an archive in
progress (409 `archive_in_progress`).

**One archive at a time.** While an archive of a tenant is queued or running, a request
that asks the same (the same `retain_until`, or none, and the same `reason`) is answered
with that job again, and a request that asks something else with 409
(`archive_in_progress`). After the job has ended, a request makes a new job.

**What is written.** Below `{prefix}{org id}/{job id}/attempt-{n}/`, where `n` counts
how often the job was started:

* `cdrs.ndjson.gz`: every CDR of the org, with every column that
  [an export](#the-export-of-the-data-of-a-tenant) has for a CDR. The identifiers of
  tokens are written as they are: the archive is the record that the law asks for.
* `sessions.ndjson.gz`: the sessions that these CDRs were made from (the rows of
  `transactions` that a CDR of the org names by charge station and transaction id), also
  when the charge station belongs to another org today. Without the columns that say
  nothing about what was charged and billed (the token group, the working state of the
  cost and idle calculation, the reservation). The times of a session are written as
  they are stored, without an offset; they are UTC.
* `tariff_versions.ndjson.gz`: the versions of the tariffs of the org that these CDRs
  were priced with, without who created them.
* `manifest.json`, written last: `product`, `app_version`, `org_id`, `job_id`,
  `generated_at`, `retain_until`, `retention_mode` (`"GOVERNANCE"`), `reason`,
  `requested_by` and, for each of the three files, its name, its number of rows and the
  SHA-256 of the object as it is stored (the compressed bytes).

Each file is JSON lines (one object per row), compressed with gzip. All three are read
at one moment: one read-only transaction of the primary database (repeatable read, never
the read replica), so the sessions and tariff versions are those of exactly the CDRs in
the archive. That transaction stays open while the archive is written, which keeps the
database from cleaning up rows that were changed meanwhile; for a tenant with very many
CDRs, ask for the archive when the database is not busy. Only the data of the org itself
is archived, never that of the orgs below it. The rows go from the database to the
object store one by one, so an archive costs the same memory whatever its size.

Every object is written once, with the retention mode `GOVERNANCE` until `retain_until`.
An archive counts only with its manifest, and the archive of a job is the one whose
manifest the job names. When an attempt does not finish (the instance of the manager
died, or the object store failed halfway), its objects stay in the bucket, locked like
the others: the manager cannot remove them. The next attempt writes under its own
`attempt-{n}/`, so it never meets them. Objects under a prefix that no succeeded job
names are leftovers of that kind and hold nothing that the archive of the job does not
hold.

**The job.** The job `tenant-data-jobs` writes the archives as it writes the exports:
one instance of the manager at a time, with a heartbeat, started again by another
instance after 5 minutes without one, given up after 3 starts. A job that succeeded
answers with the number of rows (`counts`: `cdrs`, `sessions`, `tariff_versions`), with
`retain_until`, and with `manifest_key`, `sha256` and `size_bytes` of the manifest.
There is never a URL to an archive: who may read it reads it from the bucket. A job that
failed has an `error` in fixed words, and a new request makes a new job.

**The bucket.** Each time an archive job runs, before it writes anything, the manager
asks the object store about the bucket (it also does so once when it starts, for the
log). The bucket must

* exist, **with an object lock**. A bucket only gets an object lock when it is created
  (`mc mb --with-lock`, `aws s3api create-bucket --object-lock-enabled-for-bucket`); it
  cannot be added later;
* have a **default retention with the mode `GOVERNANCE`** (of any length: every object
  of an archive carries its own date);
* have a **default encryption** (SSE-S3 or SSE-KMS).

When it does not, the job fails with an `error` that starts with
`archive_bucket_not_compliant` and says what is missing, and nothing is written. An
object store that does not answer, and one that does not let the manager ask, fail the
job with their own words. The manager never creates the bucket and never changes its
settings.

**The access key of the writer.** The manager needs a key that can ask the bucket how
it is set up and write objects with a retention, and nothing else. It must not be able
to delete an object or a version (`s3:DeleteObject`, `s3:DeleteObjectVersion`), to lift
a retention (`s3:BypassGovernanceRetention`) or to change the bucket. The manager sends
none of these requests; without the permissions it could not, whatever went wrong in
it. Use a key of its own for the archive, not the key of the file store. The policy, and
how the bucket is made, are in
[the object store of the legal archive](../../docs/manager.md#the-object-store-of-the-legal-archive).

**Correcting an archive** (personal data that has to be erased before its time, an
archive that was written for the wrong tenant) is not something the manager does. With
the mode `GOVERNANCE` a platform administrator who has `s3:BypassGovernanceRetention`
can remove a version of an object before its retention ends: a break-glass act outside
the manager, with a key that the manager never holds.

**Events.** When an archive has ended, the manager emits `tenant.archive_completed`
(with the job, the key of the manifest, its SHA-256 and size, `retain_until` and the
number of rows of each file; no reason) or `tenant.archive_failed` (with the job and the
error), for the org of the tenant; see [domain events](#domain-events).

**Nothing about the legal archive stops the manager.** The section is checked for its
form when the manager starts, enabled or not, and a value that is not valid stops it
with an error that names the key. Beyond that the charge stations are served whatever
the archive does: an access key that cannot be read yet (Vault does not give it, the
file is not rendered) leaves the manager without the store of the archive, it tries
again until the key is there, and requests are taken meanwhile and their jobs wait; a
bucket that is missing or not set up right, and an object store that does not answer,
are logged as errors at the start and fail the archive jobs until they are right. With
`enabled = false` a request is answered with 503 (`archive_not_configured`) and no job
is made. The legal archive does not need the file store, and the file store does not
need it. Firestore storage keeps no jobs: the request is answered with 501.

The access key is given as [secret references](#the-file-store), like that of the file
store: never as a value in the configuration.

```toml
[legal_archive]
enabled = true
prefix = "cpms/"
default_retention = "87600h"

[legal_archive.s3]
endpoint = "minio.minio.svc:9000"
bucket = "maeve-legal-archive"
access_key_id = "vault-kv://secret/maeve/legal-archive#access_key_id"
secret_access_key = "vault-kv://secret/maeve/legal-archive#secret_access_key"
```

#### The purge of a tenant

When a cancelled tenant has its legal archive, the platform can ask the manager to
delete its data: `DELETE /_control/v1/tenants/{orgId}?mode=purge` (operation
`purgeTenant` of [`controlplane-spec.yaml`](../controlplane/controlplane-spec.yaml)),
for a service of the platform with the permission `cpms.tenant.manage`. **A purge
cannot be undone.** It has no setting of its own: it uses the file store (`[files]`) to
delete the content of the files of the tenant, and never the legal archive.

**The order.** Cancel the tenant (`POST /_control/v1/tenants/{orgId}:cancel`), hand it
its export if it wants one (`POST /_control/v1/tenants/{orgId}:export`: after a purge
there is nothing left to export), write its legal archive
(`POST /_control/v1/tenants/{orgId}:archive`) and wait until that job has succeeded, then
ask for the purge. The request is answered at once with `202` and a job, which
`GET /_control/v1/tenants/{orgId}/jobs/{jobId}` follows like the other jobs. A request
for a tenant that is purged already is answered with `200` and the job that purged it; a
request while a purge is in progress with `202` and that job.

**What the platform must check, and what the manager checks.** The tenant must be
`cancelled`; the last legal archive of the org that succeeded must hold exactly the CDRs
that the org has now and be retained beyond now; no export and no archive of the org may
be queued or running; no session of the org may wait for its CDR; no session of the org
that has not ended may have shown activity (its start, a change, a meter value) in the
last 24 hours (a session that has been silent longer is deleted without a CDR); and no
row of another org may refer to a row of the org (a connector, an EVSE, a charge station
at a location, a token group, a token or a credit CDR). The credential with which a
charge station of an org below downloads a file of the org (a firmware it inherits)
refuses nothing: it is deleted with the file, and opens nothing once the file is gone.
What is checked, in this order:
the org id (400), `mode` (400), whether the storage keeps jobs (501: Firestore), the
tenancy mode (409 `single_mode`: in mode `single` the charge stations of one org cannot
be refused), the tenant (404), then the conflicts, each with 409 and its code:
`tenant_not_cancelled`, `archive_in_progress`, `export_in_progress`, `archive_required`,
`archive_stale` (a CDR was made after the archive: ask for a new archive), `cdrs_pending`,
`sessions_active` and `foreign_references`. Nothing is queued then and nothing changes.

**The job.** The job `tenant-data-jobs` runs the purge, one instance of the manager at a
time, in these steps:

1. It checks everything again: the request may be minutes old. A check that fails ends
   the job as failed with the code as its error, and the tenant stays `cancelled`.
   While the org has files whose content is not deleted yet and the file store is not
   ready, the job stays queued; without a file store at all it fails with fixed words
   and changes nothing.
2. It makes the tenant `purging`. **From this moment the charge stations of the org are
   refused:** the lookup of the gateway answers them like a charge station that the
   manager does not know, what they still send (messages, connections and
   disconnections) is dropped and recorded nowhere, no CDR is made for the org, the API
   answers every operation on a charge station of the org and every write for the org
   like one on something that does not exist (`404`), and the control plane answers the
   tenant like one that does not exist (`404`; `PUT` with `409 tenant_purged`),
   except for the purge itself and its job. Until then the tenant is cancelled as before:
   `active`, `suspended` and `cancelled` never refuse a charge station, a session or a
   command.
3. It waits until every instance of the manager refuses the org: `[tenancy] cache_ttl`,
   then the 5 minutes for which the message log and the status history remember the
   org of a charge station, and 30 seconds more; about 6 minutes with the default
   `cache_ttl`. Then it checks once more that the archive is complete and that no CDR
   is pending. When not, the tenant is `cancelled` again, the job fails with the code
   and nothing is deleted.
4. It deletes the CDRs of the org in one transaction that compares their number with
   the number of CDRs of the archive, and rolls back when they differ (the tenant is
   `cancelled` again, `archive_stale`, nothing deleted). The sessions without an org of
   their own that these CDRs name go in the same transaction. **That transaction is the
   point of no return:** the job records in it against which archive the CDRs were
   deleted, and from then on it only goes forward.
5. It deletes the content of every file of the org from the file store, of every kind
   and status, exports included.
6. It deletes the rows of the org, table by table in an order in which no foreign key
   deletes or changes a row of another org (except the credentials of other orgs to a
   file of the org, which go with the file), in batches of at most 5 000 rows, each its
   own transaction, and goes over the tables again until a whole pass deletes nothing
   (5 passes at most: then the job fails and the tenant stays `purging`).
7. It makes the tenant `purged` and ends the job with the number of rows that it deleted
   per dataset and table (`counts`, with `cdrs`, `legacy_sessions` and
   `file_objects`), and the event `tenant.purged` in the same transaction; a job that
   fails emits `tenant.purge_failed` with its error. The start and the end of a purge
   are logged with the org id, the job id and the counts.

A job can be stopped anywhere (the instance dies, the database fails). Another instance
starts it again after 5 minutes without a heartbeat, from the first step, and finds done
what is done; after 3 starts it fails. A purge that failed after its first delete leaves
the tenant `purging`: a new request makes a new job, which goes on without the checks
of the request.

**What is deleted.** Every row of the org, in every table: its charge stations and every
row that is kept by the key of one of them (status, settings, certificates, reports,
requests and the rest; a station whose row is gone belongs to the tenant whose org key
its key starts with), its sessions with their meter values (also on a charge station
that is in another org now), its CDRs, tokens and token groups, tariffs with their
versions, locations, EVSEs and connectors, reservations, charging profiles, commands,
session rules, the status history, the presence ledger, the message log, the trust
anchors and the certificates issued for its stations, its OCPI parties, connections
(with their push queues, sync state and hub parties), authorizations, sessions, CDRs,
the tokens, commands and reservations of eMSPs,
location index and registrations,
its files with their credentials, its export jobs, and its domain events
that were published. Nothing
of another org: a session of another org on a charge station that is in the purged org
now stays, complete, and the tenants below the purged one are not touched.

**What is kept.** The row of the tenant as a tombstone: the org id, the place in the
tree, the slug and the org key, which are never given to another tenant, and the org
key keeps the station keys of the org from ever belonging to another one. Its parties,
entitlements and config are cleared, and so are its hostnames, unless a charge station
that was transferred to another org still connects through them. Kept as well: the
archive and purge jobs of the org (they say where the legal archive is and what was
deleted), the domain events of the org that were not published yet (they are published
and go with the retention of the outbox), and the legal archive, which the purge does
not touch at all.

### Contract certificate validator

There is just one contract certificate validator implementation:
* [`ocsp`](#ocsp-contract-certificate-validator) - checks the certificate chain and validates the OCSP status of each provided certificate 

#### OCSP contract certificate validator

| Key          | Type                                           | Description                                                          |
|--------------|------------------------------------------------|----------------------------------------------------------------------|
| root_certs   | [RootCertProvider](#root-certificate-provider) | Configures how to retrieve the trusted root certificates             |
| max_attempts | int                                            | Maximum number of attempts to check the OCSP status of a certificate |

### Contract certificate provider

There are two contract certificate provider implementations:
* [`opcp`](#opcp-contract-certificate-provider) - contract certificates are retrieved from a contract certificate pool using the Open Plug&Charge Protocol (OPCP)
* [`default`](#default-contract-certificate-provider) - returns an error for all requests

#### OPCP contract certificate provider

| Key        | Type                                  | Description                                                           |
|------------|---------------------------------------|-----------------------------------------------------------------------|
| url        | string                                | Base URL for OPCP service that provides the contract certificate pool |
| auth       | [HttpAuthService](#http-auth-service) | Configures how to authenticate with the OPCP service                  |

#### Default contract certificate provider

There is no additional configuration for the default contract certificate provider.

### Charge station certificate provider

There are five charge station certificate provider implementations:
* [`opcp`](#opcp-charge-station-certificate-provider) - charge station certificates are issued using the EST service from the Open Plug&Charge Protocol (OPCP)
* [`local`](#local-charge-station-certificate-provider) - charge station certificates are issued using a CA implemented by the CSMS
* [`tenant_local`](#tenant-local-charge-station-certificate-provider) - the certificates of the charge stations are signed with the CA of the tenant of each station, and recorded so that they can be revoked
* [`delegating`](#delegating-charge-station-certificate-provider) - supports different charge station certificate providers for issuing V2G and CSO certificates
* [`default`](#default-charge-station-certificate-provider) - returns an error for all requests

#### OPCP charge station certificate provider

| Key        | Type                                  | Description                                             |
|------------|---------------------------------------|---------------------------------------------------------|
| url        | string                                | Base URL for OPCP service that provides the EST service |
| auth       | [HttpAuthService](#http-auth-service) | Configures how to authenticate with the OPCP service    |

#### Local charge station certificate provider

| Key  | Type                         | Description                                                                         |
|------|------------------------------|-------------------------------------------------------------------------------------|
| cert | [LocalSource](#local-source) | The source that provides the signing certificate, must be a PEM encoded certificate |
| key  | [LocalSource](#local-source) | The source that provides the signing key, must be a PEM encoded private key         |

#### Tenant local charge station certificate provider

Signs the certificates of the charge stations (not the V2G certificates) with the CA of
the tenant of each station, which it creates when the tenant has none, as
[the certificates of the charge stations](#the-certificates-of-the-charge-stations)
describes.

| Key      | Type     | Default   | Description |
|----------|----------|-----------|-------------|
| validity | duration | `"8760h"` | How long a certificate is valid; never longer than the CA that signs it. The CAs of the tenants are created for it: it must be shorter than `[pki] intermediate_validity` |

The manager does not start with `tenant_local` when the storage is Firestore (it keeps no
station PKI), when no `[pki] key_backend` creates keys (`vault-transit` with a
`[vault] address`, or `file` for development), when `validity` is not shorter than
`[pki] intermediate_validity`, or when it is the `v2g` provider of `delegating`. A Vault
that cannot be reached at the start does not stop it: the certificate requests are
refused until Vault answers. The other providers are not changed by any of this.

A deployment that signs the certificates of the charge stations with the CAs of its
tenants and gets the V2G certificates from a certificate pool:

```toml
[charge_station_cert_provider]
type = "delegating"

[charge_station_cert_provider.delegating.v2g]
type = "opcp"
# url and auth of the OPCP service

[charge_station_cert_provider.delegating.cso]
type = "tenant_local"

[charge_station_cert_provider.delegating.cso.tenant_local]
validity = "8760h"
```

#### Delegating charge station certificate provider

| Key | Type                                                                     | Description                                                  |
|-----|--------------------------------------------------------------------------|--------------------------------------------------------------|
| v2g | [ChargeStationCertificateProvider](#charge-station-certificate-provider) | The charge station certificate provider for V2G certificates |
| cso | [ChargeStationCertificateProvider](#charge-station-certificate-provider) | The charge station certificate provider for CSO certificates |

#### Default charge station certificate provider

There is no additional configuration for the default charge station certificate provider.

### Tariff service

The tariff service works out what a transaction costs. There is a single implementation:
* [`ocpi`](#ocpi-tariff-service) - rates a transaction with the OCPI tariff that was chosen for it when it started

The type `kwh`, which charged every transaction 0.55 per kWh, is gone: a configuration that names it is refused
when the manager starts. Set `fallback_energy_price_per_kwh = "0.55"` to go on charging the transactions without
a tariff that price.

#### OCPI tariff service

| Key                             | Description | Default |
|---------------------------------|-------------|---------|
| `fallback_energy_price_per_kwh` | The price per kWh, without VAT, of a transaction that has no tariff, as a decimal number in a string with at most 4 decimals. Empty: such a transaction has no price | `""` |
| `fallback_currency`             | The currency of that price (ISO 4217, three capital letters) | `"EUR"` |
| `rounding_scale`                | The number of decimals of the amounts of a price, 0 to 4 | `2` |
| `rounding_mode`                 | What happens to a half: `"half_up"` (away from zero) or `"half_even"` (to the even neighbour) | `"half_up"` |
| `running_cost_interval`         | The least time between two ratings of a transaction that runs. `"0s"` rates with every meter values message | `"60s"` |

```toml
[tariff_service]
type = "ocpi"
fallback_energy_price_per_kwh = "0.55"
fallback_currency = "EUR"
rounding_scale = 2
rounding_mode = "half_up"
running_cost_interval = "60s"
```

How a transaction gets its tariff, how it is rated and how its idle time is told are described below; the
settings of [the idle time of a transaction](#the-idle-time-of-a-transaction) are in
`[tariff_service.idle_detection]`.

#### The tariff of a transaction

When a transaction starts, the manager chooses the tariff that it is charged with and stores the version of
that tariff with the transaction (`tariff_id`, `tariff_version` and `tariff_source`; the `session.started`
event of an OCPP 1.6 transaction has them too). The tariff is the first of these that is a tariff of the org
of the transaction, is not deleted and is valid at the start of the transaction (the `start_date_time` and
`end_date_time` of its current version):

| Order | Tariff | `tariff_source` |
|-------|--------|-----------------|
| 1 | The override tariff of the token group of the token. A token is in the group that it was put in; otherwise, in the group with prefix match that has the token with the longest UID that the UID of the token starts with (in any case) | `token_group` |
| 2 | For an ad hoc session, the ad hoc tariff of the connector. A session is ad hoc when its token has the OCPI type `AD_HOC_USER`, or when the party of its token is one of the `adhoc_emsp_parties` of the [tenant config](#tenant-config) | `connector_adhoc` |
| 3 | The tariff of the connector | `connector` |
| 4 | The default tariff of the location of the EVSE, or of the location of the charge station when the EVSE is not in the asset model | `location` |
| 5 | The `default_tariff_ref` of the [tenant config](#tenant-config) | `tenant_default` |

A session of an eMSP that connected with [OCPI](#ocpi) has the steps 2 to 5 only, and is ad hoc when it
came through the connection for the ad hoc payments of the platform.

A transaction for which none of them applies has no tariff: only its `tariff_source` is stored, `fallback`
when the tariff service has a price for such a session and `none` otherwise.

The tariff of a transaction is chosen once. A tariff that gets a new version, or a connector that gets another
tariff, during the session does not change what the session is charged with. An OCPP 1.6 transaction gets its
tariff when it is recorded (the time of the manager decides whether a tariff is valid); an OCPP 2.0.1
transaction with the first event that names its EVSE (the time of that event decides). Charging never waits
for a tariff and is never refused for want of one: when the tariff cannot be selected within 2 seconds, or
cannot be stored, that is logged and the transaction starts without a tariff (no `tariff_source`).

Tariffs, token groups and the asset model are only stored in PostgreSQL and in memory. With Firestore no
transaction gets a tariff.

#### Tariffs and token groups

The tariffs and the token groups of an org are managed through the API (`/api/v0`). The fields of these
operations are in camelCase; the references to tariffs in the asset operations keep the names of those
operations (`tariff_ref`, `adhoc_tariff_ref`, `default_tariff_ref`).

| Operation | Permission | What it does |
|-----------|------------|--------------|
| `GET /tariffs` | `cpms.station.read` | A page of the tariffs of the orgs of the caller, each with its current version. Filters: `partyRef`, `type` (of the current version), `q` (name or OCPI id), `includeDeleted` |
| `POST /tariffs` | `cpms.tariff.write` | Creates a tariff with the body as its version 1 |
| `GET /tariffs/{tariffId}` | `cpms.station.read` | The tariff with its current version; its `ETag` is `"<currentVersion>"` |
| `PUT /tariffs/{tariffId}` | `cpms.tariff.write` | Stores the body as the next version, which becomes the current one |
| `PATCH /tariffs/{tariffId}` | `cpms.tariff.write` | Renames the tariff (`{"name": "..."}`); the name is not part of a version |
| `DELETE /tariffs/{tariffId}` | `cpms.tariff.write` | Marks the tariff as deleted |
| `GET /tariffs/{tariffId}/versions`, `.../versions/{version}` | `cpms.station.read` | Every version (the newest first), or one of them |
| `GET /tariffs/{tariffId}/ocpi` | `cpms.station.read` | The current version as the OCPI 2.2.1 Tariff of its party |
| `GET`, `POST /token-groups`; `GET`, `PUT`, `DELETE /token-groups/{groupId}` | `cpms.token.read`, `cpms.token.write` | The token groups of an org: name, `prefixMatch` and `overrideTariffRef`; the `ETag` of a group is `"<version>"` |
| `GET /token-groups/{groupId}/members`; `PUT`, `DELETE .../members/{tokenUid}` | `cpms.token.read`, `cpms.token.write` | The tokens of a group. `PUT` puts the tokens of the org with the UID into the group (out of the group that they were in), `DELETE` takes them out of it |

A tariff is an OCPI 2.2.1 Tariff (elements with price components and restrictions, minimum and maximum price,
validity, alternative texts) with three extensions: a `TIME` or `PARKING_TIME` component can have a grace period
(`gracePeriodS`) and a price per step (`pricePerStep`, from which its price per hour follows), and the tariff can
set `idleDetection` (see [the idle time of a transaction](#the-idle-time-of-a-transaction)). Its party
(`partyRef`) is a CPO party of the tenant, or an internal identity of it (country code `XX`). A body that breaks
a rule is answered with `422` and the fields that break it.

The content of a tariff only changes by a new version. A version is never changed after it was stored, so a
transaction that started under a version is still rated with it, and a CDR can be rated again with any version.
`PUT /tariffs/{tariffId}` needs `If-Match` with the current version as the caller read it (`"3"`), or `*`:
without it the answer is `428`, and `412` when the tariff has another current version by then.

A tariff is deleted by marking it: it is not chosen for a new transaction any more and is left out of the list
(unless `includeDeleted=true`), but it can still be read with its versions, and its OCPI id stays taken. A tariff
that is referred to cannot be deleted (`409`, `in_use`): by a connector (`tariff_ref`, `adhoc_tariff_ref`), by a
location (`default_tariff_ref`), by a token group (`overrideTariffRef`), or by the `default_tariff_ref` of the
[tenant config](#tenant-config) of its org.

Wherever the API sets a reference to a tariff, the tariff must be a tariff of the same org that is not deleted.
The tariff of a connector and the default tariff of a location must also belong to the party of the location (a
connector is published through OCPI with the tariffs of the party that publishes its location), and the ad hoc
tariff of a connector must have the type `AD_HOC_PAYMENT` in its current version. Anything else is answered with
`422` and the field. The connectors of `GET /locations/{locationId}/ocpi` name the OCPI ids of their tariffs
(`tariff_ids`: the tariff, then the ad hoc tariff).

OCPI has no field for the extensions, so `GET /tariffs/{tariffId}/ocpi` renders them as what OCPI can say: the
grace period of the charging time is the restriction `min_duration` of the element of the `TIME` component
(which becomes an element of its own when its element has other components, because a restriction holds for
every component of its element); the grace period of the parking time, which starts when the session stops
charging, is a sentence in the English `tariff_alt_text`; the price of a component with a price per step is its
price per hour; the idle detection settings are left out, with a sentence in the same text about when idle time
starts when the tariff charges parking time. The peers of [multi-party OCPI](#ocpi) get the same document. An
energy mix that is not one of OCPI is left out of it.

Every change of a tariff stores a `tariff.updated` event in the same database transaction (subject
`cpms.tariff.updated.<org_id>`, resource `urn:cpms:<org_id>:tariff/<tariff_id>`):

| Field       | Description |
|-------------|-------------|
| `tariff_id`, `ocpi_id`, `party_ref` | The tariff, its OCPI id and the party that publishes it |
| `version`   | The current version of the tariff after the change |
| `change`    | `created`, `versioned` (a new version), `renamed` or `deleted` |

A deletion also stores a `tariff.deleted` event with `tariff_id`, `ocpi_id` and `party_ref`, after the
`tariff.updated` event with the change `deleted`.

A change of a token group stores no event. These operations are refused (`403`, `tenant_suspended`) while the
tenant is suspended; reading is not, and neither is the charging of the sessions that the tariffs apply to. With
Firestore storage the operations answer `501`.

#### The cost of a transaction

A transaction is rated with the tariff version that was stored with it when it started, by the rules of OCPI
2.2.1; a transaction without a tariff with `fallback_energy_price_per_kwh`, and not at all when that is not set.

* The session is cut wherever a price can change: at every meter reading, where the idle time starts, where a
  grace period ends, and where a restriction of a tariff element starts or stops to hold (time of day, weekday,
  date, duration, energy; power and current are those of the readings). The energy between two readings is
  spread evenly over the time between them. Times of day, weekdays and dates are read on the clock of the
  location of the EVSE (its `time_zone`), else of the location of the charge station, else in UTC.
* For each of energy, charging time and parking time the price is that of the first tariff element whose
  restrictions hold and which has a price component for it; without one it is free. Elements for reservations
  are passed over.
* Charging time (`TIME`) is charged while the transaction charges, parking time (`PARKING_TIME`) while it is idle
  (see [the idle time of a transaction](#the-idle-time-of-a-transaction)). A grace period (`grace_period_s`) runs
  on the clock from the start of the transaction, or of the idle time, whether or not a price applies then, and
  only the time after it is charged. A `FLAT` component is charged once.
* What was charged of a dimension is rounded up to whole steps (`step_size`) of the price component that applied
  last. A time component with a `price_per_step` is charged by that price.
* Every part (start fee, energy, charging time, parking time) is rounded on its own, without and with VAT, to
  `rounding_scale` decimals. The VAT is that of each price component; a component without `vat` has the same
  amount with and without. The total is the sum of the rounded parts, raised to the `min_price` or held to the
  `max_price` of the tariff.

While a transaction runs, its cost so far is worked out with its meter values (OCPP 1.6 `MeterValues`, OCPP
2.0.1 `TransactionEvent` Updated), at most once in `running_cost_interval`. When it ends, its final cost is
worked out, and the answer to an OCPP 2.0.1 Ended event has it as `totalCost`, with VAT. The cost is stored with
the transaction (`cost_currency`, `cost_excl_vat`, `cost_incl_vat`, `cost_final`, `cost_rated_at`; `last_cost`
has the amount with VAT), and the transaction API shows it as `cost` (`currency`, `exclVat`, `inclVat`, `final`)
beside `tariffId` and `tariffVersion`. The `session.updated` and `session.completed` events of a transaction
(OCPP 1.6 and OCPP 2.0.1 alike) carry it as `cost`, when it was worked out for them:

| Field            | Description |
|------------------|-------------|
| `currency`       | The currency of the tariff |
| `excl_vat`, `incl_vat` | The total without and with VAT |
| `final`          | `false` in `session.updated` (the cost so far), `true` in `session.completed` |
| `tariff_id`, `tariff_version` | The tariff version that the session was rated with; left out for a session without a tariff |
| `energy_wh`      | The energy that the cost is for |
| `charging_s`, `parking_s` | The charging and the idle time in seconds that the cost is for |

An OCPP 2.0.1 charge station gets the cost so far of a transaction (with VAT) as a `CostUpdated`, which goes
through the command queue (actor `svc:running-cost`) and expires after 2 minutes, so that a station that was away
does not get an old cost. A transaction gets one at most once in `[ocpp201] cost_updated_interval` (60 seconds by
default), and only when its cost changed by `cost_updated_min_delta` (0.01 by default) or more since the last one
(since 0 for the first); a transaction without a token and without a tariff gets none, and the end of a
transaction is answered with its `totalCost` instead. What was sent last is kept in the memory of the instance
that sent it: after a restart, or on another instance, the next cost so far is sent when it differs by the
smallest change from 0. A `CostUpdated` that cannot be queued is logged, and the answer to the station is the
same; there is no `CostUpdated` without a command queue (Firestore).

```toml
[ocpp201]
cost_updated_interval = "60s"
cost_updated_min_delta = 0.01
```

#### The tariff and the cost on the charge station

An OCPP 2.0.1 charge station that can show them (the use cases I01 to I03 of OCPP 2.0.1) gets texts for the
driver in the answers that it gets, in UTF8 and of 512 characters at most (cut at a word boundary):

| When | Field of the answer | Text |
|------|---------------------|------|
| An `Authorize`, and the first `TransactionEvent` of a transaction with a token, that is `Accepted` | `idTokenInfo.personalMessage` and `language1` | The tariff for the token: the tariff of the transaction when it has one, else the tariff that the token gets at the EVSE (EVSE 1, connector 1 for an `Authorize`) |
| An `Updated` event that sends a `CostUpdated` | `updatedPersonalMessage` | The cost so far with VAT and the energy, "1.65 EUR · 5.50 kWh" |
| The `Ended` event | `updatedPersonalMessage`, beside `totalCost` | The final cost, "Total 3.30 EUR · 11.00 kWh" |

The text of a tariff is the alternative text (`alt_text`) of its version in the language of the token
(`language_code`), else its first alternative text, else a summary of its prices with VAT, such as
"0.363 EUR/kWh · 0.242 EUR/10 min after 15 min idle (Mon,Tue,Wed,Thu,Fri 08:00-20:00)". Amounts have the decimals
of their currency. A text that cannot be made (the tariff cannot be read, or not in 2 seconds) is logged, and the
answer goes without it: a token or a transaction is never refused because of it.

What a station shows comes from its device model (the reports that it sends): the tariff texts only where
`TariffCostCtrlr.Enabled[Tariff]` is `true`, the cost texts and the `CostUpdated` only where `Enabled[Cost]` is
`true`. A station whose last complete `FullInventory` base report (all its parts stored) had no `TariffCostCtrlr`
gets none of them; the final cost (`totalCost`) is answered as ever. A station without such a report and without a
`TariffCostCtrlr` in its device model (or that the manager has no device model of) gets them all. The status of
the tenant is not looked at.

The manager keeps the `TariffCostCtrlr` of an OCPP 2.0.1 station in line with its tariffs, through the command
queue (actor `svc:tariff-display`): after its boot is accepted, after the last part of a base report, and after a
change through the API of the tariff of one of its connectors (`tariff_ref`, `adhoc_tariff_ref`, a new EVSE or
connector), of the default tariff of a location, a new version of a tariff or a change of the default tariff of
the tenant (these three configure every OCPP 2.0.1 station of the org). It compares the device model with:

| Variable | Value |
|----------|-------|
| `Currency` | The currency of the tariffs of the connectors of the station; when they differ, the currency of the default tariff of the tenant (none: the currency is left as it is) |
| `TariffFallbackMessage` | The text of the tariff of the station for a driver without a token (EVSE 1, connector 1) |
| `TotalCostFallbackMessage` | `[ocpp201] total_cost_fallback_message` |
| `Enabled` (`Tariff`, `Cost`) | `true` where `Available` with the instance is `true` |

and sends one `SetVariables` with the variables that differ (none when all match); a variable that the device
model does not have, or has as `ReadOnly`, is left out, and a text is cut to the `maxLimit` of its variable. The
result of the `SetVariables` updates the device model. What fails is logged; the answer to the station or to the
API never waits for it.

With `[ocpp201] tariff_display_message = true`, a station whose device model has no `TariffCostCtrlr` gets the
text of its tariff as a display message instead (`SetDisplayMessage` with the id `tariff_display_message_id`,
priority `NormalCycle`, state `Idle`) at the same moments, unless that message with that text is pending or
accepted already.

```toml
[ocpp201]
total_cost_fallback_message = "Final cost will be shown in your receipt."
tariff_display_message = false
tariff_display_message_id = 9001
```

The rating never holds up or fails the answer to the charge station, and never stops a transaction: each rating
has at most 2 seconds, and when it fails that is logged and the event, the answer or the transaction is left
without a cost. With Firestore only the transactions without a tariff can be rated (there are no tariffs), in
UTC, and only the amount with VAT is kept.

#### The idle time of a transaction

When a transaction ends, the manager works out from the readings of its energy register (the meter start, the
meter values and the meter stop) how long it charged and how long it stayed plugged in after that, and stores
that with the transaction: `idle_started_at`, `idle_s` and `charging_s` (seconds), `average_power_w` and
`analysed_at`. The transaction API shows them as `idleStartedAt`, `idleS`, `chargingS` and `averagePowerW`.

The power of a transaction is measured between two readings that differ, so a charger that charges slowly, or
whose register moves in steps of 100 Wh, is not taken for idle. The transaction charges while that power is at
least the higher of `min_charging_power_w` and `charging_power_share` of the highest power of the connector, and
it is idle from the end of the last such interval to its stop. A transaction that never charged is idle from its
start. The highest power of the connector is the `max_electric_power` of the connector in the asset model; without
one, the capacity of the charge station (`max_capacity_kw`); when neither is known, only `min_charging_power_w`
counts. The average power is measured over the same intervals, from one change of the energy register to the
next: the energy divided by the time of those in which the power was above `min_charging_power_w`. A charger of
3.6 kW whose register moves in steps of 100 Wh therefore shows 3.6 kW, however often it is read. A pause in which
nothing is drawn is time of the interval that the next change ends: it lowers the average as long as the power of
that interval stays above `min_charging_power_w`.

| Key                    | Description | Default |
|------------------------|-------------|---------|
| `charging_power_share` | The share of the highest power of the connector from which a transaction charges, above 0 and at most 1 | `0.01` |
| `min_charging_power_w` | The lowest power in W that counts as charging | `200` |
| `timestamp_tolerance`  | How long before the start or after the end of a transaction a meter reading may be timed and still be used; a reading further away comes from a clock that was wrong | `"1h"` |
| `fresh_session`        | How long after its start a running transaction is never shown as parking. No stored value depends on it | `"60s"` |

```toml
[tariff_service]
type = "ocpi"

[tariff_service.idle_detection]
charging_power_share = 0.01
min_charging_power_w = 200
timestamp_tolerance = "1h"
fresh_session = "60s"
```

A tariff version can set `charging_power_share` and `min_charging_power_w` for the transactions that are charged
with it (`idle_detection`); what it does not set comes from these settings.

The analysis never holds up or fails the answer to the charge station: when it takes more than 2 seconds, or
fails, that is logged and the transaction has no analysis. With Firestore no transaction is analysed.

#### The CDR of a transaction

Every transaction that ends gets a charge detail record (CDR): what the session is charged, with where and
for whom it took place. A session without energy, or one that costs nothing, gets one too. A CDR is written once
and never changed (the table refuses every update), and an event `cdr.created` is stored with it in the same
database transaction. A CDR holds:

* the price of the final rating of the transaction (see [the cost of a transaction](#the-cost-of-a-transaction)):
  the total and its parts (start fee, energy, charging time, parking time) without and with VAT, the energy, the
  duration with its charging and its idle time, the charging periods, the price breakdown, and what the price was
  worked out from, so that the session can be rated again later;
* the tariff version that the session was rated with, as it was: a tariff that changes later changes no CDR. A
  session that was rated with `fallback_energy_price_per_kwh` has that price as its tariff;
* the location, the EVSE and the connector of the asset model, and the party of the location with its OCPI
  country code and party id. A session at a charge station without an EVSE for it has the location of the charge
  station (remark `no EVSE in the asset model`), and one at a charge station without a place has none (remark
  `no asset mapping`);
* the token of the org with the UID of the session (type, contract id, issuer) and its token group. A token that
  the token store does not have is recorded by its UID, as `RFID` for what was held against a reader, `APP_USER`
  for a token of type `Central`, and `OTHER` for anything else;
* how the session was authorised: `WHITELIST` for a transaction that the charge station reported as offline,
  `COMMAND` when a remote start began it, `AUTH_REQUEST` otherwise;
* the serial number of the meter that the charge station reported, and the meter start and stop.

A CDR belongs to the org of its transaction, and its event is emitted there. That stays so when the charge
station has moved to another org before the CDR is made: the location, the EVSE and the connector are records
of the new org by then, so the CDR has no location and no party (remark `the charge station belongs to another
org now: no location`), and keeps the token and the tariff version of the org of the session.

A transaction without a tariff, when `fallback_energy_price_per_kwh` is not set, has no price: its CDR says what
happened at no cost and is marked `unpriced`, in the currency `fallback_currency`. A transaction that cannot be
rated because its record does not describe a session (it ends before its start, which is how a stop of a
transaction is recorded that the manager never saw start; or its start is not known) gets a CDR without costs
too, marked `unpriced`, whose remark starts with `not rated:` and gives the reason. The costs of an unpriced CDR
are not a price.

The CDR is made when the transaction ends (`finalize_delay = "0s"`), from the rating that gives the transaction
its final cost, and within the 2 seconds that this rating has: the answer to the charge station takes no longer
with a CDR than without one. A CDR that cannot be made then is logged, and the job `cdr-sweep` makes it: every
`sweep_interval` it takes the ended transactions that have no CDR, the one that ended first first, at most 100
in a run. A transaction whose CDR cannot be made is logged and tried again after `sweep_interval`, then after
twice as long each time, an hour at most; the runs pass over it in the meantime, so the other transactions get
their CDRs. With a `finalize_delay` every CDR is made by that job. With Firestore storage no CDRs are made.

CDRs are made for the transactions that end after the database was upgraded to keep CDRs. The transactions that
had already ended at that moment get no CDR and no `cdr.created` event: the upgrade marks them (the column
`no_cdr` of `transactions`, migration `000051`), the job passes over them, and a stop that a charge station sends
once more for one of them makes no CDR either. What counts is the transaction as it was at the upgrade, not the
time of its stop: a transaction that ran then, and one that the manager first hears of later, gets its CDR also
when its charge station was offline and reports a stop from before the upgrade. A CDR that a transaction has
already is kept. To give one of the marked transactions its CDR after all, clear its mark in the database; the job
makes the CDR at its next run, with its event:

```sql
UPDATE transactions SET no_cdr = false WHERE charge_station_id = '<station key>' AND id = '<transaction id>';
```

The `cdr.created` event (subject `cpms.cdr.created.<org_id>`, resource `urn:cpms:<org_id>:cdr/<cdr_id>`):

| Field            | Description |
|------------------|-------------|
| `cdr_id`, `ocpi_id` | The id of the CDR and its OCPI id (the id without hyphens) |
| `revision`, `financial_type`, `credit_reference_id` | 0, `DEBIT` and null for the CDR of an ended transaction; for the CDRs of a [correction](#correcting-a-cdr) see there |
| `party_ref`, `country_code`, `party_id` | The party of the location, and its OCPI ids; null when they are not known |
| `station_key`, `station_id`, `transaction_id` | The charge station and the id that the transaction is stored with |
| `location_id`, `evse_uid` | The location and the EVSE of the asset model; null when they are not known |
| `start_date_time`, `end_date_time` | The start and the end of the session |
| `token`          | `uid`, `type`, `contract_id` and the issuer, `country_code` and `party_id` (empty for a token that is not stored) |
| `currency`, `total_cost` | The currency, and the total as `excl_vat` and `incl_vat` |
| `total_energy_kwh`, `total_parking_time_h` | The energy in kWh and the idle time in hours |
| `unpriced`       | `true` when the cost of zero is not a price |

```toml
[cdr]
finalize_delay = "0s"
sweep_interval = "1m"
```

#### Correcting a CDR

A CDR is never changed. `POST /api/v0/cdrs/{cdrId}/corrections` (permission `cpms.cdr.write`) corrects one by
adding CDRs to those of its transaction:

* a **credit CDR** (`financial_type` `CREDIT`), which takes the CDR back: a copy of it with every amount negated
  (the stored amounts with the other sign, not the amounts of another rating), the same `revision`, and
  `credit_reference_id` set to the CDR that it takes back;
* unless the correction only takes back, a **new debit CDR** with the next `revision`, which charges the session
  again. The place, the token and the meter of the session are those that the corrected CDR recorded.

The `mode` of the request says how the session is charged again:

| Mode          | The new debit CDR |
|---------------|-------------------|
| `rerate`      | The session is rated again from what the price of the CDR was worked out from, with the tariff version that the request names (`tariffId`, `tariffVersion`: a tariff of the org of the CDR, in any of its versions) and with the start of the idle time that it gives (`idleStartedAt`, a moment of the session, or `null` for a session that was never idle). Without a version it is the current version of the tariff, and without a tariff the tariff of the CDR. A CDR that was rated with `fallback_energy_price_per_kwh` is rated with that price as the CDR recorded it. A CDR without a price needs a tariff, and may get one in another currency; otherwise the tariff must have the currency of the CDR. The tariff source of the new CDR is `correction` when the tariff is not the one that the session started under |
| `manual`      | The amounts without VAT of the parts of the price that `components` names (`flat`, `energy`, `time`, `parking`) are set; the other parts, and what the CDR says about how the session was charged (energy, minutes, steps, charging periods), stay. The amount with VAT of a part follows from the `vat` that is given, else from the VAT that the part had in the CDR (none when it cost nothing), and is rounded as the rating rounds. The total is the sum of the parts: a minimum or a maximum price of the tariff is not applied. An amount has no more decimals than `rounding_scale` |
| `credit_only` | None: the session is not charged any more |

Every correction needs a `reason` (at most 255 characters), which is recorded with who asked for it in the new
CDRs (`correction`) and in the event; a `remark` replaces the remark of the CDR in the new CDRs. With
`dryRun=true` the correction is worked out and answered (`200`), and nothing is stored: the CDRs of the answer
have no id. A correction that is stored is answered with `201`, a request that breaks a rule with `422` and the
fields that break it.

A CDR is corrected once, at any time after it was made. A second correction of it, and a correction of a credit
CDR, are answered with `409` (`already_corrected`, `not_a_debit`) and `currentCdrId`, the CDR of the transaction
that can be corrected: its newest debit CDR. To undo a correction, correct that CDR (for example with `rerate` and
the tariff version of the first CDR). After a `credit_only` correction the transaction has no CDR left that can be
corrected.

The CDRs of a correction belong to the org of the CDR that is corrected, also when its charge station has moved
to another org since: only a caller that may reach that org can correct the CDR (anyone else gets `404`, as for a
CDR that does not exist), and the events are emitted there. A correction is refused (`403`, `tenant_suspended`)
while the tenant is suspended.

The credit CDR, the new debit CDR, their events and the new cost of the transaction (the total of the new debit
CDR, or zero) are stored in one database transaction, or not at all. The events are a `cdr.created` event for
each new CDR (the credit CDR with its negative `total_cost` and its `credit_reference_id`), followed by
`cdr.corrected` (subject `cpms.cdr.corrected.<org_id>`, resource `urn:cpms:<org_id>:cdr/<original_cdr_id>`):

| Field            | Description |
|------------------|-------------|
| `original_cdr_id`, `credit_cdr_id`, `debit_cdr_id` | The CDR that was corrected, its credit CDR and the new debit CDR (null for `credit_only`) |
| `station_key`, `station_id`, `transaction_id` | The charge station and the id that the transaction is stored with |
| `currency`       | The currency of the new total (of the original one for `credit_only`) |
| `original_total`, `new_total`, `delta` | The total of the corrected CDR, the total of the new debit CDR (zero without one) and the new total less the original one, each as `excl_vat` and `incl_vat`; `delta` is negative when the session got cheaper |
| `mode`, `reason`, `actor` | `rerate`, `manual` or `credit_only`, the reason that was given and who asked for the correction |
| `token`          | The token of the session as the CDR recorded it: `uid`, `type`, `contract_id`, `country_code` and `party_id` |
| `adhoc`          | `true` when the session is one of ad hoc payment by that token: its type is `AD_HOC_USER`, or its issuer is one of the `adhoc_emsp_parties` of the tenant |

The manager moves no money: a correction only writes CDRs and events, and a consumer of `cdr.corrected` decides
what follows from it. With Firestore storage there are no CDRs, and the operation is answered with `501`.

#### Sessions, CDRs and the CDR export

The sessions and the CDRs of an org are read through the API (`/api/v0`), across all its charge stations, with
the permission `cpms.session.read`. The fields and the parameters are in camelCase. A session and its CDRs belong
to the org that owned the charge station when the session started, and stay with it when the charge station
moves to another org: each caller gets what belongs to the orgs that it may reach, and a CDR of another org is
answered with `404`, like one that does not exist. A suspended tenant can still read.

| Operation | What it answers |
|-----------|-----------------|
| `GET /sessions` | A page of the transactions of every charge station, the one that started last first: what `GET /cs/{csId}/transactions` shows of a transaction, with `chargeStationId`, `orgId`, `locationId` (the location of its EVSE in the asset model as it is now, when that EVSE belongs to the org of the session), `tariffSource` and `cdrId` (its newest debit CDR, unless a correction took that one back and charged nothing in its place). Filters: `chargeStationId`, `locationId`, `status` (`active`, `completed`), `tokenUid`, `from` and `to` (the start of the session) |
| `GET /cdrs` | A page of CDRs, by the start of their session and then by their id. Filters: see below |
| `GET /cdrs/{cdrId}` | One CDR with the tariff version that the session was rated with (`tariff`), the charging periods, the price by its parts (`priceBreakdown`, and `priceInfo`, the same amounts as a flat list) and `chain`: every CDR of its transaction, by revision, the debit CDR of a revision before its credit CDR |
| `GET /cdrs/export` | The CDRs of a period as CSV: the CDR export |
| `GET /cdrs/summary` | The number of CDRs, their total cost and their energy for each issuer of tokens and currency, the row with the most CDRs first; with `format=csv` as CSV |

The lists come in pages of `limit` (50, at most 200) with `nextCursor`, which is the `cursor` of the next page.
The transactions that had ended before the database was upgraded to keep CDRs are in the list of the sessions,
without a CDR.

The list, the export and the sums of the CDRs have the same filters:

| Parameter | Selects |
|-----------|---------|
| `from`, `to` | A period: from `from`, before `to`. The export needs both, at most 366 days apart |
| `periodField` | What the period is about: `start` (the default), the start of the session, or `created`, the time at which the CDR was stored. With `start` the credit and the new debit CDR of a correction are in the period of their session, so an export of a past month changes when one of its sessions is corrected; with `created` they are in the period in which the correction was made, and a period that is over does not change any more |
| `partyRef` | The CDRs of the locations of a party of the org |
| `emsp` | The CDRs whose token was issued by a party, as `CC*PID` in any case, or `none` for the CDRs whose token has no issuer |
| `locationId`, `chargeStationId`, `transactionId` | The CDRs of a location, of a charge station (as in `/cs/{csId}`), of a transaction |
| `financialType` | `DEBIT` or `CREDIT` |
| `includeFree` | Also the CDRs whose total cost without VAT is zero (sessions without energy, with a free tariff, or without a price), which are left out otherwise |
| `contractIdPrefix` | The CDRs whose token has a contract id that starts with a text, in any case |

**The CDR export** is CSV with 44 columns: a first line with their names, then a line for each CDR, by the start
of the session and then by the id. The fields are separated by `;`, numbers have a decimal point, and the file
is named after the period and the filters (`Content-Disposition`, `<from>_<to>_<emsp or ALL>_<party or ALL>.csv`).
The amounts are without VAT and are those of the CDRs as they are stored: nothing is rated again and nothing is
rounded. They have 2 decimals (`rounding_scale` when that is more), and never fewer than the stored amount has. A
credit CDR has the negative amounts that it is stored with and a negative `Volume`, so the lines of a CDR and of
its credit CDR add up to nothing, and the sums of `GET /cdrs/summary` with the same filters are the sums of the
lines. The CDRs are written while they are read, 200 at a time; an export that fails after its first lines were
sent closes the connection before the answer is complete.

| Columns | Value |
|---------|-------|
| `CDR_ID` | The OCPI id of the CDR |
| `Start_datetime`, `End_datetime` | The start and the end of the session in UTC (`2026-10-01T10:00:00Z`) |
| `LocalStart_datetime`, `LocalEnd_datetime`, `Timezone` | The same in the time zone of the location, with its offset (`2026-10-01T12:00:00+02:00`), and that time zone; UTC for a CDR without a location |
| `Duration`, `Volume` | The duration in hours, with 4 decimals, and the energy in kWh, with 3 |
| `Charge_Point_Address`, `Charge_Point_ZIP`, `Charge_Point_City`, `Charge_Point_Country`, `Location_ID`, `ExternalReference` | The location as the CDR recorded it: address, postal code, city, country, OCPI id, and the first of its external references |
| `Charge_Point_ID`, `ConnectorId` | The id of the charge station without its org key, and that id with the OCPI id of the connector (`CP001-1`) |
| `Authentication_ID`, `Contract_ID` | The UID and the contract id of the token |
| `Service_Provider_ID`, `Token_OU_Code` | The country code and the party id of the issuer of the token (`ESABC`), and its party id |
| `Infra_Provider_ID` | The country code and the party id of the party of the location |
| `OU_Code`, `OU_Name` | The slug of the tenant (the manager keeps no other name of a tenant) |
| `Tariff_Name`, `Tariff_kWh` | The name that the tariff has now, and the price per kWh without VAT of the first energy component of the tariff version of the CDR, with 4 decimals |
| `Calculated_Cost` | The total cost |
| `Start_Tariff`, `EnergyCosts`, `Charging_Time_Cost`, `Parking_Time_Cost` | The start fee, and the cost of the energy, of the charging time and of the parking time |
| `Meter_ID`, `MeterStart`, `MeterStop` | The serial number of the meter, and the meter start and stop in Wh |
| `TransactionId` | The id that the transaction is stored with |
| `ApprovalStatus` | `APPROVED` for a debit CDR, `CREDIT` for a credit CDR |
| `Charge_Point_Type`, `Product_Type`, `Tariff_Type`, `OBIS_Code`, `Token_OU_Name`, `Owner`, `Operator`, `Sub_Operator`, `FirstSuccessfulSync` | Empty: the manager has nothing for them |

With Firestore storage these operations answer `501`.

#### The session rules

The session rules of an org hold its sessions to limits. An energy limit (`energy_limit`) gives a token, the
tokens of a token group or every token of the org an amount of energy for each period of a month, which starts on
the `anchor_day` of the rule at midnight in its `time_zone`. The rule of the narrowest scope that matches a token
applies: the rule of the token before that of its token group (the group that the UID belongs to, by exact match
first, then by the longest prefix, as for [tariffs](#tariffs-and-token-groups)) before that of the org. A rule with
`exempt` lifts the limits of the wider scopes. The energy of a period is that of the ended sessions of the org
that started in it: the sessions of the token, or with `budget_mode = "shared"` (a rule of a token group) those
that were recorded under the group when they started. A session is recorded under the group that its token is in
when it starts, and stays there when the token moves to another group. Sessions that run are not counted, so two
sessions at the same time can together go over the limit.

A time limit (`time_limit`) gives the sessions at a location, or at every location of the org, a longest duration
(`max_duration_s`). The rule of the location of the charge station applies before that of the org, and a location
rule with `exempt` lifts the org limit. A new time limit is in dry run (`dry_run` defaults to `true`): it only
records what it would do until it is updated with `dry_run = false`.

No rule refuses or stops a session of an eMSP that connected with OCPI: its driver has no contract with the org.

* **Authorization.** An OCPP 1.6 `Authorize` or `StartTransaction` of a token that the token store accepts is
  refused with the `reject_status` of the rule (`Blocked`, or `Invalid`) once the energy of the period has reached
  the limit, with the current time as `expiryDate`, so that the charge station does not keep the refusal in its
  cache. The transaction of a refused `StartTransaction` is recorded all the same: OCPP needs its id, and the
  charge station stops it. A remote start of such a token is refused before it is queued: `POST
  /cs/{csId}/start-transaction` answers `409` with the error `session_rule_blocked`, and an OCPI `START_SESSION`
  `REJECTED`. The rules of the org that owns the charge station apply. A token that the token store does not
  have (one accepted through `allow_any_token`, or a token of an eMSP) is not refused. An OCPP 2.0.1 `Authorize`, and the token of a
  `TransactionEvent` that starts or runs a transaction, are refused alike (`Blocked` or `Invalid`, with the current
  time as `cacheExpiryDateTime`); the token of an Ended event is not checked.
* **A session that runs.** With the meter values of an OCPP 1.6 session the energy of its period (the period in
  which it started) and the energy of the session so far are added up. Once they reach the limit the session is
  stopped: a `RemoteStopTransaction` is queued with the actor `svc:session-rules`, once, unless the rule says
  `stop_running = false`. The rules of the org of the session apply, also when its charge station has moved to
  another org since.
* **A session that runs too long.** A job (`session-rules-time-limits`, every `time_limit_interval`, on one
  replica at a time) goes over the sessions that run. Only a session whose connector reports `Charging` is warned
  or stopped: a car that is idle (`SuspendedEV`, `SuspendedEVSE`), a session that is `Finishing` and a connector
  that has reported no status are left alone until the next pass. A session is warned `warn_before_s` before its
  limit (when the rule has it) and stopped when it reaches it: a `RemoteStopTransaction` is queued with the actor
  `svc:session-rules`, once. The duration of a session is the time since it started; with `count_idle = false`
  the time that it has been idle since it last charged (see [the idle time of a
  transaction](#the-idle-time-of-a-transaction)) is taken off. The rules of the org of the session apply: when
  its charge station has moved to another org since, the location of the charge station is no longer one of that
  org, and only the org rule applies. Only OCPP 1.6 charge stations report the status of their connectors, so
  OCPP 2.0.1 sessions are not held to the time limits yet (and the stop of a 2.0.1 session would only be
  recorded, not sent).
* **Dry run.** A rule with `dry_run` refuses and stops nothing: it records what it would have done.

Every trigger is recorded once, and an event `session.rule_triggered` is stored with it in the same database
transaction: a refusal once for each token, period and rule, a warning and a stop once for each session and rule
(and each once more when the rule is switched from dry run to enforcement). A session that is first seen over its
time limit gets its warning with its stop. The events are kept for `event_retention`: a job
(`session-rules-purge`) deletes the older ones once a day. The state of a tenant (a suspension, its billing)
never refuses or stops a session: only the rules of the org do. With Firestore storage there are no session
rules. OCPP 2.0.1 sessions are recorded under their token group, but not held to the limits yet.

The `session.rule_triggered` event (subject `cpms.session.rule_triggered.<org_id>`, resource
`urn:cpms:<org_id>:session_rule/<rule_id>`), in the org of the rule:

| Field            | Description |
|------------------|-------------|
| `rule_id`, `org_id`, `kind` | The rule, its org and its kind (`energy_limit` or `time_limit`) |
| `stage`, `dry_run` | `reject` for a refused authorization, `warn` for a session that comes close to its time limit, `stop` for a session that was asked to stop; `dry_run` when the rule only recorded it |
| `station_key`, `station_id`, `connector_id` | The charge station and the connector, when it is known |
| `transaction_id` | The id that the transaction of a warned or stopped session is stored with |
| `token_uid` | The token in clear |
| `location_id` | Time limits: the location of the charge station, when it is one of the org of the session |
| `consumed_wh`, `limit_wh` | Energy limits: the energy that counts against the limit (for a stop with the energy of the session so far) and the limit, in Wh |
| `period_start`, `period_end` | Energy limits: the period, in UTC |
| `budget_mode`, `token_group_id` | Energy limits: `per_token` or `shared`, and the token group of a shared budget |
| `elapsed_s`, `limit_s` | Time limits: how long the session has run (without its idle time when the rule does not count it) and the limit, in seconds |
| `occurred_at`    | When the rule was triggered |

The command that stops a session is recorded with the trigger, not in the event: its `command.completed` event
tells how the charge station answered.

```toml
[session_rules]
enabled = true
fail_closed = false
stop_command_ttl = "1h"
time_limit_interval = "1m"
event_retention = "8760h"
```

### Root certificate provider

There are several implementations of RootCertProvider:
* [`opcp`](#opcp-root-certificate-provider) - root certificates are retrieved from a root certificate pool using the Open Plug&Charge Protocol (OPCP)
* [`file`](#file-root-certificate-provider) - root certificates are retrieved from a file

#### OPCP root certificate provider

| Key  | Type                                  | Description                                                       |
|------|---------------------------------------|-------------------------------------------------------------------|
| url  | string                                | Base URL for OPCP service that provides the root certificate pool |
| ttl  | string                                | Time before cached values are discarded, e.g. "1h"                |
| auth | [HttpAuthService](#http-auth-service) | Configures how to authenticate with the OPCP service              |

#### File root certificate provider

| Key   | Type             | Description                                |
|-------|------------------|--------------------------------------------|
| files | array of strings | List of files containing root certificates |

### Http auth service

There are several implementation of HttpAuthService:
* [`env_token`](#environment-token-auth-service) - token is read from an environment variable
* [`fixed_token`](#fixed-token-auth-service) - token is read from the configuration
* [`oauth2_token`](#oauth2-token-auth-service) - token is retrieved using OAuth2 client credentials grant
* [`hubject_test_token`](#hubject-test-token-auth-service) - token is scraped from the Hubject test environment authorization page

#### Environment token auth service

| Key      | Type   | Description                                          |
|----------|--------|------------------------------------------------------|
| variable | string | Name of the environment variable                     |

#### Fixed token auth service

| Key   | Type   | Description     |
|-------|--------|-----------------|
| token | string | The token value |

#### OAuth2 token auth service

| Key                   | Type   | Description                                                                                    |
|-----------------------|--------|------------------------------------------------------------------------------------------------|
| url                   | string | The URL of the OAuth2 Authorization Server token endpoint                                      |
| client_id             | string | The client id to use in the client credentials grant                                           |
| client_secret         | string | The client secret to use in the client credentials grant                                       |
| client_secret_env_var | string | The environment variable to read the client secret from to use in the client credentials grant |

#### Hubject test token auth service

| Key | Type   | Description                                            |
|-----|--------|--------------------------------------------------------|
| url | string | URL of the Hubject test environment authorization page |
| ttl | string | The duration for which the token is valid, e.g. "1h"   |

### Local source

There are two different local source implementations:
* [`file`](#file-local-source) - data is read from a file
* [`google_cloud_secret`](#google-cloud-secret-local-source) - data is read from a google cloud secret

#### File local source

The value is a file to be read from the operating system.

#### Google cloud secret local source

The value is the name of a secret to be read from google cloud secrets. The name must be of the form:

```
projects/<project-number>/secrets/<secret-name>/[latest|<version>]
```

## Example configuration

```toml
[api]
addr = ":9410"

[transport]
type = "nats"

[nats]
urls = ["nats://nats:4222"]

[observability]
otel_collector_addr = "otel-collector:4317"

[storage]
type = "firestore"
firestore.project_id = "*detect-project-id*"

[contract_cert_validator]
type = "ocsp"

[contract_cert_validator.ocsp.root_certs]
type = "opcp"
opcp.url = "https://open.plugncharge-test.hubject.com/mo/cacerts/ISO15118-2"
opcp.auth.type = "env_token"
opcp.auth.env_token.variable = "HUBJECT_TOKEN"

[contract_cert_provider]
type = "opcp"
opcp.url = "https://open.plugncharge-test.hubject.com"
opcp.auth.type = "env_token"
opcp.auth.env_token.variable = "HUBJECT_TOKEN"

[charge_station_cert_provider]
type = "opcp"
opcp.url = "https://open.plugncharge-test.hubject.com"
opcp.auth.type = "env_token"
opcp.auth.env_token.variable = "HUBJECT_TOKEN"
```
