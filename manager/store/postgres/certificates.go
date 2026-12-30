// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

// SetCertificate stores a PEM certificate of the org in the database
func (s *Store) SetCertificate(ctx context.Context, orgId, pemCertificate string) error {
	org, err := pgUUID(orgId)
	if err != nil {
		return fmt.Errorf("failed to set certificate: invalid org id %q: %w", orgId, err)
	}

	certificateHash, err := store.CertificateHash(pemCertificate)
	if err != nil {
		return fmt.Errorf("failed to set certificate: %w", err)
	}

	params := SetCertificateParams{
		CertificateHash: certificateHash,
		CertificateType: "PEM", // Default type
		CertificateData: pemCertificate,
		OrgID:           org,
	}

	_, err = s.writeQueries(ctx).SetCertificate(ctx, params)
	if err != nil {
		return fmt.Errorf("failed to set certificate: %w", err)
	}

	return nil
}

// LookupCertificate retrieves a certificate by its hash, whatever org it belongs to
func (s *Store) LookupCertificate(ctx context.Context, certificateHash string) (string, error) {
	cert, err := s.readQueries(ctx).GetCertificate(ctx, certificateHash)
	if err != nil {
		if err == pgx.ErrNoRows {
			return "", nil
		}
		return "", fmt.Errorf("failed to lookup certificate: %w", err)
	}

	return cert.CertificateData, nil
}

// LookupCertificateForOrgs retrieves a certificate of one of the orgs by its hash
func (s *Store) LookupCertificateForOrgs(ctx context.Context, orgIds []string, certificateHash string) (string, error) {
	orgs, err := orgIdArray(orgIds)
	if err != nil {
		return "", fmt.Errorf("failed to lookup certificate: %w", err)
	}
	cert, err := s.readQueries(ctx).GetCertificateForOrgs(ctx, GetCertificateForOrgsParams{
		CertificateHash: certificateHash,
		OrgIds:          orgs,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("failed to lookup certificate: %w", err)
	}

	return cert.CertificateData, nil
}

// DeleteCertificate removes a certificate of the orgs from the database
func (s *Store) DeleteCertificate(ctx context.Context, orgIds []string, certificateHash string) error {
	orgs, err := orgIdArray(orgIds)
	if err != nil {
		return fmt.Errorf("failed to delete certificate: %w", err)
	}
	err = s.writeQueries(ctx).DeleteCertificate(ctx, DeleteCertificateParams{
		CertificateHash: certificateHash,
		OrgIds:          orgs,
	})
	if err != nil {
		return fmt.Errorf("failed to delete certificate: %w", err)
	}

	return nil
}
