# Gateway

The gateway component is stateful and is responsible for accepting connections from charge stations and proxying
OCPP messages to/from the stateless backend via a message broker: NATS (the default) or an MQTT broker.

The core logic of the gateway is implemented by the [Pipe](../gateway/pipe/pipe.go) type. The pipe has four main 
go channels:
1. `ChargeStationRx` - receives messages from the charge station
2. `ChargeStationTx` - transmits messages to the charge station
3. `CSMSRx` - receives messages from the CSMS manager
4. `CSMSTx` - transmits messages to the CSMS manager

![Diagram showing the gateway reading from a websocket connected to the charge station sending it to the MQTT broker in topic via the Pipe whilst subscribing to the MQTT broker out topic and writing it to the charge station websocket via the pipe](assets/gateway.png)

The Pipe implements a small state machine. The state machine has 3 states:
1. `Waiting` - no OCPP call is in progress, a call will be accepted from the charge station or the CSMS manager.
Calls from the charge station are prioritized (as the charge station will be expecting a response).
2. `ChargeStationCall` - an OCPP call initiated by the charge station is in progress, any calls from the CSMS
manager will be buffered waiting for the call response for the ongoing call.
3. `CSMSCall` - on OCPP call initiated by the CSMS manager is in progress, will wait for a response from the
charge station.

Both the call states have an associated time-out that returns them to the `Waiting` state. However, any late
arriving response from the charge station will be forwarded to the CSMS manager and any late arriving response
from the CSMS manager will be forwarded to the charge station as long as another call has not occurred.

The `Pipe` works in terms of the [GatewayMessage](../gateway/pipe/message.go) type which is an amalgamation of the
OCPP call, call result and call error messages. The Pipe caches CSMS originated calls and merges these with the 
call result or call error received from the charge station before sending them on to the CSMS manager. This is 
needed as the CSMS manager is stateless and has no knowledge of the context of a call result. 

The [WebsocketHandler](../gateway/server/ws.go) establishes the websocket connection and implements the interfaces 
between the various `Pipe` channels and the websocket - converting between OCPP messages and gateway messages - 
on one side and the [transport](../gateway/transport/transport.go) on the other: it opens a session of the
transport for each charge station, which receives the outgoing (to the charge station) messages and publishes the
incoming (from the charge station) messages.

