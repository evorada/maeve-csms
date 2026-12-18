// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// fileTimestamptz returns a time as the file store keeps it, or NULL for the zero time.
func fileTimestamptz(t time.Time) pgtype.Timestamptz {
	if t.IsZero() {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: store.FileTimestamp(t), Valid: true}
}

func optionalFileTimestamptz(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return fileTimestamptz(*t)
}

// fileMetadata returns the metadata to store: {} when the file has none.
func fileMetadata(metadata json.RawMessage) []byte {
	if len(metadata) == 0 {
		return []byte(`{}`)
	}
	return metadata
}

func fileUploadProtocol(protocol *store.TransferProtocol) pgtype.Text {
	if protocol == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: string(*protocol), Valid: true}
}

func fileFromRow(row File) *store.FileRecord {
	f := &store.FileRecord{
		Id:          uuidString(row.ID),
		OrgId:       uuidString(row.OrgID),
		Kind:        store.FileKind(row.Kind),
		Status:      store.FileStatus(row.Status),
		ObjectKey:   row.ObjectKey,
		FileName:    row.FileName,
		ContentType: fromPgText(row.ContentType),
		SizeBytes:   fromNullInt64(row.SizeBytes),
		Sha256:      fromPgText(row.Sha256),
		Metadata:    json.RawMessage(row.Metadata),
		StationKey:  fromPgText(row.StationKey),
		CommandId:   optionalUUIDString(row.CommandID),
		CreatedBy:   fromPgText(row.CreatedBy),
		Jti:         fromPgText(row.Jti),
		CreatedAt:   fromPgTimestamptz(row.CreatedAt),
		UploadedAt:  fromNullTimestamptz(row.UploadedAt),
		ExpiresAt:   fromNullTimestamptz(row.ExpiresAt),
		DeletedAt:   fromNullTimestamptz(row.DeletedAt),
	}
	if row.UploadProtocol.Valid {
		protocol := store.TransferProtocol(row.UploadProtocol.String)
		f.UploadProtocol = &protocol
	}
	for _, t := range []*time.Time{f.UploadedAt, f.ExpiresAt, f.DeletedAt} {
		if t != nil {
			*t = t.UTC()
		}
	}
	return f
}

func filesFromRows(rows []File) []*store.FileRecord {
	files := make([]*store.FileRecord, len(rows))
	for i, row := range rows {
		files[i] = fileFromRow(row)
	}
	return files
}

func fileCredentialFromRow(row FileCredential) *store.FileCredential {
	c := &store.FileCredential{
		Id:         uuidString(row.ID),
		FileId:     uuidString(row.FileID),
		OrgId:      uuidString(row.OrgID),
		StationKey: fromPgText(row.StationKey),
		CommandId:  optionalUUIDString(row.CommandID),
		Purpose:    store.FileCredentialPurpose(row.Purpose),
		Protocol:   store.TransferProtocol(row.Protocol),
		Username:   row.Username,
		SecretHash: fromPgText(row.SecretHash),
		ExpiresAt:  fromPgTimestamptz(row.ExpiresAt),
		UsedAt:     fromNullTimestamptz(row.UsedAt),
		CreatedAt:  fromPgTimestamptz(row.CreatedAt),
	}
	if c.UsedAt != nil {
		*c.UsedAt = c.UsedAt.UTC()
	}
	return c
}

// expiredFilesLimit clamps the limit of a retention query to 1 to store.MaxExpiredFiles.
func expiredFilesLimit(limit int) int32 {
	return int32(min(max(limit, 1), store.MaxExpiredFiles)) // #nosec G115 -- clamped to 1..1000
}

