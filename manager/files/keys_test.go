// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"strings"
	"testing"
	"testing/quick"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thoughtworks/maeve-csms/manager/files"
	"github.com/thoughtworks/maeve-csms/manager/store"
)

const (
	keyOrgId  = "0193b2d1-0000-7000-8000-00000000000a"
	keyFileId = "0193b2d1-0000-7000-8000-0000000000f1"
)

func TestSafeName(t *testing.T) {
	for name, want := range map[string]string{
		"firmware-1.2.3.bin":          "firmware-1.2.3.bin",
		"CS_01-diag.tar.gz":           "CS_01-diag.tar.gz",
		"my file (final).bin":         "my_file__final_.bin",
		"../../etc/passwd":            "_._etc_passwd",
		"..":                          "file",
		".":                           "file",
		"":                            "file",
		"...":                         "file",
		".hidden":                     "hidden",
		"..\\..\\boot.ini":            "_._boot.ini",
		"a/b":                         "a_b",
		"/":                           "file",
		"///":                         "file",
		"___":                         "file",
		"grüße.bin":                   "gr__e.bin",
		"日本.bin":                      "__.bin",
		"a\x00b\nc":                   "a_b_c",
		"%2e%2e%2f":                   "_2e_2e_2f",
		"a?b#c&d=e":                   "a_b_c_d_e",
		strings.Repeat("a", 300):      strings.Repeat("a", 100),
		".." + strings.Repeat("b", 5): "bbbbb",
		"fw..bin":                     "fw.bin",
		"a...b.c..":                   "a.b.c.",
		"a._.b":                       "a._.b",
	} {
		assert.Equal(t, want, files.SafeName(name), "%q", name)
	}

	t.Run("whatever the name: one segment that is not a dot segment", func(t *testing.T) {
		check := func(name string) bool {
			safe := files.SafeName(name)
			if safe == "" || len(safe) > 100 || strings.HasPrefix(safe, ".") || strings.Contains(safe, "..") {
				return false
			}
			for _, r := range safe {
				ok := r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'
				if !ok {
					return false
				}
			}
			return true
		}
		require.NoError(t, quick.Check(check, &quick.Config{MaxCount: 5000}))
		for _, name := range []string{"..", "../", "/..", "./.", "\x00", "..\x00", ". .", "‥", "．．", "..%2f"} {
			assert.True(t, check(name), "%q", name)
		}
	})
}

func TestValidKeyPrefix(t *testing.T) {
	for _, prefix := range []string{"", "maeve/", "prod/files/", "a.b_c-d/", "v1/"} {
		assert.True(t, files.ValidKeyPrefix(prefix), "%q", prefix)
	}
	for _, prefix := range []string{
		"maeve", "/", "/maeve/", "maeve//", "../", "a/../", "./", "a/./b/", ".hidden/", "a b/", "a\\b/",
		"a/b", "ä/", strings.Repeat("a", 200) + "/",
	} {
		assert.False(t, files.ValidKeyPrefix(prefix), "%q", prefix)
	}
}

func TestObjectKey(t *testing.T) {
	at := time.Date(2026, 3, 9, 23, 30, 0, 0, time.FixedZone("west", -5*3600))

	key, err := files.ObjectKey("", keyOrgId, store.FileKindFirmware, keyFileId, "fw 1.0.bin", at)
	require.NoError(t, err)
	// the month of the time in UTC
	assert.Equal(t, keyOrgId+"/firmware/2026/03/"+keyFileId+"/fw_1.0.bin", key)

	key, err = files.ObjectKey("prod/files/", strings.ToUpper(keyOrgId), store.FileKindDiagnostics, strings.ToUpper(keyFileId), "x", at)
	require.NoError(t, err)
	assert.Equal(t, "prod/files/"+keyOrgId+"/diagnostics/2026/03/"+keyFileId+"/x", key)

	t.Run("whatever the name of the file, the key stays under the org", func(t *testing.T) {
		for _, name := range []string{"../../../other-org/firmware/x", "..", "/abs", "a/../../b", "", "\x00", "..\\.."} {
			for _, prefix := range []string{"", "p/"} {
				key, err := files.ObjectKey(prefix, keyOrgId, store.FileKindLog, keyFileId, name, at)
				require.NoError(t, err)
				require.True(t, strings.HasPrefix(key, prefix+keyOrgId+"/log/2026/03/"+keyFileId+"/"), key)
				segments := strings.Split(key, "/")
				assert.Len(t, segments, 6+strings.Count(prefix, "/"), "the name adds one segment: %s", key)
				for _, segment := range segments {
					assert.NotContains(t, []string{"", ".", ".."}, segment, key)
				}
				assert.LessOrEqual(t, len(key), store.MaxFileObjectKeyLength)
			}
		}
	})

	t.Run("refuses what is not an org, a file, a kind or a prefix", func(t *testing.T) {
		for name, build := range map[string]func() (string, error){
			"org":       func() (string, error) { return files.ObjectKey("", "../other", store.FileKindLog, keyFileId, "x", at) },
			"no org":    func() (string, error) { return files.ObjectKey("", "", store.FileKindLog, keyFileId, "x", at) },
			"file":      func() (string, error) { return files.ObjectKey("", keyOrgId, store.FileKindLog, "1/2", "x", at) },
			"kind":      func() (string, error) { return files.ObjectKey("", keyOrgId, "export", keyFileId, "x", at) },
			"kind path": func() (string, error) { return files.ObjectKey("", keyOrgId, "../x", keyFileId, "x", at) },
			"prefix":    func() (string, error) { return files.ObjectKey("../", keyOrgId, store.FileKindLog, keyFileId, "x", at) },
			"prefix slash": func() (string, error) {
				return files.ObjectKey("maeve", keyOrgId, store.FileKindLog, keyFileId, "x", at)
			},
		} {
			key, err := build()
			require.Error(t, err, name)
			assert.Empty(t, key, name)
		}
		_, err := files.ObjectKey("", keyOrgId, "export", keyFileId, "x", at)
		assert.ErrorIs(t, err, files.ErrUnknownKind)
	})
}
