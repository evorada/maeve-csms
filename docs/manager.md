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
administration API (`/api/openapi.json`), all without authentication. It also serves the
control plane (`/_control/v1`, specified in
[`controlplane-spec.yaml`](../manager/controlplane/controlplane-spec.yaml)), through
which the platform creates, updates, suspends and resumes tenants, reads the domain
events of its orgs again (`GET /_control/v1/events`), lists what a tenant owns
(`GET /_control/v1/tenants/{orgId}/inventory?type=station|connector|location|token`,
which also needs the permission `cpms.station.read` and, like the events, a token that
reaches the org), reads the usage facts of a tenant for a UTC day
(`GET /_control/v1/tenants/{orgId}/usage?meter=cpms.active_connectors&date=YYYY-MM-DD`,
see [the usage facts](../manager/config/README.md#the-usage-facts)) and transfers a
charge station to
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
are at `http://localhost:9412/adminui`. OCPI has its own listener (`[ocpi] addr`).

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
