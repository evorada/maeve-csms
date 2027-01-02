// SPDX-License-Identifier: Apache-2.0

package firestore

import (
	"context"
	"fmt"

	"github.com/thoughtworks/maeve-csms/manager/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type certificate struct {
	PemCertificate string `firestore:"pem"`
}

// SetCertificate ignores the org: Firestore is single-tenant, it stores one certificate
// for each hash.
func (s *Store) SetCertificate(ctx context.Context, _, pemCertificate string) error {
	certificateHash, err := store.CertificateHash(pemCertificate)
	if err != nil {
		return err
	}
	csRef := s.client.Doc(fmt.Sprintf("Certificate/%s", certificateHash))
	_, err = csRef.Set(ctx, &certificate{
		PemCertificate: pemCertificate,
	})
	if err != nil {
		return err
	}
	return nil
}

func (s *Store) LookupCertificate(ctx context.Context, certificateHash string) (string, error) {
	csRef := s.client.Doc(fmt.Sprintf("Certificate/%s", certificateHash))
	snap, err := csRef.Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return "", nil
		}
		return "", fmt.Errorf("lookup certificate %s: %w", certificateHash, err)
	}
	var cert certificate
	if err = snap.DataTo(&cert); err != nil {
		return "", fmt.Errorf("lookup certificate %s: %w", certificateHash, err)
	}
	return cert.PemCertificate, nil
}

// LookupCertificateForOrgs ignores orgIds: Firestore is single-tenant.
func (s *Store) LookupCertificateForOrgs(ctx context.Context, _ []string, certificateHash string) (string, error) {
	return s.LookupCertificate(ctx, certificateHash)
}

// DeleteCertificate ignores orgIds: Firestore is single-tenant.
func (s *Store) DeleteCertificate(ctx context.Context, _ []string, certificateHash string) error {
	csRef := s.client.Doc(fmt.Sprintf("Certificate/%s", certificateHash))
	_, err := csRef.Delete(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil
		}
		return fmt.Errorf("delete certificate %s: %w", certificateHash, err)
	}

	return nil
}
