// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pinnedCertificate is a CA certificate with the serial number 0A1B2C3D4E5F. Its SHA-256
// fingerprint, as "openssl x509 -fingerprint -sha256" prints it, is
// DD:D8:0D:B3:1E:E6:51:C2:68:29:21:5E:A4:78:18:CA:B5:80:55:47:82:A9:C1:7F:5E:F6:36:14:0F:66:75:B1.
const pinnedCertificate = `-----BEGIN CERTIFICATE-----
MIIBazCCARCgAwIBAgIGChssPU5fMAoGCCqGSM49BAMCMBkxFzAVBgNVBAMMDlBp
bm5lZCBUZXN0IENBMCAXDTI2MTIwNTA5MjQwNVoYDzIxMjYxMTExMDkyNDA1WjAZ
MRcwFQYDVQQDDA5QaW5uZWQgVGVzdCBDQTBZMBMGByqGSM49AgEGCCqGSM49AwEH
A0IABCOLV9Mtkw2oMNLE4hyBt37UA/+xZOGw+B6ajWAaJZbjuzvICZsUm8m2AEQY
Of3K6arj1TkOoaeqGIoJJthNhZijQjBAMB0GA1UdDgQWBBTWQcs/NUXaNyP541eM
YHO1B85zFTAPBgNVHRMBAf8EBTADAQH/MA4GA1UdDwEB/wQEAwIBBjAKBggqhkjO
PQQDAgNJADBGAiEAlKvqTH+pwgPDFwL+t5c0QY/hFb0vGRdhEnq6/YCn2HwCIQD6
fnhUjlWs6dfYaT/K4cq899auPfxdsK6aooRf7sDV/w==
-----END CERTIFICATE-----
`

func parsePinnedCertificate(t *testing.T) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode([]byte(pinnedCertificate))
	require.NotNil(t, block)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return cert
}

// The manager names a revoked certificate by the fingerprint of the certificate that
// signed it and by its serial number. The gateway must write both exactly as the manager
// does, or no revoked certificate is ever found: the forms are pinned here against text
// that was not made by this code.
func TestFingerprintAndSerialNumberHaveTheFormOfTheManager(t *testing.T) {
	cert := parsePinnedCertificate(t)

	// the SHA-256 of the DER encoding: lowercase hex, no colons
	assert.Equal(t, "ddd80db31ee651c26829215ea47818cab580554782a9c17f5ef636140f6675b1", CertificateFingerprint(cert))
	// lowercase hex without the leading zero and without a prefix
	assert.Equal(t, "a1b2c3d4e5f", CertificateSerialNumber(cert))

	trust := NewTenantTrust("org-a", []*x509.Certificate{cert}, []RevokedCertificate{{
		IssuerFingerprint: "ddd80db31ee651c26829215ea47818cab580554782a9c17f5ef636140f6675b1",
		SerialNumber:      "a1b2c3d4e5f",
	}})
	assert.True(t, trust.IsRevoked(CertificateFingerprint(cert), CertificateSerialNumber(cert)))
}

func TestSerialNumberForms(t *testing.T) {
	for serial, want := range map[string]string{
		"1":    "1",
		"255":  "ff",
		"256":  "100",
		"4660": "1234",
		"340282366920938463463374607431768211455": "ffffffffffffffffffffffffffffffff",
	} {
		number, ok := new(big.Int).SetString(serial, 10)
		require.True(t, ok)
		assert.Equal(t, want, CertificateSerialNumber(&x509.Certificate{SerialNumber: number}))
	}
	assert.Equal(t, "", CertificateSerialNumber(&x509.Certificate{}), "a certificate without a serial number")
}

func newTestCA(t *testing.T, commonName string) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

func TestTenantTrust(t *testing.T) {
	first, second := newTestCA(t, "First CA"), newTestCA(t, "Second CA")
	trust := NewTenantTrust("org-a", []*x509.Certificate{first, nil, second}, []RevokedCertificate{
		{IssuerFingerprint: CertificateFingerprint(first), SerialNumber: "1f"},
	})

	assert.Equal(t, "org-a", trust.OrgId())
	assert.True(t, trust.HasAnchors())

	want := x509.NewCertPool()
	want.AddCert(first)
	want.AddCert(second)
	assert.True(t, want.Equal(trust.Roots()), "the anchors are the roots, and nothing else")

	assert.True(t, trust.IsRevoked(CertificateFingerprint(first), "1f"))
	assert.False(t, trust.IsRevoked(CertificateFingerprint(second), "1f"), "revoked under the CA that issued it only")
	assert.False(t, trust.IsRevoked(CertificateFingerprint(first), "1e"))
	assert.False(t, trust.IsRevoked(CertificateFingerprint(first), ""))
	assert.False(t, trust.IsRevoked("", "1f"))
	assert.False(t, trust.IsRevoked("", ""))
}

