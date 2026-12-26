// SPDX-License-Identifier: Apache-2.0

// Package tenantdata makes the export and the legal archive of the data of a tenant, which
// the caller of the control plane asks for.
//
// Both are jobs (store.TenantDataJob). A request stores the job, and the job of the job
// runner (Service.Job) claims it later and writes it: the request never waits for the
// data. A run claims only the kinds of job that can run now: an export needs the file
// store, a legal archive the object store of the legal archive, and neither waits for the
// other.
//
// # The export
//
// An export is a zip file with one file of JSON lines per dataset and a manifest, which is
// downloaded through a URL of the file store. The data goes from the database through the
// zip writer to the object store row by row; no dataset is ever held in memory.
//
// What an export holds is said by store.TenantDatasets, column by column. No secret
// leaves the manager in an export: the hashes of passwords, the OCPI credentials tokens,
// the references to private keys and the logins of file transfers are not among the
// columns. The identifiers of tokens, and the data of the reports of the stations on
// customers in the progress of the commands, are masked (privacy.MaskTokenValue,
// privacy.MaskTokenFields, privacy.MaskReportedCustomerInformation) unless the export
// was asked for unmasked by a principal that may see them, and the file of an unmasked
// export is handed only to such a principal. A
// tenant of any status can be exported.
//
// # The legal archive
//
// A legal archive is what has to be kept of a cancelled tenant when everything else may
// go: its CDRs, the sessions that they name with their totals, and the tariff versions
// that they were rated with (store.TenantArchiveSets, column by column, and never a column
// that an export leaves out). Identifiers of tokens are in it as they are stored.
//
// It goes to an object store of its own (files.ArchiveStore), not to the file store: every
// object is written once and locked against change and deletion until the date of the
// request, with the retention mode GOVERNANCE. There is one object per set, JSON lines
// compressed with gzip, and a manifest that is written last and that the job points to:
//
//	{prefix}{org_id}/{job_id}/attempt-{n}/cdrs.ndjson.gz
//	{prefix}{org_id}/{job_id}/attempt-{n}/sessions.ndjson.gz
//	{prefix}{org_id}/{job_id}/attempt-{n}/tariff_versions.ndjson.gz
//	{prefix}{org_id}/{job_id}/attempt-{n}/manifest.json
//
// All sets are read from one snapshot of the database (store.TenantArchiveStore), so they
// fit together and the number of the CDRs in the counts of the job is the number that the
// org had at that moment. Each time a job runs, and before it writes, the bucket is asked
// whether it is what a legal archive needs; a bucket that is not fails the job and nothing
// is written.
//
// The manager cannot delete or replace an object of the archive, and it does not try: a
// job that fails, or that is taken over after its runner went away, leaves what it wrote
// where it is, locked until its retention ends. Those objects are no archive: an archive
// is the manifest that a succeeded job points to (TenantDataJob.ObjectKey) and the files
// beside it. Every attempt writes under keys of its own, so that it never meets them.
//
// Nothing here looks at the status of a tenant to refuse a charge station, a session or a
// command, and nothing here deletes data of a tenant. An archive is refused for a tenant
// that is not cancelled; that is a rule about the archive, and the charge stations of a
// cancelled tenant are served as before.
package tenantdata
