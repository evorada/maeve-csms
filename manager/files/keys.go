// SPDX-License-Identifier: Apache-2.0

package files

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	// maxSafeNameLength is the most characters of the name at the end of an object key.
	maxSafeNameLength = 100
	// defaultSafeName is the name of a file whose own name has nothing that can be kept.
	defaultSafeName = "file"
)

// SafeName returns a file name that can be the last part of an object key and of a URL
// path: the letters, digits, '.', '_' and '-' of name (ASCII only), with '_' for every
// other character, without the dots at its start, with one dot where there were several
// in a row, 100 characters at most, and "file" when nothing is left. It never has a
// slash, never two dots in a row, and is never "." or "..".
func SafeName(name string) string {
	var b strings.Builder
	dot := false
	for _, r := range name {
		if b.Len() == maxSafeNameLength {
			break
		}
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		case r == '.':
			// no dots at the start: no hidden name, and neither "." nor "..". No dot
			// after a dot: ".." is nowhere in a key, not inside a name either
			if b.Len() > 0 && !dot {
				b.WriteRune(r)
			}
		default:
			b.WriteByte('_')
		}
		dot = r == '.'
	}
	if safe := b.String(); strings.Trim(safe, "_") != "" {
		return safe
	}
	return defaultSafeName
}

// ValidKeyPrefix reports whether prefix can start the object keys: empty, or path
// segments of letters, digits, '.', '_' and '-' that each end with a slash ("maeve/",
// "prod/files/"). It has no slash at its start, no empty segment and no segment that is
// "." or "..".
func ValidKeyPrefix(prefix string) bool {
	if prefix == "" {
		return true
	}
	if len(prefix) > 200 || !strings.HasSuffix(prefix, "/") {
		return false
	}
	for _, segment := range strings.Split(strings.TrimSuffix(prefix, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." || SafeName(segment) != segment {
			return false
		}
	}
	return true
}

// ObjectKey returns the key under which the content of a file is stored:
//
//	{prefix}{orgId}/{kind}/{yyyy}/{mm}/{fileId}/{safe name}
//
// The key always starts with the prefix and the id of the org that owns the file, in
// lower case, so that everything of an org is under one path of the bucket. The year and
// the month are those of t in UTC. Only the last part comes from the name that somebody
// gave the file, and only as SafeName returns it. An org id or a file id that is not a
// UUID, a kind that is not known and a prefix that ValidKeyPrefix refuses are errors.
func ObjectKey(prefix, orgId string, kind store.FileKind, fileId, fileName string, t time.Time) (string, error) {
	if !ValidKeyPrefix(prefix) {
		return "", fmt.Errorf("object key: the prefix is not valid")
	}
	org, err := uuid.Parse(orgId)
	if err != nil {
		return "", fmt.Errorf("object key: the org id is not a UUID")
	}
	id, err := uuid.Parse(fileId)
	if err != nil {
		return "", fmt.Errorf("object key: the file id is not a UUID")
	}
	if !kind.Valid() {
		return "", fmt.Errorf("object key: %w: %q", ErrUnknownKind, kind)
	}
	t = t.UTC()
	return fmt.Sprintf("%s%s/%s/%04d/%02d/%s/%s", prefix, org, kind, t.Year(), int(t.Month()), id, SafeName(fileName)), nil
}
