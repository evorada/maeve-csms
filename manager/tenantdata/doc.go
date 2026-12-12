// SPDX-License-Identifier: Apache-2.0

// Package tenantdata makes the export of the data of a tenant: a zip file with one file
// of JSON lines per dataset and a manifest, which the caller of the control plane asks
// for and downloads through a URL of the file store.
//
// An export is a job (store.TenantDataJob). RequestExport stores it, and the job of the
// job runner (Service.Job) claims it later and writes the file: the request never waits
// for the data. The data goes from the database through the zip writer to the object
// store row by row; no dataset is ever held in memory.
//
// What an export holds is said by store.TenantDatasets, column by column. No secret
// leaves the manager in an export: the hashes of passwords, the OCPI credentials tokens,
// the references to private keys and the logins of file transfers are not among the
// columns. The identifiers of tokens are masked (privacy.MaskTokenValue,
// privacy.MaskTokenFields) unless the export was asked for unmasked by a principal that
// may see them, and the file of an unmasked export is handed only to such a principal.
//
// Nothing here looks at the status of a tenant to refuse a charge station, a session or a
// command, and nothing here deletes data of a tenant. A tenant of any status can be
// exported.
package tenantdata