// The hex digits of a revoked certificate are compared without their case; nothing else
// is taken off: a serial number with leading zeros or spaces is another serial number.
func TestRevokedCertificatesAreComparedAsHexDigits(t *testing.T) {
	fingerprint := strings.Repeat("ab", 32)
	trust := NewTenantTrust("org-a", nil, []RevokedCertificate{
		{IssuerFingerprint: strings.ToUpper(fingerprint), SerialNumber: "1F"},
	})

	assert.True(t, trust.IsRevoked(fingerprint, "1f"))
	assert.True(t, trust.IsRevoked(strings.ToUpper(fingerprint), "1F"))
	assert.False(t, trust.IsRevoked(fingerprint, "01f"))
	assert.False(t, trust.IsRevoked(fingerprint, " 1f"))
	assert.False(t, trust.IsRevoked(fingerprint, "0x1f"))
	assert.False(t, trust.IsRevoked(fingerprint[:62], "1f"))
}

func TestTenantTrustWithoutAnchors(t *testing.T) {
	ca := newTestCA(t, "CA")
	for name, trust := range map[string]*TenantTrust{
		"no anchors":                NewTenantTrust("org-a", nil, nil),
		"an empty list":             NewTenantTrust("org-a", []*x509.Certificate{}, nil),
		"revoked certificates only": NewTenantTrust("org-a", nil, []RevokedCertificate{{IssuerFingerprint: CertificateFingerprint(ca), SerialNumber: "1"}}),
	} {
		t.Run(name, func(t *testing.T) {
			assert.False(t, trust.HasAnchors())
			assert.True(t, x509.NewCertPool().Equal(trust.Roots()))
		})
	}

	t.Run("anchors of which none can be used", func(t *testing.T) {
		// such an org has anchors: nothing takes their place, and it trusts nothing
		trust := newTenantTrust("org-a", true, nil, nil)
		assert.True(t, trust.HasAnchors())
		assert.True(t, x509.NewCertPool().Equal(trust.Roots()))
	})
}

// A nil trust is the trust of an org without anchors and without revoked certificates.
func TestNilTenantTrust(t *testing.T) {
	var trust *TenantTrust
	assert.Equal(t, "", trust.OrgId())
	assert.False(t, trust.HasAnchors())
	require.NotNil(t, trust.Roots(), "never nil: a chain verification without roots uses those of the operating system")
	assert.True(t, x509.NewCertPool().Equal(trust.Roots()))
	assert.False(t, trust.IsRevoked(strings.Repeat("ab", 32), "1"))
}

// The cache hands one trust to every connection of an org: no caller can change it, and
// it can be read from several goroutines.
func TestTenantTrustCannotBeChanged(t *testing.T) {
	first, second := newTestCA(t, "First CA"), newTestCA(t, "Second CA")
	anchors := []*x509.Certificate{first}
	revoked := []RevokedCertificate{{IssuerFingerprint: CertificateFingerprint(first), SerialNumber: "1"}}
	trust := NewTenantTrust("org-a", anchors, revoked)

	// what the caller does with its lists afterwards
	anchors[0] = second
	revoked[0].SerialNumber = "2"
	// and with the roots that it was given
	trust.Roots().AddCert(second)

	want := x509.NewCertPool()
	want.AddCert(first)
	assert.True(t, want.Equal(trust.Roots()))
	assert.True(t, trust.IsRevoked(CertificateFingerprint(first), "1"))
	assert.False(t, trust.IsRevoked(CertificateFingerprint(first), "2"))

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				roots := trust.Roots()
				roots.AddCert(second)
				assert.True(t, trust.HasAnchors())
				assert.True(t, trust.IsRevoked(CertificateFingerprint(first), "1"))
			}
		}()
	}
	wg.Wait()
	assert.True(t, want.Equal(trust.Roots()))
}
