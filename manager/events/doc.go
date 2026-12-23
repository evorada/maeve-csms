// SPDX-License-Identifier: Apache-2.0

// Package events turns the domain events of the manager into rows of the transactional
// outbox (store.OutboxStore). Business code emits an event with the ctx of the store
// transaction (store.Transactor.RunInTx) that makes the change it describes, so the
// event is stored if and only if the change is.
//
// The Relay publishes the stored events to JetStream in outbox order, as CloudEvents
// 1.0 JSON (ToCloudEvent) on "cpms.<type>.<org_id>" (Subject), with the event id as
// Nats-Msg-Id so that the stream drops a message that a retry sends again. PurgeJob
// deletes the published events after a retention period. EnsureStream and CheckStream
// set up or check the stream at startup.
//
// # The catalogue
//
// AllTypes lists the event types (Type* constants); each has a payload type
// (*Data structs) and is about a resource (Resource* constants). The connectivity
// tracker emits station.connected and station.disconnected, the OCPP 1.6 handlers
// connector.status_changed and session.started, session.updated and session.completed,
// the API location.updated for every change of a location, an EVSE or a connector, and
// station.decommissioned, and tariff.updated for every change of a tariff, with
// tariff.deleted next to it when the tariff is deleted, and the CDR
// generator cdr.created, in the transaction that stores the CDR, and cdr.corrected, in
// the transaction that stores the CDRs of a correction. The session rules emit
// session.rule_triggered, in the transaction that records the trigger of a rule, in the
// org of the rule; its resource is the rule. The station PKI emits
// pki.intermediate_rotated, in the transaction that stores a new signing intermediate of
// the CA of an org; its resource is the intermediate as a trust anchor of the org. It
// emits pki.certificate_issued in the transaction that records a certificate that the CA
// of an org signed for a charge station, and the API pki.certificate_revoked in the
// transaction that records its revocation; their resource is the certificate, by its
// serial number. The export of the data of a tenant emits tenant.export_completed when
// its file is written and tenant.export_failed when it ended without one; their resource
// is the job. The legal archive of a tenant emits tenant.archive_completed when its
// manifest is written and tenant.archive_failed when it ended without one, in the same
// way, and the purge of a tenant tenant.purged when the data of the tenant is deleted
// and tenant.purge_failed when the purge ended without that. The control plane emits
// tenant.default_tariff_changed in the transaction that stores the config of a tenant with
// another default tariff; its resource is the tenant. The OCPI connections of the
// CPO parties of an org (multi-party OCPI) emit ocpi.connection.established,
// ocpi.connection.failed and ocpi.connection.closed in the transaction that changes the
// connection; their resource is the connection. The OCPI push worker emits
// ocpi.module.sync_failed when a push fails for good or the pushes of a module of a
// connection fail too often in a row; its resource is the connection.
//
// Consume hands the events of a durable JetStream consumer to a handler: the OCPI push
// worker consumes the events that change what the peers see. It emits location.updated for
// the locations whose tariff changed with another tariff (tariff.updated) or with the
// default tariff of the tenant (tenant.default_tariff_changed).
//
// # The envelope
//
// An event is stored with:
//
//   - a UUIDv7 as its id;
//   - the org that owns it: Event.OrgId, or the org of the charge station of
//     Event.StationKey (OrgResolver; the manager uses the tenant resolver, which gives a
//     station that moved to another org the org it has now). The session events name
//     the org of their transaction, so a session that runs while its station moves
//     stays with the org that it started in;
//   - its subject, the URN of the resource it is about (URN);
//   - its actor: Event.Actor, else the actor of the ctx (WithActor), else
//     "station:<station key>" when the event has a station, else DefaultActor;
//   - the W3C traceparent of the span in the ctx, when there is one;
//   - its time (Event.Time, else now) and its data as JSON.
//
// # Errors
//
// An event that is not valid, or whose org cannot be found, fails Emit, and with it the
// transaction of the caller. A storage without an outbox (store.ErrNotImplemented) is
// not an error: the events are dropped and a warning is logged once.
package events
