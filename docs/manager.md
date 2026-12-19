# Manager

The manager is stateless and implements the core logic for processing OCPP messages. 

Messages are received from the gateway using a transport (currently only MQTT 5) and are 
then routed to a handler that will process that message. If the incoming message was an 
OCPP call then an OCPP call result will be emitted.

The CSMS may also emit messages in order to manage the charge stations.

The manager is configured using a TOML file. This configuration is defined in the
[config](../manager/config) package which also documents the available options.

There is an administration API that allows the CSMS to be configured. This is defined in 
the [api](../manager/api) package with [API documentation](../manager/api/API.md).

Support for OCPI is provided by the [ocpi](../manager/ocpi) package.

The administration API and everything else that the manager serves over HTTP are on two
separate listeners. The API listener (`[api] addr`, port 9410 in the local setup) serves
only the administration API below `/api/v0`, and every request to it needs a token (see
[API authentication](../manager/config/README.md#api-authentication)); it is the one that
may be reachable from outside. The internal listener (`[api] internal_addr`, port 9412)
must only be reachable from inside the deployment: it serves the lookups of the gateway
(`/_internal/v1`, see the [internal API](../manager/internalapi/README.md)), the health
check (`/health`), the Prometheus metrics (`/metrics`) and the OpenAPI document of the
administration API (`/api/openapi.json`). With `[api.internal_tls]` the listener speaks
TLS and the lookups of the gateway need its client certificate (see
[internal TLS](#internal-tls-between-the-gateway-and-the-manager)), which multi-tenant
mode requires; the health check, the metrics and the OpenAPI document never need
authentication. It also serves the
control plane (`/_control/v1`, specified in
[`controlplane-spec.yaml`](../manager/controlplane/controlplane-spec.yaml)), through
which the platform creates, updates, suspends, cancels and resumes tenants, reads the domain
events of its orgs again (`GET /_control/v1/events`), lists what a tenant owns
(`GET /_control/v1/tenants/{orgId}/inventory?type=station|connector|location|token`,
which also needs the permission `cpms.station.read` and, like the events, a token that
reaches the org), reads the usage facts of a tenant for a UTC day
(`GET /_control/v1/tenants/{orgId}/usage?meter=cpms.active_connectors&date=YYYY-MM-DD`,
see [the usage facts](../manager/config/README.md#the-usage-facts)), asks for an export
of the data of a tenant (`POST /_control/v1/tenants/{orgId}:export`, answered with a job
that `GET /_control/v1/tenants/{orgId}/jobs/{jobId}` follows to the URL of the file; an
export with the identifiers of tokens unmasked also needs the permission
`cpms.message_log.read_sensitive`, see
[the export of the data of a tenant](../manager/config/README.md#the-export-of-the-data-of-a-tenant)),
asks for the legal archive of a cancelled tenant
(`POST /_control/v1/tenants/{orgId}:archive`, answered with a job of the same kind, see
[the legal archive of a tenant](../manager/config/README.md#the-legal-archive-of-a-tenant)),
asks for the purge of a cancelled tenant whose legal archive is complete
(`DELETE /_control/v1/tenants/{orgId}?mode=purge`, answered with a job of the same kind:
it deletes every row of the org and cannot be undone, and the charge stations of the org
are refused from the moment it starts, see
[the purge of a tenant](../manager/config/README.md#the-purge-of-a-tenant))
and transfers a charge station to
another org (`POST /_control/v1/resources/{urn}:transfer`, which also needs the
permission `cpms.station.write`): the only part of the
listener that needs a token, and the token must be one of a platform service (subject
`svc:...`) with the permission `cpms.tenant.manage`. A transfer leaves the sessions of
the charge station with the org that owned it when they started: their events go to that
org, also for a session that still runs, and the administration API shows the
transactions and the meter values of the charge station only to a caller that reaches
their org. The legacy pages `/transactions` (the transactions of every
organization) and `/adminui` (registers charge stations and tokens) are off by default;
`enable_transactions_page` and `enable_admin_ui` in `[api]` serve them on the internal
listener, for local development only. The local `docker-compose.yml` publishes the
internal listener on `127.0.0.1:9412`, so with `enable_admin_ui = true` the admin pages
are at `http://localhost:9412/adminui`. OCPI has its own listener (`[ocpi] addr`), and
so have the file endpoints of the charge stations (`[files] http_addr`, port 9413 by
default, see [the file endpoints](#the-file-endpoints)). The FTP server of the files is a
process of its own (`manager ftp`, see [the FTP ingress](#the-ftp-ingress)).

The structure of the manager source code is:
```
manager/
├─ adminui/       Administration UI
├─ api/           Administration API
├─ cmd/           Executable commands
├─ config/        Configuration management and dependency injection 
├─ handlers/      Common implementations for handling OCPP messages
│  ├─ has2be/     Handlers for the Has2Be OCPP 1.6 extension messages 
│  ├─ ocpp16/     Handlers for OCPP 1.6 messages
│  ├─ ocpp201/    Handlers for OCPP 2.0.1 messages
├─ ocpi/          OCPI API
├─ ocpp/          Common types for OCPP messages
│  ├─ has2be/     Types representing the Has2Be OCPP 1.6 extension messages
│  ├─ ocpp16/     Types representing OCPP 1.6 messages
│  ├─ ocpp201/    Types representing OCPP 2.0.1 messages
├─ schemas/       Support for schema validation
│  ├─ has2be/     JSON schema files for the Has2Be OCPP 1.6 extension messages
│  ├─ ocpp16/     JSON schema files for the OCPP 1.6 messages
│  ├─ ocpp201/    JSON schema files for the OCPP 2.0.1 messages
├─ server/        Support for providing HTTP-based endpoints
├─ services/      Pluggable implementations used by handlers
├─ store/         Interface for interacting with the persistent store
│  ├─ firestore/  Persistent store implementation using Google Firestore
│  ├─ inmemory/   In-memory implementation of the persistent store (for testing) 
├─ sync/          Synchronize configuration to charge stations
├─ transport/     Interface for sending/receiving messages
│  ├─ mqtt/       Transport interface implemented using MQTT
```

The incoming message flow (for MQTT) is:
```
├─ [receiver](../manager/transport/mqtt/receiver.go)  Receives the call message from the gateway
│  ├─ [router](../manager/handlers/router.go)         Routes the message to the appropriate handler
│  │  ├─ handler                                      Provides the message specific behaviour
│  ├─ [emitter](../manager/transport/mqtt/emitter.go) Emits the response to the gateway
```

The outgoing message flow (for MQTT) is:
```
├─ [call maker](../manager/handlers/call_maker.go)    Encodes the message
│  ├─ [emitter](../manager/transport/mqtt/emitter.go) Emits the message to the gateway
```

## Internal TLS between the gateway and the manager

The lookups of the gateway on the internal listener (`/_internal/v1`) give the password
hashes, the trust anchors and the revoked certificates of the charge stations of every
tenant. With `[api.internal_tls]` (see
[the configuration](../manager/config/README.md#internal-tls)) the manager answers them
only over mutually authenticated TLS:

* The internal listener speaks TLS 1.2 or newer with the server certificate of
  `cert_file` and `key_file`.
* It asks every client for a certificate and verifies one that is given against the CAs
  of `client_ca_files`. A client without a certificate still gets the health check
  (`/health`), the metrics (`/metrics`), the OpenAPI document and, with a token of the
  platform, the control plane (`/_control/v1`): probes, the metrics scraper and the
  platform need no client certificate. A certificate that does not chain to these CAs
  fails the TLS handshake.
* Every path below `/_internal/v1` needs a verified client certificate whose identity is
  one of `gateway_client_names`: one of its URI SANs (e.g.
  `spiffe://example.org/maeve-gateway`), one of its DNS SANs or its common name, compared
  exactly. Anything else is answered with `403`
  `{"status":"Forbidden","error":"client certificate required"}`, and logged with the
  reason and the identity that the certificate claims. The identity that was let through
  is logged with the request and set as the attribute `client.identity` of the span of
  the request (the listener starts no spans of its own yet); nothing else of a
  certificate is logged.
* The gateway calls the manager at an `https://` address with its client certificate
  (`--manager-client-cert`, `--manager-client-key`) and checks the certificate of the
  manager against `--manager-ca-cert`, see [the gateway](gateway.md#calls-to-the-manager).

`[tenancy] mode = "multi"` does not start without `[api.internal_tls]`, unless the
`ENVIRONMENT` environment variable is `dev`: then it logs the warning `internal API is
unauthenticated (dev mode)` at every start. Single-tenant mode works with and without it.
The files are read when the manager starts; one that is missing or cannot be used stops
it.

**Renewal.** The manager and the gateway read their certificate and key again when they
change, checked at most once a minute when a connection is made, so a renewed
certificate is used without a restart. A pair that cannot be used (a key that does not
belong to the certificate, a file that is half written) is not taken: the last good pair
stays in use and a warning is logged, until the next check finds a pair that can be used.
The CAs (`client_ca_files`, `--manager-ca-cert`) are read at startup only: a new CA needs
a restart of the manager and the gateway (see the rotation below).

### Production setup

The deployment provides the certificates; no service mesh is assumed. For example, on
Kubernetes with HashiCorp Vault, cert-manager and trust-manager (installed by the
platform, not by Maeve):

* **Internal CA.** A PKI secrets engine of Vault mounted at `pki-internal`, separate from
  the station PKI, with a role for the server certificate of the manager (DNS SANs of the
  service of the manager, extended key usage server authentication) and a role for the
  client certificate of the gateway (URI SAN `spiffe://example.org/maeve-gateway`,
  extended key usage client authentication).
* **Issuance.** A cert-manager `Issuer` of the type Vault (Kubernetes auth) and one
  `Certificate` each for the manager and the gateway, valid for 30 days and renewed at two
  thirds of their lifetime into Kubernetes Secrets that are mounted into the pods. The
  manager reads `cert_file` and `key_file` from its Secret, the gateway
  `--manager-client-cert` and `--manager-client-key` from its own.
* **Trust.** A trust-manager `Bundle` copies the CA certificate of `pki-internal` into a
  ConfigMap (e.g. `maeve-internal-ca`) in the namespaces of the manager and the gateway,
  mounted as `client_ca_files` of the manager and `--manager-ca-cert` of the gateway.
* **CA rotation.** Add the new CA to the bundle and restart the manager and the gateway
  so that they read it; then switch the issuer to the new CA; remove the old CA from the
  bundle (and restart again) once the longest certificate that it issued has ended.
* **Network.** NetworkPolicies still let only the gateway, the platform and the
  monitoring reach the internal port.

```toml
[api]
internal_addr = ":9412"

[api.internal_tls]
cert_file = "/etc/maeve/internal-tls/tls.crt"
key_file = "/etc/maeve/internal-tls/tls.key"
client_ca_files = ["/etc/maeve/internal-ca/ca.crt"]
gateway_client_names = ["spiffe://example.org/maeve-gateway"]
```

Probes that call `/health` on the internal port speak HTTPS (an HTTP GET probe with
`scheme: HTTPS` does not verify the certificate), and so do the metrics scraper and the
platform, which check the certificate of the manager against the internal CA.

### Local setup

`make internal-certs` in `config/certificates` makes a local internal CA
(`internal-ca.pem`), the server certificate of the manager (`manager-internal.pem`, for
`manager`, `localhost` and `127.0.0.1`) and the client certificate of the gateway
(`gateway-client.pem`, URI SAN and common name `spiffe://maeve.local/gateway`), each
with its key. The plain `make` of the getting-started steps does not make them, and the
docker-compose files keep the internal listener on plain HTTP. To run the multi-tenant
example `config/manager/config-multitenant.toml` with internal TLS, uncomment its
`[api.internal_tls]` section and start the gateway with:

```shell
--manager-api-addr https://manager:9412
--manager-client-cert /certificates/gateway-client.pem
--manager-client-key /certificates/gateway-client.key
--manager-ca-cert /certificates/internal-ca.pem
```

A health check of the manager then needs HTTPS too, e.g.
`curl -s --fail --cacert /certificates/internal-ca.pem https://localhost:9412/health`.

## The keys of the station PKI in Vault

The CAs of the station PKI (the issuing CAs of the platform and the intermediate CAs of
the tenants) sign with keys that the manager does not store. When the manager is
configured with `[vault]`, the keys are in the Transit engine of HashiCorp Vault and
never leave it: the manager stores a reference to each key
(`vault-transit://transit/station-issuing-g1?version=1`) and asks Vault for every
signature. The settings, and how the manager behaves when Vault cannot be reached, are
described with [the configuration](../manager/config/README.md#the-keys-of-the-station-pki).

Vault needs a Transit secrets engine, the Kubernetes auth method with a role for the
service account of the manager, and a policy for that role:

```hcl
# the keys of the tenant CAs: the manager creates them and signs with them
path "transit/keys/station-tenant-*" {
  capabilities = ["create", "read", "update"]
}
path "transit/sign/station-tenant-*" {
  capabilities = ["update"]
}

# the keys of the issuing CAs of the platform: the manager only signs with them
path "transit/keys/station-issuing-*" {
  capabilities = ["read"]
}
path "transit/sign/station-issuing-*" {
  capabilities = ["update"]
}
```

The names in the policy follow the configuration and are yours to choose:

* `transit` is where the Transit engine is mounted (`[pki] transit_mount`).
* `station-tenant-` is what the names of the keys of the tenant CAs start with
  (`[pki] tenant_key_prefix`). When the prefix is configured differently, the policy
  names that prefix.
* `station-issuing-` is how the keys of the issuing CAs are named in this example. The
  manager never chooses that name: it takes it from the key reference that is stored
  with an issuing CA, so the policy names whatever the keys of your issuing CAs are
  called.

The manager creates a key again under a name that exists when it is asked for the key of
that name a second time, which changes nothing in Vault and needs `update` besides
`create`. With this policy the manager can never export, back up or delete a key, and it
creates its keys so that nobody can (`exportable` and `allow_plaintext_backup` are
`false`). Whoever creates the key of an issuing CA additionally needs `create` and
`update` on `transit/keys/station-issuing-*`; the manager does not.

For example, with the policy above in `station-pki.hcl` and the manager running as the
service account `maeve-manager`:

```shell
vault secrets enable transit
vault auth enable kubernetes
vault policy write station-pki station-pki.hcl
vault write auth/kubernetes/role/maeve-manager \
    bound_service_account_names=maeve-manager \
    bound_service_account_namespaces=<namespace of the manager> \
    token_policies=station-pki \
    token_ttl=1h
```

The role is the one that `[vault] kubernetes_role` names (`maeve-manager` by default),
at the auth method that `[vault] kubernetes_mount` names (`kubernetes` by default). The
manager renews the token of its login for as long as Vault allows and logs in again
before it ends, so a short `token_ttl` costs nothing. Vault records every signature in
its audit log when an audit device is enabled.

## The object store of the files

With `[files] enabled = true` the manager keeps the firmware images of the operators,
the diagnostics and log files of the charge stations and the exports of the data of the
tenants (see
[the export of the data of a tenant](../manager/config/README.md#the-export-of-the-data-of-a-tenant))
in a bucket of an S3 object store (MinIO), and what it knows about them in its PostgreSQL
storage. The settings and the
rules (who may use a file, how long it is kept) are described with
[the configuration](../manager/config/README.md#the-file-store). The manager only uses
what the infrastructure provides:

* **A bucket**, private (no anonymous access). The manager never creates one and does
  not start when the object store says that the bucket of `[files.s3] bucket` is not
  there.
* **An access key** for that bucket and nothing else. The calls of the manager need
  this policy (with `key_prefix = "prod/"` the second resource can be
  `arn:aws:s3:::maeve-files/prod/*`):

  ```json
  {
    "Version": "2012-10-17",
    "Statement": [
      {
        "Effect": "Allow",
        "Action": ["s3:ListBucket"],
        "Resource": ["arn:aws:s3:::maeve-files"]
      },
      {
        "Effect": "Allow",
        "Action": ["s3:GetObject", "s3:PutObject", "s3:DeleteObject", "s3:AbortMultipartUpload"],
        "Resource": ["arn:aws:s3:::maeve-files/*"]
      }
    ]
  }
  ```

  `s3:ListBucket` is what lets the manager ask whether the bucket is there, and what
  makes the object store answer "not found" instead of "access denied" for an object
  that does not exist.
* **Two ways to the object store**: `[files.s3] endpoint` is where the manager reaches
  it inside the deployment, `public_endpoint` where the charge stations and the
  operators do, because the pre-signed URLs that the manager hands out name that host.
  Both lead to the same bucket. A pre-signed URL is signed for its host: a proxy in
  front of the object store must pass the `Host` header and the path on unchanged.
* **Conditional writes**: the object store must honour `If-None-Match: *` on
  `PutObject` and `CompleteMultipartUpload`, which is how a file is written once.
  It must also keep the metadata of an object and return it on `HeadObject`, as every
  S3 object store does: the manager marks each object that it writes with a random
  value (`x-amz-meta-write`) and reads it back when a write ended with an error, to
  see whether the object arrived all the same.
* **The secrets** (the signing key of the file endpoints, the id and the secret of the
  access key), which never are in the configuration file. They are rendered into the
  pod as files (the defaults of `[files]` name `/vault/secrets/maeve-files-signing-key`,
  `/vault/secrets/maeve-files-s3-access-key-id` and
  `/vault/secrets/maeve-files-s3-secret-access-key`), given in environment variables,
  or read from a key/value engine (version 2) of the Vault of `[vault]`. For the last
  the policy of the manager in Vault needs, for a secret at `secret/maeve/files`:

  ```hcl
  path "secret/data/maeve/files" {
    capabilities = ["read"]
  }
  ```

  The manager reads the secrets when it starts and not again: a secret is rotated by
  changing it where it is kept and restarting the manager. With a reference to Vault
  the manager asks Vault at its start; with rendered files it does not. A Vault that
  does not give the secret does not keep the manager from starting: it starts without
  the file service, serves the charge stations, and tries again until the secret can
  be read.

A charge station that is told to download firmware, or to upload its diagnostics, gets a
URL that carries its own short-lived permission (a pre-signed URL, or a token of the file
endpoint of the manager). It never gets the access key, and the URL is for one file. The
same holds for the service of the platform that downloads an export.

An export holds the data of a tenant, with the identifiers of its tokens when it was
asked for unmasked. It is an object below `{key_prefix}{org id}/export/` and is deleted
after `[tenant_data] export_retention` (30 days by default). The manager needs nothing
more of the bucket for it than the policy above. Whoever can read the bucket can read the
exports: keep the bucket private and, where the object store can do it, encrypted at
rest.

### The file endpoints

With `[files] enabled = true` and `[files] http_addr` set (`":9413"` by default), the
manager has a third HTTP listener: the file endpoints, through which the charge stations
(and an operator whose upload or download goes through the manager) send and get the
content of files, `GET`/`HEAD {public_base_url}/d/{token}` and
`PUT`/`POST {public_base_url}/u/{token}`. The token in the path is the only credential.
What they answer is described with
[the configuration](../manager/config/README.md#the-file-store). The listener speaks
plain HTTP; the deployment puts an ingress in front of it that must:

* **serve the public host** of `[files] public_base_url` (e.g. `files.example.com`) on
  the internet, where the charge stations reach it, and send every request for it to
  `http_addr`. Nothing else of the manager needs to be on that host;
* **end TLS** with a certificate that the charge stations trust, for that host. Firmware
  and diagnostics travel over it, and the token in the path works like a password until
  it expires;
* **pass the path on unchanged**: `/d/{token}` and `/u/{token}` as the charge station sent
  them, without decoding or rewriting the token. A `public_base_url` with a path (e.g.
  `https://example.com/files`) needs an ingress that strips that path before the request
  reaches the manager;
* **allow request bodies** as large as the largest upload: `[files.max_upload_bytes]
  firmware` (512 MiB by default) for an operator that uploads through the manager
  (`operator_upload_mode = "endpoint"`), `station` (100 MiB) for the charge stations,
  plus 64 KiB for the parts of a multipart upload; and pass the `Range` and `If-Range`
  headers of a download on;
* **keep connections open long enough** for a large firmware image over a slow mobile
  link: read and send timeouts of minutes, not seconds (the manager itself has no
  timeout once the headers of a request have arrived);
* **keep the path out of its access log**, or the tokens end up there. The manager logs
  only the route (`/d/{token}`) of a request.

The listener is not authenticated and must not be the API listener or the internal
listener: it serves nothing but these two routes. It answers `503` with `Retry-After`
while the file service waits for a secret from Vault.

### The FTP ingress

Charge stations that can only use FTP or FTPS upload their diagnostics and logs, and
download firmware, through `manager ftp`: an FTP server in the same image, started with
other arguments. It is configured by `[files.ftp]` of the configuration file of the
manager, and what it accepts is described with
[the configuration](../manager/config/README.md#the-ftp-ingress). It is a workload of its
own, not a listener of the manager pods, because a passive data connection must reach the
process that holds its control connection: a Service that spreads connections over the
manager replicas breaks FTP, and HTTP ingresses do not carry it. The deployment needs:

* **One replica**, `strategy: Recreate`, the image of the manager, the arguments
  `ftp --config-file /config/config.toml`, and the same configuration file. The same
  secrets as the manager: the password of the database, the access key of the object
  store and the signing key of the file endpoints (the file service is made with all of
  `[files]`). `storage.type` must be `postgres`; `manager ftp` never runs migrations, so
  the manager must have run them. Give the pod a `terminationGracePeriodSeconds` of 30 or
  more: on `SIGTERM` it takes no new connection and waits 20 seconds for the transfers
  that run.
* **A LoadBalancer Service** with `externalTrafficPolicy: Local`, TCP port 21 to
  `listen_addr` and every port of the passive range (`passive_port_start` to
  `passive_port_end`, 30000 to 30049 by default, each to the same port on the pod: the
  replies announce the port the pod listens on), and port 990 to `implicit_tls_addr`
  when it is set. `Local` keeps the address of the charge station: the passive data
  connections must come from the address of the control connection, and the failed
  logins are counted per address. The image runs as a user that cannot open a port
  below 1024: either set `listen_addr = ":2121"` (and `implicit_tls_addr = ":9990"`) and
  map the ports 21 and 990 of the Service to them, or allow the pod those ports with the
  sysctl `net.ipv4.ip_unprivileged_port_start`.
* **The public name and address.** `public_host_name` (e.g. `ftp.example.com`) is the
  DNS name of the address of the load balancer, and `public_ip` that address, which the
  `PASV` replies announce (`EPSV` replies name only the port). Without `public_ip`,
  `manager ftp` looks the name up when it starts and does not start when it has no IPv4
  address.
* **A certificate** for `public_host_name` (e.g. from cert-manager), whose secret is
  mounted at `/tls` (`tls.crt` and `tls.key`, the defaults of `tls_cert_file` and
  `tls_key_file`). A renewed certificate is picked up within a minute, without a
  restart. Not needed with `tls_mode = "disabled"`.
* **A network policy**: from anywhere to port 21, the passive range (and 990); to
  `health_addr` (`:9414` by default) only from the kubelet and the monitoring; from the
  pod to PostgreSQL, to the object store (`[files.s3] endpoint`), to Vault when a secret
  or the login is there, and to DNS. Nothing else of the cluster needs to reach it.
* **Probes**: a readiness probe on `GET /health` at `health_addr`, which answers `503`
  while the file service is not ready (a secret of Vault is missing) or the database or
  the bucket does not answer. A liveness probe should not use `/health`: the process
  answers new connections with `421` while the file service is not ready and recovers by
  itself. `/metrics` has the metrics `maeve_ftp_*` for Prometheus.

Plain FTP is accepted with `tls_mode = "optional"` (the default): the credential and the
file then travel in the clear, which the one-time credential limits to one transfer of
one file. `ftps://` URLs are explicit FTPS on the port of the URL (21 by default); a
charge station that takes `ftps://` as implicit FTPS on port 990 needs
`implicit_tls_addr = ":990"`. Charge stations behind one NAT address share the count of
failed logins (`max_failed_logins_per_minute`). More than one replica needs one public
address and one host name per replica; that is not built.

## The object store of the legal archive

With `[legal_archive] enabled = true` the manager writes what has to be kept of a
cancelled tenant (its CDRs with their sessions and tariff versions) into a bucket with an
object lock, when the platform asks for it. What is written, and when, is described with
[the configuration](../manager/config/README.md#the-legal-archive-of-a-tenant). The
manager only writes there: it cannot change or delete what it wrote, and it has no call,
no job and no setting that does. The order is always: the platform cancels the tenant
(`POST /_control/v1/tenants/{orgId}:cancel`), then asks for the archive
(`POST /_control/v1/tenants/{orgId}:archive`), and only when that job has succeeded for
the purge of the tenant (`DELETE /_control/v1/tenants/{orgId}?mode=purge`), which deletes
the data of the tenant in the database and the file store and never touches the archive.
Before it asks for the purge the platform checks that it has handed the tenant its export
if it wants one, that no session of the tenant is still charging and that no other org
refers to what the tenant owns; the manager checks the status, the archive, an export or
archive in progress, the sessions and the references again and refuses with a code (see [the purge of a tenant](../manager/config/README.md#the-purge-of-a-tenant)).

The infrastructure provides:

* **A bucket of its own**, not the bucket of the files: the file store deletes what its
  retention says, and a default retention would lock every file of it. The manager does
  not start with a `[legal_archive.s3]` that names the bucket of `[files.s3]`. The bucket
  needs

  * an **object lock**, which a bucket only gets when it is created (it cannot be added
    to a bucket that exists). An object lock turns on the keeping of versions;
  * a **default retention with the mode `GOVERNANCE`**. Its length does not matter to the
    manager, which gives every object its own date; it holds for what anybody else
    writes into the bucket;
  * a **default encryption** (SSE-S3 or SSE-KMS).

  With MinIO, for example:

  ```shell
  mc mb --with-lock local/maeve-legal-archive
  mc retention set --default GOVERNANCE 3650d local/maeve-legal-archive
  mc encrypt set sse-s3 local/maeve-legal-archive
  ```

  The manager never creates the bucket and never changes these settings. It asks for
  them each time it is about to write an archive, and once when it starts (for the log):
  a bucket that is not set up like this fails the archive with
  `archive_bucket_not_compliant` and nothing is written. It does not keep the manager
  from starting.

* **An access key for the manager alone** that can ask the bucket how it is set up and
  write objects with a retention, and nothing else (a policy of the object store, named
  `legal-archive-writer` here):

  ```json
  {
    "Version": "2012-10-17",
    "Statement": [
      {
        "Effect": "Allow",
        "Action": ["s3:ListBucket", "s3:GetBucketObjectLockConfiguration", "s3:GetEncryptionConfiguration"],
        "Resource": ["arn:aws:s3:::maeve-legal-archive"]
      },
      {
        "Effect": "Allow",
        "Action": ["s3:PutObject", "s3:PutObjectRetention", "s3:GetObject", "s3:AbortMultipartUpload"],
        "Resource": ["arn:aws:s3:::maeve-legal-archive/*"]
      }
    ]
  }
  ```

  `s3:PutObjectRetention` is what lets a write carry its retention. `s3:GetObject` is
  for the question whether a write that ended with an error has arrived after all, as
  when its answer got lost (the manager asks for the head of that one object, never for
  its content). `s3:AbortMultipartUpload`
  drops the parts of an upload that failed, which never were an object.

  The key **must not have** `s3:DeleteObject`, `s3:DeleteObjectVersion` or
  `s3:BypassGovernanceRetention`, and none of the actions that change the bucket
  (`s3:PutBucketObjectLockConfiguration`, `s3:PutEncryptionConfiguration`,
  `s3:PutBucketVersioning`, `s3:DeleteBucket`, `s3:PutLifecycleConfiguration`). The
  manager sends none of these requests; without the permissions it could not, whatever
  went wrong in it. With this policy a version of an archive cannot be removed with the
  key of the manager, with or without the header that lifts a `GOVERNANCE` retention,
  and the bucket cannot be changed (the integration tests of the manager show it for
  MinIO).

  What the key still could do, and the manager never does: make the retention of an
  object longer, which every object store allows to whoever has
  `s3:PutObjectRetention`. MinIO (the version of the integration tests) also lets such
  a key make a retention shorter when the request carries the header that lifts a
  `GOVERNANCE` retention, although the key has no `s3:BypassGovernanceRetention`; AWS S3
  asks for that permission. Even then the key deletes nothing. Keep it where the other
  secrets of the manager are, give it to nothing else, and give no key that can delete
  in this bucket to anything that runs unattended (a lifecycle rule that expires
  versions is such a thing too).

  The key is configured as the one of the file store is: `access_key_id` and
  `secret_access_key` of `[legal_archive.s3]` are references (`file:`, `env:` or
  `vault-kv://`), never values. A key that cannot be read when the manager starts does
  not keep it from starting: it serves the charge stations and tries again, and an
  archive that is asked for meanwhile waits.

* **Somebody who can read the archive.** The manager hands out no URL to an archive and
  never reads one. An auditor reads the objects from the bucket with a key of their own
  (`s3:GetObject`, `s3:ListBucket`). The job of an archive names the key of its
  manifest, and the manifest the files beside it with their SHA-256.

**Correcting an archive** is a break-glass act of a platform administrator outside the
manager: with the mode `GOVERNANCE` a principal that has `s3:BypassGovernanceRetention`
and `s3:DeleteObjectVersion` (a second policy, `legal-archive-breakglass`, with
`s3:GetObjectRetention`, `s3:PutObjectRetention` and `s3:DeleteObject` beside them) can
remove a version before its retention ends, for example when personal data has to be
erased by order, or when an archive was written for the wrong tenant. Give that policy
to no key that a service holds: issue its key to a person, on request and with a reason,
and keep the audit log of the object store for the requests that carry the header
`x-amz-bypass-governance-retention` at least as long as the archives. The manager does
not learn of a correction: the job of the archive still names its manifest.

Objects under a prefix `.../attempt-{n}/` that no succeeded job names are what an
attempt left behind that did not finish. They are locked like the others and hold
nothing that the archive of the job does not hold.

## Setting up an issuing CA

The manager creates and renews the CAs of the tenants by itself, as
[the configuration](../manager/config/README.md#the-cas-of-the-tenants) describes. What
it signs them with, the issuing CA of the platform, is set up by hand: a root that is
kept offline signs its certificate. The key of the root never comes near the manager,
and the key of the issuing CA never leaves the key backend. The commands are those of
`manager pki` ([the pki commands](../manager/config/README.md#the-pki-commands)); they
read the config file of the manager and need its database.

1. **Create the key and the certificate request.** The key is created in the key backend
   under the name that you give it, and the request is signed with it:

   ```shell
   manager pki issuing-ca create-csr --config-file /config/config.toml \
       --name station-issuing-g2 \
       --subject "CN=Station Issuing CA G2,O=Example" \
       --out issuing-g2.csr
   ```

   The command prints the key reference of the new key, for example
   `vault-transit://transit/station-issuing-g2?version=1`. With keys in Vault it has to
   create a Transit key, which the policy of the manager above does not allow for the
   keys of the issuing CAs. Run this one command with a config file whose
   `[vault] kubernetes_role` names a role for the ceremony, with a policy like this one:

   ```hcl
   path "transit/keys/station-issuing-*" {
     capabilities = ["create", "read", "update"]
   }
   path "transit/sign/station-issuing-*" {
     capabilities = ["update"]
   }
   ```

2. **Sign the request with the root**, wherever the root is kept. The certificate must
   be the one of a CA that allows one CA below it: basic constraints `CA:true` with a
   path length of 1 (or none), key usage `keyCertSign` and `cRLSign`. When it names
   extended key usages, client authentication must be one of them. With OpenSSL, for
   example:

   ```shell
   cat > issuing-ca.ext <<'END'
   basicConstraints = critical, CA:true, pathlen:1
   keyUsage = critical, keyCertSign, cRLSign
   subjectKeyIdentifier = hash
   authorityKeyIdentifier = keyid
   END
   openssl x509 -req -in issuing-g2.csr -CA root.pem -CAkey root-key.pem \
       -CAcreateserial -days 3650 -sha256 -extfile issuing-ca.ext -out issuing-g2.pem
   ```

3. **Store the certificate**, with the certificate of the root and the key reference of
   step 1. The command checks all of it before anything is stored: that the root signed
   the certificate, that both are valid now, that it is a CA with these constraints, and
   that the key reference gives the key of the certificate and the manager can sign
   with it.

   ```shell
   manager pki issuing-ca import --config-file /config/config.toml \
       --cert issuing-g2.pem --root root.pem \
       --key-ref "vault-transit://transit/station-issuing-g2?version=1"
   ```

4. **Activate it**, now or later (`import --activate` does both):

   ```shell
   manager pki issuing-ca list --config-file /config/config.toml
   manager pki issuing-ca activate --config-file /config/config.toml --id <id>
   ```

   From then on it signs the CAs of the tenants. When another issuing CA was active
   before, the manager renews the CAs that it signed under the new one within the next
   hours (job `pki-rotate`, up to 500 in a run); the CAs that they replace stay trusted
   until they end, and no certificate of a charge station stops working.

Plan the next issuing CA in time: no tenant CA is created under an issuing CA that ends
within the validity of the certificate of a charge station
(`[charge_station_cert_provider.tenant_local] validity`, a year by default), and a tenant
CA never outlives the issuing CA that signed it.

**Signing the certificates of the charge stations.** Once an issuing CA is active, the
[`tenant_local` provider](../manager/config/README.md#tenant-local-charge-station-certificate-provider)
signs the certificate that a charge station asks for with the CA of its tenant, and
records it. A certificate of a charge station is revoked through the API
(`POST /api/v0/cs/{csId}/issued-certificates/{serialNumber}/revoke`, see
[the certificates of the charge stations](../manager/config/README.md#the-certificates-of-the-charge-stations)).
An OCPP 1.6 charge station asks with a `SignCertificate` call of the OCPP 1.6 security
extension, and gets its certificate in a `CertificateSigned` command of the command
queue, or with the Plug & Charge `DataTransfer` messages: see
[the certificate messages of OCPP 1.6](../manager/config/README.md#the-certificate-messages-of-ocpp-16).

**Revoking.** `manager pki issuing-ca revoke --id <id>` says what a revocation would
touch, and does it with `--yes`: the issuing CA and every tenant CA that it signed are
revoked, the certificates that these CAs signed for charge stations are refused from
then on, and the tenants get new CAs under the active issuing CA. Activate the successor
first: while no issuing CA is active no tenant gets a CA, and the command ends with an
error that says so after it recorded the revocations.
`manager pki tenant-ca revoke --org-id <org id> --anchor-id <id> --reason <text>` does
the same for one CA of one tenant.

**Development.** `manager pki dev-bootstrap --dir <directory>` does all of the above in
one step with a root that it makes itself, for a manager with `ENVIRONMENT=dev` and
`[pki] key_backend = "file"`. It writes `root.pem`, `root-key.pem` and `issuing-ca.pem`
to the directory.
