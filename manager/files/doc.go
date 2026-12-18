// SPDX-License-Identifier: Apache-2.0

// Package files keeps the files of the orgs: firmware images that operators upload and
// the diagnostics and log files that charge stations upload. The content is in an object
// store (an S3 bucket, or memory for development); what is known about a file is in
// store.FileStore.
//
// The Service is what the HTTPS endpoints, the FTP ingress and the commands to the charge
// stations use. It decides who may use a file (UsableBy, Manageable), hands out the URLs
// with which a file is uploaded or downloaded, receives uploads, and deletes what has
// expired.
//
// The manager reaches the Service through a Provider. Most of the time the Service is
// there from the start. When Vault did not give one of its secrets while the manager
// started, the manager runs without it for a while: the Provider answers ErrNotReady and
// tries again until the Service is made.
package files