// CreateFile stores a record that store.CheckFileRecord accepts. What it is given is
// checked before anything is sent, and a file that exists already makes no statement
// fail, so that a call that is refused leaves a transaction of the caller usable.
func (s *Store) CreateFile(ctx context.Context, f *store.FileRecord) error {
	if err := store.CheckFileRecord(f); err != nil {
		return fmt.Errorf("create file: %w", err)
	}
	// CheckFileRecord has seen that the ids are UUIDs
	id, err := newAssetId(f.Id)
	if err != nil {
		return fmt.Errorf("create file: invalid id: %w", err)
	}
	orgId, err := pgUUID(f.OrgId)
	if err != nil {
		return fmt.Errorf("create file: invalid org id: %w", err)
	}
	commandId, err := optionalUUID(f.CommandId)
	if err != nil {
		return fmt.Errorf("create file: invalid command id: %w", err)
	}

	row, err := s.writeQueries(ctx).InsertFile(ctx, InsertFileParams{
		ID:             id,
		OrgID:          orgId,
		Kind:           string(f.Kind),
		Status:         string(f.Status),
		ObjectKey:      f.ObjectKey,
		FileName:       f.FileName,
		ContentType:    toPgText(f.ContentType),
		SizeBytes:      toNullInt64(f.SizeBytes),
		Sha256:         toPgText(f.Sha256),
		Metadata:       fileMetadata(f.Metadata),
		StationKey:     toPgText(f.StationKey),
		CommandID:      commandId,
		UploadProtocol: fileUploadProtocol(f.UploadProtocol),
		CreatedBy:      toPgText(f.CreatedBy),
		Jti:            toPgText(f.Jti),
		CreatedAt:      fileTimestamptz(f.CreatedAt),
		UploadedAt:     optionalFileTimestamptz(f.UploadedAt),
		ExpiresAt:      optionalFileTimestamptz(f.ExpiresAt),
		DeletedAt:      optionalFileTimestamptz(f.DeletedAt),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// the insert does nothing when the file exists (ON CONFLICT DO NOTHING)
		return fmt.Errorf("create file %s: the id or the object key is taken: %w", uuidString(id), store.ErrAlreadyExists)
	}
	if err != nil {
		return fmt.Errorf("create file: %w", err)
	}
	*f = *fileFromRow(row)
	return nil
}

// GetFile reads from the primary: what is done with a file depends on its status, and a
// file that was created a moment ago must be found.
func (s *Store) GetFile(ctx context.Context, id string) (*store.FileRecord, error) {
	fileId, ok := assetId(id)
	if !ok {
		// an id that is not a UUID names no file
		return nil, fmt.Errorf("get file %q: %w", id, store.ErrNotFound)
	}
	row, err := s.writeQueries(ctx).GetFile(ctx, fileId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("get file %s: %w", id, store.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get file %s: %w", id, err)
	}
	return fileFromRow(row), nil
}

// UpdateFile writes what can change of a file in one statement that names the statuses
// from which the new status can be reached: the database decides which of two writers
// moves a file, and the other one updates nothing.
func (s *Store) UpdateFile(ctx context.Context, f *store.FileRecord) error {
	if f == nil {
		return errors.New("update file: no file")
	}
	what := "update file " + f.Id
	fileId, ok := assetId(f.Id)
	if !ok {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	if err := store.CheckFileRecord(f); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	allowedFrom := store.FileStatusesBefore(f.Status)
	from := make([]string, len(allowedFrom))
	for i, status := range allowedFrom {
		from[i] = string(status)
	}

	q := s.writeQueries(ctx)
	row, err := q.UpdateFile(ctx, UpdateFileParams{
		ID:             fileId,
		AllowedFrom:    from,
		Status:         string(f.Status),
		FileName:       f.FileName,
		ContentType:    toPgText(f.ContentType),
		SizeBytes:      toNullInt64(f.SizeBytes),
		Sha256:         toPgText(f.Sha256),
		Metadata:       fileMetadata(f.Metadata),
		UploadProtocol: fileUploadProtocol(f.UploadProtocol),
		UploadedAt:     optionalFileTimestamptz(f.UploadedAt),
		ExpiresAt:      optionalFileTimestamptz(f.ExpiresAt),
		DeletedAt:      optionalFileTimestamptz(f.DeletedAt),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		current, getErr := q.GetFile(ctx, fileId)
		switch {
		case errors.Is(getErr, pgx.ErrNoRows):
			return fmt.Errorf("%s: %w", what, store.ErrNotFound)
		case getErr != nil:
			return fmt.Errorf("%s: %w", what, getErr)
		default:
			return fmt.Errorf("%s: a file that is %s cannot become %s: %w", what, current.Status, f.Status, store.ErrInvalidState)
		}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	*f = *fileFromRow(row)
	return nil
}

func (s *Store) ListFiles(ctx context.Context, filter store.FileFilter) ([]*store.FileRecord, string, error) {
	afterCreated, afterId, first, err := store.DecodeFileCursor(filter.Page.Cursor)
	if err != nil {
		return nil, "", fmt.Errorf("list files: %w", err)
	}
	orgs, err := orgIdArray(filter.OrgIds)
	if err != nil {
		return nil, "", fmt.Errorf("list files: %w", err)
	}
	inheritedFrom, err := orgIdArray(filter.InheritedFromOrgIds)
	if err != nil {
		return nil, "", fmt.Errorf("list files: %w", err)
	}
	if len(orgs) == 0 && len(inheritedFrom) == 0 {
		return []*store.FileRecord{}, "", nil
	}
	// the kinds that the orgs below an owner may use: the one place that says which they
	// are is store.FileKind.Inherited
	inheritedKinds := []string{}
	for _, kind := range store.FileKinds() {
		if kind.Inherited() {
			inheritedKinds = append(inheritedKinds, string(kind))
		}
	}
	limit := filter.Page.EffectiveLimit()
	// one more row than the page tells whether there is a next page
	rowLimit, err := safeIntToInt32(limit + 1)
	if err != nil {
		return nil, "", fmt.Errorf("list files: %w", err)
	}
	params := ListFilesParams{
		OrgIds:         orgs,
		InheritedKinds: inheritedKinds,
		InheritedFrom:  inheritedFrom,
		StationKey:     toPgText(filter.StationKey),
		FirstPage:      first,
		AfterCreated:   pgtype.Timestamptz{Time: afterCreated, Valid: true},
		RowLimit:       rowLimit,
	}
	if filter.Kind != nil {
		params.Kind = pgtype.Text{String: string(*filter.Kind), Valid: true}
	}
	if filter.Status != nil {
		params.Status = pgtype.Text{String: string(*filter.Status), Valid: true}
	}
	if !first {
		if params.AfterID, err = pgUUID(afterId); err != nil {
			return nil, "", fmt.Errorf("list files: %w", err)
		}
	}

	rows, err := s.readQueries(ctx).ListFiles(ctx, params)
	if err != nil {
		return nil, "", fmt.Errorf("list files: %w", err)
	}

	nextCursor := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		nextCursor = store.EncodeFileCursor(fromPgTimestamptz(last.CreatedAt), uuidString(last.ID))
	}
	return filesFromRows(rows), nextCursor, nil
}

// ListExpiredFiles reads from the primary: the retention acts on what it finds.
func (s *Store) ListExpiredFiles(ctx context.Context, now time.Time, limit int) ([]*store.FileRecord, error) {
	rows, err := s.writeQueries(ctx).ListExpiredFiles(ctx, ListExpiredFilesParams{
		Now:      pgtype.Timestamptz{Time: store.FileTimestamp(now), Valid: true},
		RowLimit: expiredFilesLimit(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list expired files: %w", err)
	}
	return filesFromRows(rows), nil
}

// CreateFileCredential stores a credential that store.CheckFileCredential accepts. The
// insert selects the file, so that a credential for a file that does not exist, like one
// with a user name that is taken, makes no statement fail: a call that is refused leaves
// a transaction of the caller usable.
func (s *Store) CreateFileCredential(ctx context.Context, c *store.FileCredential) error {
	if err := store.CheckFileCredential(c); err != nil {
		return fmt.Errorf("create file credential: %w", err)
	}
	// CheckFileCredential has seen that the ids are UUIDs
	id, err := newAssetId(c.Id)
	if err != nil {
		return fmt.Errorf("create file credential: invalid id: %w", err)
	}
	fileId, err := pgUUID(c.FileId)
	if err != nil {
		return fmt.Errorf("create file credential: invalid file id: %w", err)
	}
	orgId, err := pgUUID(c.OrgId)
	if err != nil {
		return fmt.Errorf("create file credential: invalid org id: %w", err)
	}
	commandId, err := optionalUUID(c.CommandId)
	if err != nil {
		return fmt.Errorf("create file credential: invalid command id: %w", err)
	}
	what := "create credential for file " + uuidString(fileId)

	q := s.writeQueries(ctx)
	row, err := q.InsertFileCredential(ctx, InsertFileCredentialParams{
		ID:         id,
		FileID:     fileId,
		OrgID:      orgId,
		StationKey: toPgText(c.StationKey),
		CommandID:  commandId,
		Purpose:    string(c.Purpose),
		Protocol:   string(c.Protocol),
		Username:   c.Username,
		SecretHash: toPgText(c.SecretHash),
		ExpiresAt:  pgtype.Timestamptz{Time: store.FileTimestamp(c.ExpiresAt), Valid: true},
		CreatedAt:  fileTimestamptz(c.CreatedAt),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// nothing was inserted: there is no such file, or the credential exists
		// (ON CONFLICT DO NOTHING)
		if _, getErr := q.GetFile(ctx, fileId); errors.Is(getErr, pgx.ErrNoRows) {
			return fmt.Errorf("%s: no such file: %w", what, store.ErrNotFound)
		} else if getErr != nil {
			return fmt.Errorf("%s: %w", what, getErr)
		}
		return fmt.Errorf("%s: the id or the user name is taken: %w", what, store.ErrAlreadyExists)
	}
	if isForeignKeyViolation(err) {
		// the file was deleted while the credential was inserted
		return fmt.Errorf("%s: no such file: %w", what, store.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	*c = *fileCredentialFromRow(row)
	return nil
}

// GetFileCredentialByUsername reads from the primary: a login must see a credential that
// was created or revoked a moment ago.
func (s *Store) GetFileCredentialByUsername(ctx context.Context, username string) (*store.FileCredential, error) {
	row, err := s.writeQueries(ctx).GetFileCredentialByUsername(ctx, username)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("get file credential by user name: %w", store.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("get file credential by user name: %w", err)
	}
	return fileCredentialFromRow(row), nil
}

func (s *Store) MarkFileCredentialUsed(ctx context.Context, id string, at time.Time) error {
	what := "mark file credential " + id + " used"
	credentialId, ok := assetId(id)
	if !ok {
		return fmt.Errorf("%s: %w", what, store.ErrNotFound)
	}
	q := s.writeQueries(ctx)
	updated, err := q.MarkFileCredentialUsed(ctx, MarkFileCredentialUsedParams{
		ID:     credentialId,
		UsedAt: pgtype.Timestamptz{Time: store.FileTimestamp(at), Valid: true},
	})
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if updated == 0 {
		if _, getErr := q.GetFileCredential(ctx, credentialId); errors.Is(getErr, pgx.ErrNoRows) {
			return fmt.Errorf("%s: %w", what, store.ErrNotFound)
		} else if getErr != nil {
			return fmt.Errorf("%s: %w", what, getErr)
		}
		return fmt.Errorf("%s: it was used or revoked, or it has expired: %w", what, store.ErrInvalidState)
	}
	return nil
}

func (s *Store) RevokeFileCredentials(ctx context.Context, fileId string, purpose store.FileCredentialPurpose, commandId *string) (int, error) {
	id, ok := assetId(fileId)
	if !ok {
		// an id that is not a UUID names no file: it has no credentials
		return 0, nil
	}
	what := "revoke " + string(purpose) + " credentials of file " + fileId
	command, err := optionalUUID(commandId)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid command id: %w", what, err)
	}
	revoked, err := s.writeQueries(ctx).RevokeFileCredentials(ctx, RevokeFileCredentialsParams{
		FileID:    id,
		Purpose:   string(purpose),
		CommandID: command,
	})
	if err != nil {
		return 0, fmt.Errorf("%s: %w", what, err)
	}
	return int(revoked), nil
}

func (s *Store) DeleteExpiredFileCredentials(ctx context.Context, before time.Time, limit int) (int, error) {
	deleted, err := s.writeQueries(ctx).DeleteExpiredFileCredentials(ctx, DeleteExpiredFileCredentialsParams{
		Before:   pgtype.Timestamptz{Time: store.FileTimestamp(before), Valid: true},
		RowLimit: expiredFilesLimit(limit),
	})
	if err != nil {
		return 0, fmt.Errorf("delete expired file credentials: %w", err)
	}
	return int(deleted), nil
}
