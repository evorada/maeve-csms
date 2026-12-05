// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"fmt"
	"time"

	"github.com/thoughtworks/maeve-csms/manager/store"
)

// The Firestore backend keeps no station PKI: it has no tenants, and so no trust anchors
// of a tenant. WithTenantCALock does not run its function.

func (s *Store) AddPlatformIssuingCA(context.Context, *store.PlatformIssuingCA) error {
	return fmt.Errorf("AddPlatformIssuingCA: %w", store.ErrNotImplemented)
}

func (s *Store) ListPlatformIssuingCAs(context.Context) ([]*store.PlatformIssuingCA, error) {
	return nil, fmt.Errorf("ListPlatformIssuingCAs: %w", store.ErrNotImplemented)
}

func (s *Store) GetPlatformIssuingCA(context.Context, string) (*store.PlatformIssuingCA, error) {
	return nil, fmt.Errorf("GetPlatformIssuingCA: %w", store.ErrNotImplemented)
}

func (s *Store) GetActivePlatformIssuingCA(context.Context) (*store.PlatformIssuingCA, error) {
	return nil, fmt.Errorf("GetActivePlatformIssuingCA: %w", store.ErrNotImplemented)
}

func (s *Store) SetActivePlatformIssuingCA(context.Context, string) error {
	return fmt.Errorf("SetActivePlatformIssuingCA: %w", store.ErrNotImplemented)
}

func (s *Store) RevokePlatformIssuingCA(context.Context, string, time.Time) (bool, error) {
	return false, fmt.Errorf("RevokePlatformIssuingCA: %w", store.ErrNotImplemented)
}

func (s *Store) AddTrustAnchor(context.Context, *store.TrustAnchor) error {
	return fmt.Errorf("AddTrustAnchor: %w", store.ErrNotImplemented)
}

func (s *Store) AddSigningIntermediate(context.Context, *store.TrustAnchor) error {
	return fmt.Errorf("AddSigningIntermediate: %w", store.ErrNotImplemented)
}

func (s *Store) GetTrustAnchor(context.Context, string, string) (*store.TrustAnchor, error) {
	return nil, fmt.Errorf("GetTrustAnchor: %w", store.ErrNotImplemented)
}

func (s *Store) ListTrustAnchors(context.Context, string) ([]*store.TrustAnchor, error) {
	return nil, fmt.Errorf("ListTrustAnchors: %w", store.ErrNotImplemented)
}

func (s *Store) DeleteTrustAnchor(context.Context, string, string) error {
	return fmt.Errorf("DeleteTrustAnchor: %w", store.ErrNotImplemented)
}

func (s *Store) SetSigningIntermediate(context.Context, string, string) error {
	return fmt.Errorf("SetSigningIntermediate: %w", store.ErrNotImplemented)
}

func (s *Store) GetSigningIntermediate(context.Context, string) (*store.TrustAnchor, error) {
	return nil, fmt.Errorf("GetSigningIntermediate: %w", store.ErrNotImplemented)
}

func (s *Store) RevokeTrustAnchor(context.Context, string, string, string, time.Time) (bool, error) {
	return false, fmt.Errorf("RevokeTrustAnchor: %w", store.ErrNotImplemented)
}

func (s *Store) ListTrustAnchorsByIssuingCA(context.Context, string, store.PageRequest) ([]*store.TrustAnchor, string, error) {
	return nil, "", fmt.Errorf("ListTrustAnchorsByIssuingCA: %w", store.ErrNotImplemented)
}

func (s *Store) ListSigningIntermediatesExpiringBefore(context.Context, time.Time, store.PageRequest) ([]*store.TrustAnchor, string, error) {
	return nil, "", fmt.Errorf("ListSigningIntermediatesExpiringBefore: %w", store.ErrNotImplemented)
}

func (s *Store) ListOrgsWithoutSigningIntermediate(context.Context, store.PageRequest) ([]string, string, error) {
	return nil, "", fmt.Errorf("ListOrgsWithoutSigningIntermediate: %w", store.ErrNotImplemented)
}

func (s *Store) WithTenantCALock(context.Context, string, func(ctx context.Context) error) error {
	return fmt.Errorf("WithTenantCALock: %w", store.ErrNotImplemented)
}

func (s *Store) RecordIssuedCertificate(context.Context, *store.IssuedCertificate) error {
	return fmt.Errorf("RecordIssuedCertificate: %w", store.ErrNotImplemented)
}

func (s *Store) GetIssuedCertificate(context.Context, string, string) (*store.IssuedCertificate, error) {
	return nil, fmt.Errorf("GetIssuedCertificate: %w", store.ErrNotImplemented)
}

func (s *Store) ListIssuedCertificates(context.Context, string, string, store.PageRequest) ([]*store.IssuedCertificate, string, error) {
	return nil, "", fmt.Errorf("ListIssuedCertificates: %w", store.ErrNotImplemented)
}

func (s *Store) RevokeIssuedCertificate(context.Context, string, string, string, string, time.Time) (bool, error) {
	return false, fmt.Errorf("RevokeIssuedCertificate: %w", store.ErrNotImplemented)
}

func (s *Store) ListRevokedCertificates(context.Context, string, time.Time) ([]*store.IssuedCertificate, error) {
	return nil, fmt.Errorf("ListRevokedCertificates: %w", store.ErrNotImplemented)
}
