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
