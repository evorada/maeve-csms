// SPDX-License-Identifier: Apache-2.0

package inmemory

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The file store keeps the rules of the PostgreSQL tables: an object key belongs to one
// file, a user name to one credential, a credential needs its file, and a file and a
// credential only change when their state allows it. The lock of the store makes each of
// those changes one step, as the statements of PostgreSQL are.

func copyFile(f *store.FileRecord) *store.FileRecord {
	c := *f
	c.ContentType = copyOrNil(f.ContentType)
	c.SizeBytes = copyOrNil(f.SizeBytes)
	c.Sha256 = copyOrNil(f.Sha256)
	c.Metadata = slices.Clone(f.Metadata)
	c.StationKey = copyOrNil(f.StationKey)
	c.CommandId = copyOrNil(f.CommandId)
	c.UploadProtocol = copyOrNil(f.UploadProtocol)
	c.CreatedBy = copyOrNil(f.CreatedBy)
	c.Jti = copyOrNil(f.Jti)
	c.UploadedAt = copyOrNil(f.UploadedAt)
	c.ExpiresAt = copyOrNil(f.ExpiresAt)
	c.DeletedAt = copyOrNil(f.DeletedAt)
	return &c
}

func copyFileCredential(c *store.FileCredential) *store.FileCredential {
	cc := *c
	cc.StationKey = copyOrNil(c.StationKey)
	cc.CommandId = copyOrNil(c.CommandId)
	cc.SecretHash = copyOrNil(c.SecretHash)
	cc.UsedAt = copyOrNil(c.UsedAt)
	return &cc
}

// optionalFileTime returns a copy of an optional time as the file store keeps it.
func optionalFileTime(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	kept := store.FileTimestamp(*t)
	return &kept
}

// fileMetadata returns the metadata to store, without the white space between its values:
// {} when the file has none.
func fileMetadata(metadata json.RawMessage) (json.RawMessage, error) {
	if len(metadata) == 0 {
		return json.RawMessage(`{}`), nil
	}
	return compactDocument(metadata)
}

// expiredFilesLimit clamps the limit of a retention query to 1 to store.MaxExpiredFiles.
func expiredFilesLimit(limit int) int {
	return min(max(limit, 1), store.MaxExpiredFiles)
}

func (s *Store) CreateFile(_ context.Context, f *store.FileRecord) error {
	if err := store.CheckFileRecord(f); err != nil {
		return fmt.Errorf("create file: %w", err)
	}
	// CheckFileRecord has seen that the ids are UUIDs
	id, err := newAssetKey(f.Id)
	if err != nil {
		return fmt.Errorf("create file: invalid id: %w", err)
	}
	orgId, err := canonicalOrgId(f.OrgId)
	if err != nil {
		return fmt.Errorf("create file: %w", err)
	}
	commandId, err := optionalAssetKey(f.CommandId)
	if err != nil {
		return fmt.Errorf("create file: invalid command id: %w", err)
	}
	metadata, err := fileMetadata(f.Metadata)
	if err != nil {
		return fmt.Errorf("create file: metadata: %w", err)
	}

	s.Lock()
	defer s.Unlock()
	if _, found := s.files[id]; found {
		return fmt.Errorf("create file %s: the id is taken: %w", id, store.ErrAlreadyExists)
	}
	if _, found := s.fileObjectKeys[f.ObjectKey]; found {
		return fmt.Errorf("create file %s: the object key is taken: %w", id, store.ErrAlreadyExists)
	}
	stored := copyFile(f)
	stored.Id = id
	stored.OrgId = orgId
	stored.CommandId = commandId
	stored.Metadata = metadata
	stored.CreatedAt = store.FileTimestamp(f.CreatedAt)
	if f.CreatedAt.IsZero() {
		stored.CreatedAt = store.FileTimestamp(s.clock.Now())
	}
	stored.UploadedAt = optionalFileTime(f.UploadedAt)
	stored.ExpiresAt = optionalFileTime(f.ExpiresAt)
	stored.DeletedAt = optionalFileTime(f.DeletedAt)
	s.files[id] = stored
	s.fileObjectKeys[stored.ObjectKey] = id
	*f = *copyFile(stored)
	return nil
}

func (s *Store) GetFile(_ context.Context, id string) (*store.FileRecord, error) {
	key, ok := assetKey(id)
	if !ok {
		// an id that is not a UUID names no file
		return nil, fmt.Errorf("get file %q: %w", id, store.ErrNotFound)
	}
	s.Lock()
	defer s.Unlock()
	f := s.files[key]
	if f == nil {
		return nil, fmt.Errorf("get file %s: %w", id, store.ErrNotFound)
	}
	return copyFile(f), nil
}

