// SPDX-License-Identifier: Apache-2.0

// Package cdrs makes the charge detail records of the ended transactions.
//
// A CDR is what a session is charged by the operator of the charge station: the price
// that the rating engine worked out with the tariff version of the session, with the
// place, the token and that tariff version as they were when the CDR was made. Every
// ended transaction gets one, also a session without energy or without a price. A CDR is
// stored once (store.CdrStore) and never changed, and a cdr.created event is stored with
// it.
//
// The Generator makes the CDR of a transaction. The session service calls it when it has
// worked out the final cost of a transaction that has just ended (sessions.Service.End),
// within the time that the end of a transaction has for its rating. The Sweeper is a
// background job that makes the CDRs of the ended transactions that have none: those
// whose CDR could not be made at their end, and all of them when the CDRs are made with a
// delay.
package cdrs
