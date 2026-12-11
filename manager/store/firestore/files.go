// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend keeps no file records: the file store cannot be enabled on it.

func (s *Store) CreateFile(context.Context, *store.FileRecord) error {
	return fmt.Errorf("CreateFile: %w", store.ErrNotImplemented)
}

func (s *Store) GetFile(context.Context, string) (*store.FileRecord, error) {
	return nil, fmt.Errorf("GetFile: %w", store.ErrNotImplemented)
}

func (s *Store) UpdateFile(context.Context, *store.FileRecord) error {
	return fmt.Errorf("UpdateFile: %w", store.ErrNotImplemented)
}

func (s *Store) ListFiles(context.Context, store.FileFilter) ([]*store.FileRecord, string, error) {
	return nil, "", fmt.Errorf("ListFiles: %w", store.ErrNotImplemented)
}

func (s *Store) ListExpiredFiles(context.Context, time.Time, int) ([]*store.FileRecord, error) {
	return nil, fmt.Errorf("ListExpiredFiles: %w", store.ErrNotImplemented)
}

func (s *Store) CreateFileCredential(context.Context, *store.FileCredential) error {
	return fmt.Errorf("CreateFileCredential: %w", store.ErrNotImplemented)
}

func (s *Store) GetFileCredentialByUsername(context.Context, string) (*store.FileCredential, error) {
	return nil, fmt.Errorf("GetFileCredentialByUsername: %w", store.ErrNotImplemented)
}

func (s *Store) MarkFileCredentialUsed(context.Context, string, time.Time) error {
	return fmt.Errorf("MarkFileCredentialUsed: %w", store.ErrNotImplemented)
}

func (s *Store) RevokeFileCredentials(context.Context, string, store.FileCredentialPurpose, *string) (int, error) {
	return 0, fmt.Errorf("RevokeFileCredentials: %w", store.ErrNotImplemented)
}

func (s *Store) DeleteExpiredFileCredentials(context.Context, time.Time, int) (int, error) {
	return 0, fmt.Errorf("DeleteExpiredFileCredentials: %w", store.ErrNotImplemented)
}