func (s *Store) UpdateFile(_ context.Context, f *store.FileRecord) error {
	if f == nil {
		return errors.New("update file: no file")
	}
	what := "update file " + f.Id
	id, ok := assetKey(f.Id)
	if !ok {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if err := store.CheckFileRecord(f); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	metadata, err := fileMetadata(f.Metadata)
	if err != nil {
		return fmt.Errorf("%s: metadata: %w", what, err)
	}

	s.Lock()
	defer s.Unlock()
	current := s.files[id]
	if current == nil {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if !slices.Contains(store.FileStatusesBefore(f.Status), current.Status) {
		return fmt.Errorf("%s: a file that is %s cannot become %s: %w", what, current.Status, f.Status, store.ErrInvalidState)
	}
	// what says where the file belongs stays as it is stored
	updated := copyFile(current)
	updated.Status = f.Status
	updated.FileName = f.FileName
	updated.ContentType = copyOrNil(f.ContentType)
	updated.SizeBytes = copyOrNil(f.SizeBytes)
	updated.Sha256 = copyOrNil(f.Sha256)
	updated.Metadata = metadata
	updated.UploadProtocol = copyOrNil(f.UploadProtocol)
	updated.UploadedAt = optionalFileTime(f.UploadedAt)
	updated.ExpiresAt = optionalFileTime(f.ExpiresAt)
	updated.DeletedAt = optionalFileTime(f.DeletedAt)
	s.files[id] = updated
	*f = *copyFile(updated)
	return nil
}

// compareFilesNewestFirst orders the files of a list: the newest first, then by id, the
// last first. The canonical text of a UUID sorts like its bytes.
func compareFilesNewestFirst(a, b *store.FileRecord) int {
	return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), strings.Compare(b.Id, a.Id))
}

func (s *Store) ListFiles(_ context.Context, filter store.FileFilter) ([]*store.FileRecord, string, error) {
	afterCreated, afterId, first, err := store.DecodeFileCursor(filter.Page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("list files: %w", err)
	}
	orgs, err := orgIdSet(filter.OrgIds)
	if err != nil {
		return nil, "", fmt.Errorf("list files: %w", err)
	}
	inheritedFrom, err := orgIdSet(filter.InheritedFromOrgIds)
	if err != nil {
		return nil, "", fmt.Errorf("list files: %w", err)
	}
	after := &store.FileRecord{Id: afterId, CreatedAt: afterCreated}

	s.Lock()
	defer s.Unlock()
	var matching []*store.FileRecord
	for _, f := range s.files {
		switch {
		// of the orgs above the caller only the kinds that are inherited
		case !orgs[f.OrgId] && (!inheritedFrom[f.OrgId] || !f.Kind.Inherited()),
			filter.Kind != nil && f.Kind != *filter.Kind,
			filter.Status != nil && f.Status != *filter.Status,
			filter.StationKey != nil && (f.StationKey == nil || *f.StationKey != *filter.StationKey),
			!first && compareFilesNewestFirst(f, after) <= 0:
			continue
		}
		matching = append(matching, f)
	}
	slices.SortFunc(matching, compareFilesNewestFirst)

	limit := filter.Page.EffectiveLimit()
	nextCursor := ""
	if len(matching) > limit {
		matching = matching[:limit]
		last := matching[limit-1]
		nextCursor = store.EncodeFileCursor(last.CreatedAt, last.Id)
	}
	files := make([]*store.FileRecord, len(matching))
	for i, f := range matching {
		files[i] = copyFile(f)
	}
	return files, nextCursor, nil
}

func (s *Store) ListExpiredFiles(_ context.Context, now time.Time, limit int) ([]*store.FileRecord, error) {
	now = store.FileTimestamp(now)

	s.Lock()
	defer s.Unlock()
	var expired []*store.FileRecord
	for _, f := range s.files {
		if f.Status != store.FileStatusDeleted && f.ExpiresAt != nil && !f.ExpiresAt.After(now) {
			expired = append(expired, f)
		}
	}
	slices.SortFunc(expired, func(a, b *store.FileRecord) int {
		return cmp.Or(a.ExpiresAt.Compare(*b.ExpiresAt), strings.Compare(a.Id, b.Id))
	})
	if limit = expiredFilesLimit(limit); len(expired) > limit {
		expired = expired[:limit]
	}
	files := make([]*store.FileRecord, len(expired))
	for i, f := range expired {
		files[i] = copyFile(f)
	}
	return files, nil
}

