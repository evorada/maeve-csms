// SPDX-License-Identifier: Apache-2.0

// Package cdrs makes the charge detail records of the ended transactions.
//
// A CDR is what a session is charged by the operator of the charge station: the price
// that the rating engine worked out with the tariff version of the session, with the
// place, the token and that tariff version as they were when the CDR was made. Every
// transaction that ends gets one, also a session without energy or without a price. A CDR
// is stored once (store.CdrStore) and never changed, and a cdr.created event is stored
// with it.
//
// The transactions that had already ended when the storage was upgraded to keep CDRs get
// none, and no event: the upgrade marks them (store.Transaction.NoCdr). A transaction
// that ran at that time, or that the manager first hears of later, gets its CDR whatever
// stop time its charge station reports.
//
// The Generator makes the CDR of a transaction. The session service calls it when it has
// worked out the final cost of a transaction that has just ended (sessions.Service.End),
// within the time that the end of a transaction has for its rating. The Sweeper is a
// background job that makes the CDRs of the ended transactions that have none: those
// whose CDR could not be made at their end, and all of them when the CDRs are made with a
// delay.
//
// A CDR that is wrong is corrected, not changed (Generator.Correct): a credit CDR takes
// it back, with its amounts negated, and a new debit CDR charges the session again, rated
// with another tariff version or another start of the idle time, or with amounts that are
// set by hand. The CDRs of a transaction form a chain that their revisions and the
// references of the credit CDRs tell. A cdr.corrected event is stored with the CDRs of a
// correction. Nothing here moves money: what follows from a CDR or from a correction is
// for whoever reads the events.
//
// The Exporter writes CDRs as the CDR export (CSV, 44 columns, ExportColumns): a line for
// each CDR with its amounts without VAT as they are stored, read from the store page by
// page and written as it is read, and the sums of CDRs for each issuer of tokens as CSV.
package cdrs
