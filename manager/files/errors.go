// SPDX-License-Identifier: Apache-2.0

package files

import "errors"

var (
	// ErrUnknownKind is returned for a kind of file that has no rules: there is no
	// default retention and no default size limit.
	ErrUnknownKind = errors.New("unknown kind of file")
	// ErrInvalidFile is returned for a file that cannot be created as it was described:
	// its name, its size, its hash, its org.
	ErrInvalidFile = errors.New("invalid file")
	// ErrFileNotUsable is returned when a file cannot be handed out: it is not
	// available, or the org that asks may not use it. Which of the two it is, is not
	// said, so that an org learns nothing about the files of others.
	ErrFileNotUsable = errors.New("file not usable")
	// ErrUnknownOrg is returned when an org asks for the file of another org and is not a
	// tenant here: what is above it is not known, so it gets nothing from above.
	ErrUnknownOrg = errors.New("unknown org")
	// ErrUploadNotAccepted is returned for an upload into a file that does not wait for
	// one: it has its content already, the upload failed before, or it was deleted.
	ErrUploadNotAccepted = errors.New("upload not accepted")
	// ErrFileTooLarge is returned for a file that is larger than its kind may be.
	ErrFileTooLarge = errors.New("file too large")
	// ErrEmptyUpload is returned for an upload without content.
	ErrEmptyUpload = errors.New("empty upload")
	// ErrContentMismatch is returned when the content that arrived is not the content
	// that was announced: another size, or another SHA-256.
	ErrContentMismatch = errors.New("content does not match what was announced")
	// ErrProtocolNotAvailable is returned for a transfer protocol that cannot be used
	// for the file: FTP when there is no FTP ingress, FTP downloads of a kind that is
	// not offered over FTP, or a protocol that is not known.
	ErrProtocolNotAvailable = errors.New("transfer protocol not available")
	// ErrURLTooLong is returned when no URL for the file fits into the length that the
	// caller allows.
	ErrURLTooLong = errors.New("URL too long")
	// ErrInvalidLifetime is returned for a lifetime of a URL that is not above 0 and
	// MaxURLLifetime at most.
	ErrInvalidLifetime = errors.New("invalid lifetime of a URL")
	// ErrInvalidReference is returned for a reference to a file in the payload of a
	// command (cpms-file://, cpms-upload://) that is malformed, that is in a field that
	// does not take one, or that names a file a command may not name.
	ErrInvalidReference = errors.New("invalid file reference")
)