func (s *Store) CreateFileCredential(_ context.Context, c *store.FileCredential) error {
	if err := store.CheckFileCredential(c); err != nil {
		return fmt.Errorf("create file credential: %w", err)
	}
	// CheckFileCredential has seen that the ids are UUIDs
	id, err := newAssetKey(c.Id)
	if err != nil {
		return fmt.Errorf("create file credential: invalid id: %w", err)
	}
	fileId, ok := assetKey(c.FileId)
	if !ok {
		return fmt.Errorf("create file credential: invalid file id")
	}
	orgId, err := canonicalOrgId(c.OrgId)
	if err != nil {
		return fmt.Errorf("create file credential: %w", err)
	}
	commandId, err := optionalAssetKey(c.CommandId)
	if err != nil {
		return fmt.Errorf("create file credential: invalid command id: %w", err)
	}
	what := "create credential for file " + fileId

	s.Lock()
	defer s.Unlock()
	if s.files[fileId] == nil {
		return fmt.Errorf("%s: no such file: %w", what, store.ErrNotFound)
	}
	if _, found := s.fileCredentials[id]; found {
		return fmt.Errorf("%s: the id is taken: %w", what, store.ErrAlreadyExists)
	}
	if _, found := s.fileCredentialUsernames[c.Username]; found {
		return fmt.Errorf("%s: the user name is taken: %w", what, store.ErrAlreadyExists)
	}
	stored := copyFileCredential(c)
	stored.Id = id
	stored.FileId = fileId
	stored.OrgId = orgId
	stored.CommandId = commandId
	stored.ExpiresAt = store.FileTimestamp(c.ExpiresAt)
	stored.CreatedAt = store.FileTimestamp(c.CreatedAt)
	if c.CreatedAt.IsZero() {
		stored.CreatedAt = store.FileTimestamp(s.clock.Now())
	}
	s.fileCredentials[id] = stored
	s.fileCredentialUsernames[stored.Username] = id
	*c = *copyFileCredential(stored)
	return nil
}

func (s *Store) GetFileCredentialByUsername(_ context.Context, username string) (*store.FileCredential, error) {
	s.Lock()
	defer s.Unlock()
	id, found := s.fileCredentialUsernames[username]
	if !found {
		return nil, fmt.Errorf("get file credential by user name: %w", store.ErrNotFound)
	}
	return copyFileCredential(s.fileCredentials[id]), nil
}

func (s *Store) MarkFileCredentialUsed(_ context.Context, id string, at time.Time) error {
	what := "mark file credential " + id + " used"
	key, ok := assetKey(id)
	if !ok {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	at = store.FileTimestamp(at)

	s.Lock()
	defer s.Unlock()
	current := s.fileCredentials[key]
	if current == nil {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if current.UsedAt != nil || current.SecretHash == nil || !current.ExpiresAt.After(at) {
		return fmt.Errorf("%s: it was used or revoked, or it has expired: %w", what, store.ErrInvalidState)
	}
	used := copyFileCredential(current)
	used.UsedAt = &at
	used.SecretHash = nil
	s.fileCredentials[key] = used
	return nil
}

func (s *Store) RevokeFileCredentials(_ context.Context, fileId string, purpose store.FileCredentialPurpose, commandId *string) (int, error) {
	id, ok := assetKey(fileId)
	if !ok {
		// an id that is not a UUID names no file: it has no credentials
		return 0, nil
	}
	command, err := optionalAssetKey(commandId)
	if err != nil {
		return 0, fmt.Errorf("revoke %s credentials of file %s: invalid command id: %w", purpose, fileId, err)
	}

	s.Lock()
	defer s.Unlock()
	revoked := 0
	for key, c := range s.fileCredentials {
		sameCommand := (command == nil && c.CommandId == nil) || (command != nil && c.CommandId != nil && *command == *c.CommandId)
		if c.FileId != id || c.Purpose != purpose || !sameCommand || c.UsedAt != nil || c.SecretHash == nil {
			continue
		}
		withoutHash := copyFileCredential(c)
		withoutHash.SecretHash = nil
		s.fileCredentials[key] = withoutHash
		revoked++
	}
	return revoked, nil
}

func (s *Store) DeleteExpiredFileCredentials(_ context.Context, before time.Time, limit int) (int, error) {
	before = store.FileTimestamp(before)

	s.Lock()
	defer s.Unlock()
	var expired []*store.FileCredential
	for _, c := range s.fileCredentials {
		if c.ExpiresAt.Before(before) {
			expired = append(expired, c)
		}
	}
	slices.SortFunc(expired, func(a, b *store.FileCredential) int {
		return cmp.Or(a.ExpiresAt.Compare(b.ExpiresAt), strings.Compare(a.Id, b.Id))
	})
	if limit = expiredFilesLimit(limit); len(expired) > limit {
		expired = expired[:limit]
	}
	for _, c := range expired {
		delete(s.fileCredentials, c.Id)
		delete(s.fileCredentialUsernames, c.Username)
	}
	return len(expired), nil
}
