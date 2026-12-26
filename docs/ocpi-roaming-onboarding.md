# Connecting OCPI peers

How to connect a CPO party of a tenant to an eMSP or to a hub over OCPI 2.2.1, and how to test every module with it.
It is for the OCPI server in `multi_party` mode. The settings and the exact behaviour of each module are in the
[configuration reference](../manager/config/README.md#ocpi); this guide does not repeat them.

The examples use:

| What | Value |
| --- | --- |
| The API of the manager | `https://cpms.example.com/api/v0` |
| The tenant and its party | slug `acme`, party `DE` `ACM` |
| The public URL of the party | `https://acme.ocpi.example.com/DEACM/cpo` |
| The peer | `https://peer.example.com/ocpi/versions` |

There are two kinds of connections with others:

* `direct`: the peer is an eMSP. All that it sends is for its own parties.
* `hub`: the peer passes on the messages of many eMSPs, and says in the routing headers whose they are.

A third kind, `internal`, is for a peer of the platform itself.

## Before you start

1. The platform has put the tenant (`PUT /_control/v1/tenants/{orgId}`) with
   * a party in `parties` with the role `CPO`, the `country_code` and `party_id` that the peer expects, and the
     status `active`;
   * the host of the public URL (`acme.ocpi.example.com`) in `hostnames`. Without it every OCPI request is a plain
     `404`.
2. `[ocpi] public_url_template` is the URL that peers reach from outside: DNS, a TLS certificate for the host and a
   route to `[ocpi] addr`. A proxy in front of the manager must keep the `Host` header and pass on `Authorization`,
   `X-Request-ID`, `X-Correlation-ID` and the `OCPI-*` headers.
3. The egress proxy (`[ocpi.peer] egress_proxy_url`) lets the manager reach the peer. Its allow list needs every host
   that the peer names in its endpoints, not only the host of the versions URL.
4. Your token for the API has the permissions `cpms.roaming.read` and `cpms.roaming.write`. Some steps of the
   checklist change locations, tariffs or CDRs, or read the commands of a charge station; these calls have permissions
   of their own.
5. The peer knows your OCPI version (2.2.1), your role (`CPO`) and your party. When it has an allow list of IP
   addresses, it needs those of the egress proxy.
6. There is a location of the party with `publish` on, an EVSE and a connector, and a charge station that is online.
   `GET /api/v0/locations/{locationId}/ocpi` shows the location as a peer gets it, and
   `GET /api/v0/tariffs/{tariffId}/ocpi` a tariff.

The first call tells whether 1 is right. It lists the parties of the org with their URLs:

```shell
curl -H "Authorization: Bearer $TOKEN" https://cpms.example.com/api/v0/ocpi/parties
```

The `id` of the party is the `{partyRef}` of the next calls, and its `versions_url` is what the peer needs.

## Connecting

OCPI has one registration, and either side can start it. Agree with the peer who does. The body is the same for both
kinds: `"kind": "direct"` for an eMSP, `"kind": "hub"` for a hub. The kind cannot be changed later.

### The peer starts

You create the connection, and give the peer token A and the versions URL.

```shell
curl -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"name": "Example hub", "kind": "hub"}' \
  https://cpms.example.com/api/v0/ocpi/parties/$PARTY_REF/connections
```

The answer (`201`) has the `connection` with the status `pending`, `token_a` and `versions_url`. Token A is shown only
this once, and it works only for the registration and only for `[ocpi.tokens] token_a_lifetime`. Send it to the peer
over a safe channel. The peer sends it base64-encoded: `Authorization: Token <base64 of token A>`.

When the peer has registered, the connection is `connected`.

### You start

The peer gives you its versions URL and its token A.

```shell
curl -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"name": "Example eMSP", "kind": "direct",
       "peer_versions_url": "https://peer.example.com/ocpi/versions", "peer_token": "..."}' \
  https://cpms.example.com/api/v0/ocpi/parties/$PARTY_REF/connections:register
```

`peer_token` is the token as it is, not base64-encoded. `201` is a `connected` connection. `502` is a registration that
failed: the connection stays as `failed` and says why in `last_error`. Correct the cause and register again, which
makes a new connection; `DELETE` closes the failed one.

### After the registration

`GET /api/v0/ocpi/connections/{connectionId}` shows

* `status`: `connected`;
* `peer_roles`: the parties of the peer. An eMSP has the role `EMSP`, a hub the role `HUB`;
* `peer_endpoints`: the modules of the peer. Nothing is pushed for a module that the peer does not have as `RECEIVER`,
  and nothing is pulled from one that it does not have as `SENDER`;
* `modules`: the state of each module, with the `direction` (`push`: we send; `pull`: we fetch; `serve`: the peer calls
  us), `last_success_at`, `last_failure_at`, `last_error` and `consecutive_failures`.

The manager then pulls the parties of a hub and the tokens of the peer by itself. It does not send the locations and
tariffs that exist already. Queue them once, unless the peer fetches them:

```shell
for MODULE in tariffs locations; do
  curl -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
    -d "{\"module\": \"$MODULE\"}" https://cpms.example.com/api/v0/ocpi/connections/$CONNECTION_ID:sync
done
```

The answer (`202`) says how many objects were `enqueued`. From then on each change is pushed.

### Changing a connection

| To | Call |
| --- | --- |
| suspend or resume it | `PATCH /api/v0/ocpi/connections/{connectionId}` with `{"suspended": true}` or `false` |
| turn modules off | the same with `{"disabled_modules": ["commands"]}` (the whole list, `[]` for none) |
| change the token of the peer | `POST /api/v0/ocpi/connections/{connectionId}:rotate-token` |
| end it | `DELETE /api/v0/ocpi/connections/{connectionId}` |

## What is different with a hub

* **Who sends.** Every request through a hub, except those of the modules versions, credentials and hubclientinfo,
  must have `OCPI-from-country-code` and `OCPI-from-party-id`. They must name the hub itself or a party of the list that
  the hub sent (hub client info). `GET /api/v0/ocpi/connections/{connectionId}/hub-parties` shows this list with the
  `status` of each party. `SUSPENDED` parties may not send, `OFFLINE` ones may. As long as the whole list was not pulled
  once (`last_success_at` of `hubclientinfo`, `pull`, in the `modules`), or when the hub offers no list, a party that is
  missing in it is accepted, with a warning in the log.
* **Whose tokens.** A hub may send the tokens of its eMSPs in the name of the eMSP or, as a broadcast, in its own name.
* **Who receives.** Locations and tariffs go to the hub, which passes them on. Sessions, CDRs and the results of
  commands have the eMSP in `OCPI-to-country-code` and `OCPI-to-party-id`. The question about a token that nobody sent
  has no `OCPI-to-*`, so that the hub finds the eMSP.
* **Unknown cards.** A card that neither the tenant nor an eMSP has sent is asked about at the hub
  (`[ocpi.authorization] hub_fallback`).

## Checklist

In this order, because each step needs the ones before it. "Hub only" steps are left out for an eMSP. "The modules"
are the `modules` of the connection, "the pushes" are `GET /api/v0/ocpi/connections/{connectionId}/pushes`.

### 1. Versions and credentials

| # | Do | Expect | Where to see it |
| --- | --- | --- | --- |
| 1.1 | The peer calls `GET {versions_url}` with token A | HTTP 200, status `1000`, version `2.2.1` | The request log |
| 1.2 | The peer calls `GET .../DEACM/cpo/2.2.1` | The endpoints: credentials (both roles), locations, sessions, cdrs and tariffs (`SENDER`), tokens, commands and hubclientinfo (`RECEIVER`) | The request log |
| 1.3 | Register, started by the agreed side | `connected`, with the right `peer_roles` and `peer_endpoints` | The connection; event `ocpi.connection.established` |
| 1.4 | The peer calls with token A again, or with a wrong token | HTTP 401 | The request log |
| 1.5 | `:rotate-token` | The connection stays `connected`, and the peer calls with its new token | The connection; the request log |

### 2. Hub client info (hub only)

| # | Do | Expect | Where to see it |
| --- | --- | --- | --- |
| 2.1 | Nothing: the list is pulled after the registration. Or `:sync` with `{"module": "hubclientinfo"}` | The parties of the hub with their roles and `status` | `hub-parties`; the modules: `hubclientinfo`, `pull` |
| 2.2 | The hub sends a change of a party (`PUT .../hubclientinfo/{country_code}/{party_id}`) | HTTP 200; the new `status` | `hub-parties`; the modules: `hubclientinfo`, `serve` |

### 3. Routing headers

| # | Do | Expect | Where to see it |
| --- | --- | --- | --- |
| 3.1 | The peer calls `GET .../locations` with its party in `OCPI-from-*` and ours in `OCPI-to-*` | HTTP 200; the answer has the two pairs the other way round | The answer |
| 3.2 | The same with another party in `OCPI-to-*` | HTTP 200, status `2001` | The answer |
| 3.3 | Hub only: the same without `OCPI-from-*` | HTTP 200, status `2001` | The answer |
| 3.4 | Hub only, after 2.1: the same with a party in `OCPI-from-*` that is not in the list | HTTP 200, status `2001`, "unknown sender party"; the list is pulled again | The log: "a party may not send through its hub" |
| 3.5 | Look at one of our requests at the peer | Our party in `OCPI-from-*`; the receiver in `OCPI-to-*`; `X-Request-ID` and `X-Correlation-ID` | At the peer |

### 4. Tariffs

| # | Do | Expect | Where to see it |
| --- | --- | --- | --- |
| 4.1 | The peer calls `GET .../tariffs` | The tariffs of the party, `X-Total-Count`, a `Link` header when there are more | The modules: `tariffs`, `serve` |
| 4.2 | `:sync` with `{"module": "tariffs"}` | The peer has every tariff | The pushes are empty; the modules: `tariffs`, `push` |
| 4.3 | Change a tariff | A `PUT` at the peer | The same |
| 4.4 | Delete a tariff that no location uses | A `DELETE` at the peer | The same |

### 5. Locations and the status of EVSEs

| # | Do | Expect | Where to see it |
| --- | --- | --- | --- |
| 5.1 | The peer calls `GET .../locations`, then one location, EVSE and connector | The published locations, with the `tariff_ids` of step 4 | The modules: `locations`, `serve` |
| 5.2 | `:sync` with `{"module": "locations"}` | The peer has every location | The pushes are empty; the modules: `locations`, `push` |
| 5.3 | Change the name of a location | A `PUT` of the location at the peer | The same |
| 5.4 | Plug a car in, then take the charge station offline and online again | A `PATCH` of the EVSE with each new `status` | The same; at the peer |
| 5.5 | Turn `publish` off, then on | A `PUT` with `publish: false`, then the whole location | At the peer |

### 6. Tokens and authorization

| # | Do | Expect | Where to see it |
| --- | --- | --- | --- |
| 6.1 | Nothing: the tokens are pulled after the registration. Or `:sync` with `{"module": "tokens"}` | The tokens of the peer | `GET /api/v0/ocpi/connections/{connectionId}/tokens`; the modules: `tokens`, `pull` |
| 6.2 | The peer sends a token (`PUT`), then changes it (`PATCH`), then reads it (`GET`) | HTTP 200; the change is stored | The same; the modules: `tokens`, `serve` |
| 6.3 | Hub only: the hub sends the token of an eMSP in its own name | HTTP 200; the token belongs to the eMSP | `tokens`: `country_code` and `party_id` |
| 6.4 | Present a card with the whitelist `ALLOWED` or `ALWAYS` | Accepted at once, without a call to the peer | The charge station |
| 6.5 | Present a card with the whitelist `NEVER` | The peer is asked (`POST .../tokens/{uid}/authorize`) and its answer is used | The modules: `tokens`, `push`; the log: "asked for a real-time authorization" |
| 6.6 | The eMSP blocks the card (`valid: false`), present it | Refused | The charge station |
| 6.7 | Hub only: present a card that nobody sent | The hub is asked; with its yes the eMSP of the answer gets the session | The log, as in 6.5 |

### 7. Sessions

| # | Do | Expect | Where to see it |
| --- | --- | --- | --- |
| 7.1 | Start a session with a card of the peer | A `PUT` of the session with the status `ACTIVE`, the token, and the `authorization_reference` when the peer gave one | The modules: `sessions`, `push`; at the eMSP |
| 7.2 | Let it charge for a few minutes | A `PATCH` with `kwh` and the cost, at most every `[ocpi.sessions] push_min_interval` | At the eMSP |
| 7.3 | Stop it | A last push with the status `COMPLETED` | At the eMSP |
| 7.4 | The peer calls `GET .../sessions?date_from=...` | The same session. Through a hub each eMSP gets only its own | The modules: `sessions`, `serve` |

### 8. CDRs

| # | Do | Expect | Where to see it |
| --- | --- | --- | --- |
| 8.1 | Nothing: the CDR of the session of step 7 is sent after it ends | A `POST` of the CDR. Compare the energy, the times, the price and the VAT with the tariff | `GET /api/v0/cdrs?emsp=NL*EMS`; the modules: `cdrs`, `push` |
| 8.2 | The peer calls `GET .../cdrs?date_from=...` | The same CDR | The modules: `cdrs`, `serve` |
| 8.3 | Correct the CDR (`POST /api/v0/cdrs/{cdrId}/corrections`) | A credit CDR, and the corrected one when you asked for it | At the eMSP |
| 8.4 | Suspend the connection, end a session, resume the connection | The CDR arrives after the connection is resumed (within `[ocpi.push] defer_while_held`) | The pushes |

### 9. Commands

The answer to a command says only that it was taken. The result comes in a second call, to the `response_url` of the
peer, whose host must be one of the peer's own.

| # | Do | Expect | Where to see it |
| --- | --- | --- | --- |
| 9.1 | `START_SESSION` with a token of the eMSP, a location and an `evse_uid` | The answer `ACCEPTED`, then the result `ACCEPTED`. A session with the `auth_method` `COMMAND` and the `authorization_reference` of the command | `GET /api/v0/cs/{csId}/commands`: the `actor` is `ocpi:{connectionId}`; the modules: `commands`, `serve` and `push` |
| 9.2 | `STOP_SESSION` with the `id` of that session | The result `ACCEPTED`; the session is `COMPLETED` and its CDR follows | The same |
| 9.3 | `STOP_SESSION` with the session of somebody else, or an unknown one | The answer `UNKNOWN_SESSION` | At the peer |
| 9.4 | `UNLOCK_CONNECTOR` at an EVSE where nobody charges | The result `ACCEPTED` or what the charge station can do | As 9.1 |
| 9.5 | `RESERVE_NOW` with an `expiry_date` in an hour | The result `ACCEPTED`; the EVSE is `RESERVED` (a charge station that cannot reserve gives `NOT_SUPPORTED`) | `GET /api/v0/cs/{csId}/reservations` |
| 9.6 | `CANCEL_RESERVATION` with its `reservation_id` | The result `ACCEPTED`; the EVSE is `AVAILABLE` | The same |
| 9.7 | `START_SESSION` at a charge station that is offline | The answer `REJECTED` | At the peer |

Hub only: do 9.1 through the hub in the name of the eMSP. The result, the session and the CDR must reach the eMSP.

### 10. Closing

| # | Do | Expect | Where to see it |
| --- | --- | --- | --- |
| 10.1 | `PATCH` with `{"suspended": true}`; the peer calls `GET .../locations` | HTTP 401; nothing is sent to the peer | The connection |
| 10.2 | `PATCH` with `{"suspended": false}` | `connected`; what waited is sent | The pushes |
| 10.3 | `DELETE` the connection (only a test connection) | `closed`; the peer got `DELETE .../credentials` | The connection; event `ocpi.connection.closed` |

## Reading a failure

Look in this order:

1. **The connection** (`GET /api/v0/ocpi/connections/{connectionId}`). `last_error` says why a registration or a
   rotation failed. In `modules`, a `last_failure_at` after the `last_success_at` is a module that fails now, with its
   `last_error`.
2. **The pushes** (`GET .../pushes?status=failed`, or `pending`). Each has the `module`, the `object_key`, the
   `operation`, the number of `attempts`, `next_attempt_at` and the `last_error` with the HTTP status and the OCPI
   status of the peer.
   * `pending` with a `last_error` is tried again by itself: no answer, HTTP 401 or 403, HTTP 5xx, or an OCPI status
     `3xxx` or `4xxx`.
   * `failed` is not: the peer refused the object, or it was tried for `[ocpi.push] max_age`. Correct the cause, then
     `POST .../pushes/{pushId}:retry`, or `:sync` the module.
   * The result of a command is tried again only after no answer or HTTP 5xx, because a driver waits for it.
3. **The events**, when `[events]` is on: `ocpi.connection.established`, `ocpi.connection.failed`,
   `ocpi.connection.closed` and `ocpi.module.sync_failed` (with `connection_id`, `module`, `object_key` and `error`).
4. **The log.** The lines about a peer have `connection_id`, and those about a module `module`. The line of a request of
   a peer has `status`, `request_id` and `correlation_id`: the values of `X-Request-ID` and `X-Correlation-ID`, which the
   peer finds in our answer. A request that we refuse has HTTP status 200 and a second line, "ocpi: a request was
   refused", with its `ocpi_status`. Give the two ids to the peer when you ask it to look. Tokens are never logged.
5. **The metrics** for the whole server: `maeve_ocpi_requests_total`, `maeve_ocpi_push_total`, `maeve_ocpi_push_due` and
   `maeve_ocpi_push_latency_seconds`.

| What you see | Usual cause |
| --- | --- |
| A plain `404` without an OCPI answer | The host is not in the `hostnames` of the tenant, the party is not `active`, or the path has another party |
| `401` for the peer | A wrong or old token, token A after the registration or after its time, or a suspended connection. The log says "token refused" with the `reason` |
| "a party that this connection may not have", or `2001` to the credentials of the peer | Another direct or internal connection of the party has the same peer code. Delete that one first when the peer is to come back with a new connection. A registered peer cannot add the code of a closed connection either |
| `502` from `:register` | The egress proxy does not allow the host, the token is wrong, the peer has no 2.2.1, or it has not the role of the `kind` (`HUB` for a hub, else `EMSP`). See `last_error` |
| `409` from `:sync` | The connection is not `connected`, the peer does not have the module, or the pushes are off |
| `2001` with "unknown sender party" | The hub did not send this party, or suspended it: see `hub-parties`, then `:sync` with `hubclientinfo` |
| Nothing is pushed, and no push is listed | The peer has no `RECEIVER` endpoint for the module, the module is disabled, the location is not published, or `[events]` is off |
| Pushes stay `pending` with "connection not active" | The connection is suspended |
| Pushes stay `pending` with no `attempts` | `[ocpi.push] enabled` is `false` on every replica |
| A CDR has another price than expected | Compare the tariff of the CDR (`GET /api/v0/cdrs/{cdrId}`) with the `tariff_ids` of the connector |

## Results

Copy this table for each run.

| Peer | Kind | Date | Version of the manager |
| --- | --- | --- | --- |
| | | | |

| Step | Result | Remarks (with `X-Correlation-ID`) |
| --- | --- | --- |
| 1 Versions and credentials | | |
| 2 Hub client info | | |
| 3 Routing headers | | |
| 4 Tariffs | | |
| 5 Locations and the status of EVSEs | | |
| 6 Tokens and authorization | | |
| 7 Sessions | | |
| 8 CDRs | | |
| 9 Commands | | |
| 10 Closing | | |