The charge station is named by its station key: `<org_key>.<cs-id>` in multi tenancy mode, the plain `<cs-id>` in
single tenancy mode. The manager must use the same transport (its `[transport] type`, see the
[manager configuration](../manager/config/README.md#transport-settings)).

## NATS transport (default)

`--transport nats`. All charge stations share one connection to NATS. There are individual subjects for each
charge station:
* `<prefix>.in.<ocpp-version>.<org>.<station>`
* `<prefix>.out.<ocpp-version>.<org>.<station>`

Where `<prefix>` is `--nats-subject-prefix` (defaults to `ocpp`), `<ocpp-version>` is `ocpp16` or `ocpp201`,
`<org>` is the org key of the station key (`_` for a key without one) and `<station>` is the station id, with every
byte outside `[A-Za-z0-9_~:@=+-]` written as `%XX`. The trace context travels in the W3C `traceparent` header.
The gateway waits until NATS has registered the subscription of a charge station before it reads from its
websocket; when that does not happen within 5 seconds, the websocket is closed.

| Flag                    | Default                 | Description                                             |
|-------------------------|-------------------------|---------------------------------------------------------|
| `--nats-url`            | `nats://127.0.0.1:4222` | Comma-separated list of NATS server URLs                |
| `--nats-creds`          |                         | File with the user JWT and nkey seed                    |
| `--nats-tls-ca`         |                         | File with the CA certificates of the NATS server        |
| `--nats-name`           | `maeve-gateway`         | Client name shown in NATS monitoring                    |
| `--nats-subject-prefix` | `ocpp`                  | First token of the subjects, as the manager's           |

## MQTT transport

`--transport mqtt`. Each charge station has a connection of its own to the MQTT broker, with the station key as
client id. There are individual MQTT topics for each charge station:
* `<prefix>/in/<ocpp-version>/<station key>`
* `<prefix>/out/<ocpp-version>/<station key>`

Where `<prefix>` is `--mqtt-prefix` (defaults to `cs`) and `<ocpp-version>` is the websocket subprotocol:
`ocpp1.6` or `ocpp2.0.1`. The broker is `--mqtt-addr` (defaults to `mqtt://127.0.0.1:1883`).

To run the docker-compose setup with MQTT: add a broker service (e.g. `eclipse-mosquitto:2` with the configuration
in [config/mosquitto](../config/mosquitto)), start the gateway with `--transport mqtt --mqtt-addr mqtt://mqtt:1883`
instead of `--nats-url`, and set `[transport] type = "mqtt"` and `mqtt.urls = ["mqtt://mqtt:1883"]` in the
manager configuration.

## Connection events, keepalive and shutdown

For every station websocket the gateway publishes connection events, so that the manager knows which stations are
connected:
* NATS: `<prefix>.conn.<org>.<station>` (tokens as above)
* MQTT: `<prefix>/conn/<station key>`, on the connection of the station

Each event is a JSON object: `type` (`connected`, `alive` or `disconnected`), `station_key`, `ocpp_version` (the
websocket subprotocol), `connection_id` (random 128-bit hex, one per websocket), `gateway_id`, `at` (gateway clock,
UTC), `remote_addr` (the address of the connection, or the first `X-Forwarded-For` entry when the connection comes
from a [trusted proxy](#tls-offload)), and on `disconnected` the websocket
`close_code` (-1 when the socket ended without one) and the `reason`: `closed`, `ping_timeout` or `gateway_shutdown`.
The events are best effort: when one cannot be published the gateway logs it, and the websocket and its OCPP messages
carry on.

The gateway pings every station every `--ws-ping-interval` and closes the websocket (1008) when the pong does not
arrive within `--ws-pong-timeout`. While the gateway itself has not read the station's messages yet (the CSMS has not
answered an earlier call), it waits for the pong again instead. An `alive` event is published every
`--conn-alive-interval` while the station answers.

On SIGINT or SIGTERM the gateway stops accepting connections, closes every station websocket with 1001 ("gateway
shutdown"), waits up to `--shutdown-timeout` for the `disconnected` events, then closes the transport. On Kubernetes
the pod's `terminationGracePeriodSeconds` must be longer than `--shutdown-timeout` (e.g. 30 s against 10 s).

| Flag                    | Default   | Description                                                               |
|-------------------------|-----------|---------------------------------------------------------------------------|
| `--gateway-id`          | host name | Id of the gateway in the events (the pod name on Kubernetes)              |
| `--ws-ping-interval`    | `30s`     | How often each station is pinged, `0` sends no pings                      |
| `--ws-pong-timeout`     | `10s`     | How long the gateway waits for a pong before it closes the websocket      |
| `--conn-alive-interval` | `2m`      | How often an `alive` event is published per websocket, `0` publishes none |
| `--shutdown-timeout`    | `10s`     | How long a shutdown waits for the websockets to close                     |

## Calls to the manager

The gateway looks up charge stations, certificates and the trust of the tenants on the internal listener of the
manager (its [internal API](../manager/internalapi/README.md) at `[api] internal_addr`), and records the connections
of charge stations that onboard. Every one of these calls goes through the same HTTP client, set up by these flags:

| Flag                        | Default                 | Description                                                                 |
|-----------------------------|-------------------------|-----------------------------------------------------------------------------|
| `--manager-api-addr`        | `http://127.0.0.1:9412` | The internal address of the manager, `https://` or `http://`                |
| `--manager-client-cert`     |                         | File with the PEM client certificate of the gateway, for `https://`         |
| `--manager-client-key`      |                         | File with the PEM key of the client certificate                             |
| `--manager-ca-cert`         |                         | File with the PEM CA certificates that issued the certificate of the manager; the CAs of the system when not set |
| `--manager-request-timeout` | `5s`                    | How long a request to the manager may take                                  |
| `--registry-cache-ttl`      | `10s`                   | How long the auth details of a charge station are kept, `0` asks every time |
| `--registry-negative-cache-ttl` | `2s`                | How long it is kept that the manager does not know a host or a station      |

**`https://`** (a manager with `[api.internal_tls]`, see
[internal TLS](manager.md#internal-tls-between-the-gateway-and-the-manager)): the gateway speaks TLS 1.2 or newer,
checks the certificate of the manager against `--manager-ca-cert` (or the CAs of the system) and presents its client
certificate. `--manager-client-cert` and `--manager-client-key` are required: the gateway does not start without them,
nor with files that cannot be read or a key that does not belong to the certificate. The manager answers the internal
API only to a certificate whose identity (URI SAN, DNS SAN or common name) is one of its `gateway_client_names`, e.g.
`spiffe://example.org/maeve-gateway`. The gateway reads the certificate and the key again when they change (checked at
most once a minute when it connects to the manager), so a renewed certificate is used without a restart; a pair that
cannot be used is not taken and the last good one stays, with a warning in the log. `--manager-ca-cert` is read at
startup only.

**`http://`**: no TLS and no client certificate, as before. The gateway logs a warning at startup, because it does not
know whether the manager runs in multi-tenant mode, where the internal API needs `https://`; a manager with
`[api.internal_tls]` refuses plain HTTP. The client certificate flags are not used with `http://`, and a second warning
says so when they are given.

## Charge station authentication

The authentication details for the charge station are read via the [manager](manager.md) API (its
[internal API](../manager/internalapi/README.md)): the security profile, the password hashes, and for a client
certificate the trust of the tenant of the station.

| Security profile | Transport | The charge station is admitted with                               |
|------------------|-----------|-------------------------------------------------------------------|
| `0`              | no TLS    | its password (HTTP basic auth)                                    |
| `1`              | TLS       | its password (HTTP basic auth)                                    |
| `2`              | TLS       | its client certificate, see [below](#client-certificates)         |

The gateway does not look at the status of a tenant: the charge stations of a suspended tenant connect as before.

### Client certificates

The TLS handshake of the gateway asks every charge station for a client certificate and does not verify its chain
(there is no pool of CAs that holds for every tenant). The handshake still proves that the charge station has the
private key of the certificate that it presents. A charge station with security profile `0` or `1` may present any
certificate or none: it is not looked at.

For a charge station with security profile `2` the gateway checks the certificate on every connection, against the
trust of the org that owns the station (`GET /_internal/v1/tenants/{orgId}/trust` of the manager). The certificate is
accepted when all of this holds:

1. It chains to a **trust anchor of the tenant**: an intermediate CA that the platform keeps for the tenant, or a CA
   certificate that the tenant uploaded. The anchors are the only roots. The certificates that the charge station
   sends after its own only help to build the chain; they never become roots, also not the CAs above the anchors,
   which every tenant shares. A certificate that was issued for one tenant is therefore not accepted for another one,
   also when the charge stations have the same id.
2. It is valid at the time of the connection, is for client authentication (an extended key usage with client
   authentication, or none), and is not a trust anchor itself.
3. It is **not revoked**. The manager lists the revoked certificates of the tenant by the SHA-256 fingerprint of the
   certificate that signed them and by their serial number.
4. Its **common name is the station id**, exactly as in the URL of the connection (`/ws/<cs-id>`): no other case, no
   spaces, and not the station key (`<org_key>.<cs-id>`).
5. Its organisation is one that the tenant accepts (`accepted_cert_org_names` of the tenant; an empty list means
   that the organisation is not checked). Without a list of a tenant, the names of `--org-name` apply.

A charge station that is not admitted gets `401 Unauthorized`. The reason is the attribute `auth.failure_reason` of
the span of the request, and is logged with the org and the station key (never the certificate):

| `auth.failure_reason`   | Meaning                                                                                |
|-------------------------|----------------------------------------------------------------------------------------|
| `no_client_certificate` | The charge station presented no certificate                                            |
| `no_trust_anchors`      | The tenant has no trust anchors (and, in single-tenant mode, `--tls-trust-cert` is not set) |
| `untrusted_chain`       | No chain to a trust anchor of the tenant, not valid at this time, or not for client authentication |
| `revoked`               | The certificate is revoked                                                             |
| `bad_common_name`       | The common name is not the station id                                                  |
| `bad_organization`      | The organisation is not an accepted one                                                |

When the manager cannot be asked for the trust of the tenant, the charge station gets `500 Internal Server Error`
and connects again later: a certificate is never accepted without the trust of the tenant.

The gateway keeps the trust of a tenant for `--trust-cache-ttl` (60 s). A revocation, a new trust anchor and a
removed one take effect for **new connections** within that time. A charge station that is connected stays
connected: close its connection (or wait for the next one) to enforce a revocation at once.

**Single-tenant mode.** The manager names no org key for a station. While the default org has no trust anchors in
the manager, the CA certificates of `--tls-trust-cert` are the roots, as before. The other rules are the same: the
common name must be the station id, and a certificate that is listed in the trust file itself is not a station
certificate. As soon as the default org has a trust anchor of its own, only its anchors count and the file is not
read any more. In multi-tenant mode the file is never used: a tenant without trust anchors accepts no certificate.

### TLS offload

A proxy (load balancer, ingress) can terminate TLS in front of the gateway and connect to the plain websocket port
(`--ws-addr`). The gateway then takes the TLS state of the charge station from the headers of the proxy. Whoever can
write these headers can claim to be any charge station with security profile `2`, so the gateway only reads them from
the networks that are named:

```
--trust-proxy --trusted-proxy-cidrs 10.0.0.0/8,fd00::/8
```

* Only the address of the connection decides (never a header). From every other address `X-Forwarded-Proto`,
  `X-Forwarded-For` and every `X-Client-Cert*` header are removed before the request is looked at, and the span of
  the request has `proxy.trusted=false`.
* `--trust-proxy` without `--trusted-proxy-cidrs` is an error at startup, and so is an entry that is not a network
  in CIDR notation (one address is `10.0.0.5/32`).
* The proxy must **remove** these headers from what the charge station sent and set its own. A header that arrives
  more than once is not read.

| Header                | Value                                                                                         |
|-----------------------|-----------------------------------------------------------------------------------------------|
| `X-Forwarded-Proto`   | `https` when the charge station connected with TLS                                            |
| `X-Forwarded-For`     | The address of the charge station (first entry), for the connection events                    |
| `X-Client-Cert`       | The client certificate of the charge station: one PEM `CERTIFICATE` block, URL-encoded (percent-encoding: a space is `%20`, not `+`). Empty when the charge station sent none |
| `X-Client-Cert-Chain` | Optional: the certificates that the charge station sent after its own, as PEM blocks, URL-encoded, at most 8 |

The proxy has to **ask for a client certificate without verifying it** against a CA of its own, and pass on what it
got: the gateway verifies the chain itself, against the trust of the tenant, exactly as for a TLS connection that it
terminates. What a proxy says about the chain (`X-Client-Cert-Chain-Verified`) is not read on this path. For example
nginx: `ssl_verify_client optional_no_ca;` with `proxy_set_header X-Client-Cert $ssl_client_escaped_cert;`. A proxy
that does not verify the chain still has to complete the TLS handshake with the charge station, which proves that the
charge station has the key of the certificate.

Without `X-Client-Cert` the older headers still work: with `X-Client-Cert-Present: true` and
`X-Client-Cert-Chain-Verified: true`, the certificate is looked up in the manager by `X-Client-Cert-Hash` (the
base64 encoded SHA-256 hash under which the manager keeps it, see `POST /api/v0/certificate`). That certificate goes
through the same checks as above. As only the certificate itself is known this way, the CA that issued it directly must be a
trust anchor of the tenant (or in `--tls-trust-cert` in single-tenant mode). A certificate that a CA of the tenant
issued and that was never uploaded to the manager cannot be found by its hash: use `X-Client-Cert` for those.

| Flag                    | Default | Description                                                                              |
|-------------------------|---------|------------------------------------------------------------------------------------------|
| `--tls-trust-cert`      |         | File with CA certificates (PEM) for client certificates. Single-tenant mode only, while the org has no trust anchors in the manager |
| `--org-name`            | `Thoughtworks` | Organisation names that are accepted in a client certificate when the tenant has no list of its own |
| `--trust-proxy`         | `false` | Read the TLS offload headers; needs `--trusted-proxy-cidrs`                              |
| `--trusted-proxy-cidrs` |         | Comma-separated networks of the proxies whose headers are read, e.g. `10.0.0.0/8,fd00::/8` |
| `--trust-cache-ttl`     | `60s`   | How long the trust anchors and revoked certificates of a tenant are kept, `0` asks the manager on every connection with a certificate |

### Router listener

An OCPP router can stand in front of the gateway: the charge station connects to the router, the router opens a
websocket to the gateway for it and passes the OCPP messages through. The gateway does not trust the router with the
decision: the router tells the gateway what the charge station presented, signed, and the gateway checks it against
the security profile and the trust of the tenant of the station as for a direct connection.

The router connects to a listener of its own, `--router-wss-addr`. Without that flag there is no router listener and
nothing changes. The listener speaks TLS 1.2 or newer with the certificate of the wss listener (`--tls-server-cert`,
`--tls-server-key`) and **requires a client certificate** that chains to a CA of `--router-ca-cert`. The identity of
that certificate must be one of `--router-client-names`, as the manager checks the gateway: a URI SAN, a DNS SAN or the
common name, compared exactly (e.g. `spiffe://example.org/ocpp-router`). A certificate of another CA fails the TLS
handshake; an identity that is not listed gets `403 Forbidden`.

| Flag                      | Default | Description                                                                          |
|---------------------------|---------|--------------------------------------------------------------------------------------|
| `--router-wss-addr`       |         | The address of the router listener, e.g. `0.0.0.0:9313`; empty for none              |
| `--router-ca-cert`        |         | File with the PEM CA certificates of the client certificates of the routers; repeat the flag for more files |
| `--router-client-names`   |         | Comma-separated identities of the routers (URI SAN, DNS SAN or common name)          |
| `--router-assertion-keys` |         | The Ed25519 public keys that sign the station assertions: `file:///path/keys.json` or `https://…/keys.json` (a JWK set) |
| `--router-issuers`        |         | Comma-separated accepted issuers (`iss`) of the station assertions                   |

The gateway does not start with `--router-wss-addr` but without one of the other four flags, without
`--tls-server-cert` and `--tls-server-key`, with a name or an issuer that is empty or has spaces around it, with a CA
file that cannot be read, or with keys that cannot be used (see below). The other router flags without
`--router-wss-addr` are not used, which a warning says.

**Station assertion.** For every charge station the router sends the header `X-Station-Assertion`: a JWS in compact
serialization, signed with Ed25519 (`alg` `EdDSA`), with the `kid` of one of the keys of `--router-assertion-keys`.
The header of the JWS has no `jwk`, `jku`, `x5u`, `x5c`, `crit` or `b64`: the key is only ever looked up by its `kid`.
The assertion is at most 128 KiB. Its claims:

| Claim     | Value                                                                                                   |
|-----------|---------------------------------------------------------------------------------------------------------|
| `iss`     | The router; one of `--router-issuers`                                                                   |
| `aud`     | `maeve-gateway`, or a list that has it                                                                  |
| `sub`     | The station id, byte for byte the `{id}` of the path `/ws/{id}`                                         |
| `host`    | The host name that the charge station connected to; it names the tenant, as the Host header does on the other listeners (at most 253 characters) |
| `ocpp_sp` | The OCPP security profile of the connection between the charge station and the router: `1` (no TLS, password), `2` (TLS, password) or `3` (TLS, client certificate) |
| `auth`    | What the charge station presented: `basic` or `cert`                                                    |
| `x5c`     | With `auth` `cert` only, and then required: the client certificate of the charge station and the certificates that it sent after it, at most 8 in all, each standard base64 (not URL-safe) DER |
| `iat`     | When the router made the assertion, in whole seconds; not more than 5 s in the future                    |
| `exp`     | When the assertion expires, in whole seconds; at most 60 s after `iat`; 5 s of clock skew are allowed     |
| `nbf`     | Optional; checked when present                                                                          |
| `jti`     | A unique id (at most 128 characters); an assertion is accepted only once                                |

The router sends a fresh assertion for every connection of a charge station and forwards its `Authorization` header
unchanged. The gateway keeps the `(iss, jti)` of every accepted assertion until it expires, in memory, for at most
100 000 assertions at a time. When that many unexpired assertions are kept, a new one is refused with `503` (and a
warning in the log) rather than one that was seen being forgotten. A gateway that restarts forgets them: an assertion
lives at most 65 s.

**Keys.** `file:///…` is read at startup: a file that cannot be read, that is not a JWK set, that has a private key or
a shared secret, or that has no usable Ed25519 public key stops the gateway. Usable keys are `OKP` keys of the curve
`Ed25519` with a `kid`, without an `alg` other than `EdDSA` and without a `use` other than `sig`; other keys are
ignored with a warning, and so is a `kid` that two keys have. `https://…` is fetched with the CAs of the system (for an
internal CA use a file), with a 5 s timeout, without following redirects, for at most 1 MiB; `http://` is refused.
The keys are fetched again when an assertion comes in and they are older than 5 minutes, and an unknown `kid` makes the
gateway fetch them at most once every 30 s. When a fetch fails the last keys stay in use and the next fetch is tried
after 5 s. When the keys cannot be fetched at startup the gateway still starts, with a warning: the router listener
answers `503` until a fetch succeeds, and the other listeners are not affected.

**Security profile.** The station must exist (or onboard, see below) for the asserted `host`; the profile is that of the
station in the manager (the API numbers it from 0, OCPP from 1):

| Security profile of the station | The router must assert                                          | The gateway then checks                     |
|---------------------------------|-----------------------------------------------------------------|---------------------------------------------|
| `0` (OCPP 1)                    | `auth` `basic` (any `ocpp_sp`)                                  | the forwarded password                      |
| `1` (OCPP 2)                    | `ocpp_sp` `2` or `3`, `auth` `basic`                            | the forwarded password                      |
| `2` (OCPP 3)                    | `ocpp_sp` `3`, `auth` `cert`, `x5c`                             | the certificate, see [client certificates](#client-certificates) |

The certificates of `x5c` are never roots: the first is the certificate of the charge station and the others only
help to build the chain to a trust anchor of the tenant, with the same rules, the same reasons and the same `500` when
the trust cannot be looked up as for a direct connection. The router has completed the TLS handshake with the charge
station, which proved that it has the key of the certificate. A station that onboards through a router is admitted only
with `auth` `basic` and the onboarding password of the tenant (or the new password of a pending station); it is
recorded with transport `wss` for `ocpp_sp` `2` and `3` and `ws` for `1`. A connection without a password (open SP1)
and a client certificate do not onboard a station through a router.

The router listener reads nothing else from the request: not the Host header (the tenant is the asserted `host`), not
the [TLS offload](#tls-offload) headers (also with `--trust-proxy`), and not `X-Forwarded-For` (the `remote_addr` of the
connection events is the address of the router). The other listeners never read `X-Station-Assertion`: there it
neither stands for TLS nor for a client certificate.

| Status | `auth.failure_reason`         | Meaning                                                                     |
|--------|-------------------------------|-----------------------------------------------------------------------------|
| 403    | `no_tls`, `no_client_certificate`, `unverified_client_certificate` | The connection did not come from a router with a verified client certificate |
| 403    | `identity_not_allowed`        | The identity of the router is not one of `--router-client-names`            |
| 401    | `assertion_missing`           | No `X-Station-Assertion`                                                    |
| 401    | `assertion_invalid`           | The header is given twice, or the assertion breaks a rule above             |
| 401    | `assertion_replayed`          | The assertion was accepted before                                           |
| 401    | `assertion_subject_mismatch`  | `sub` is not the station id of the path                                     |
| 401    | e.g. `asserted auth is not cert`, `invalid password`, `untrusted_chain` | The credentials do not fit the security profile of the station |
| 503    | `router_keys_unavailable`     | The keys of the routers could not be loaded yet                             |
| 503    | `assertion_replay_cache_full` | Too many unexpired assertions are kept                                      |

The span of a request on this listener has `proxy.router=true`, and `router.identity`, `router.iss`, `router.jti`,
`router.ocpp_sp` and `router.auth` once the assertion is accepted. The log names the reason, the router and the
station, never the assertion, the `Authorization` header or a certificate. After it is admitted the charge station is
served exactly like one that connected directly (same station key, same topics or subjects, same connection events).
Nothing on this path looks at the status of a tenant.

### Upgrading

* Upgrade the manager before the gateway. A gateway that asks an older manager for the trust of a tenant gets no
  trust at all: in multi-tenant mode no client certificate is accepted then, in single-tenant mode the gateway falls
  back to `--tls-trust-cert`.
* In multi-tenant mode every tenant with charge stations of security profile `2` needs a trust anchor in the manager
  before the gateway is upgraded (`POST /api/v0/trust-anchors`, or an intermediate that the platform keeps for it).
  `--tls-trust-cert` no longer makes a certificate trusted for a tenant.
* The common name of a client certificate must be the station id, also in single-tenant mode. A certificate with
  another common name was accepted before and is not any more.
* A gateway that runs with `--trust-proxy` does not start without `--trusted-proxy-cidrs`.
* A gateway whose `--manager-api-addr` is neither an `http://` nor an `https://` address does not start (before, every
  lookup failed). With a manager that has `[api.internal_tls]`, the gateway needs an `https://` address and its client
  certificate, see [calls to the manager](#calls-to-the-manager).
* A client certificate that no trusted CA signed no longer fails the TLS handshake. A charge station with security
  profile `2` gets `401` instead, and a charge station that authenticates with a password is not affected by the
  certificate that it presents.
* The [router listener](#router-listener) is off unless `--router-wss-addr` is set: nothing changes for a gateway
  without it. To put a router in front, give the gateway the five router flags and the server certificate, publish
  the Ed25519 keys of the router as a JWK set, and let the router connect to the new listener only.
