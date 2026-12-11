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
package files
