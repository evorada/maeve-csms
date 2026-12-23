// SPDX-License-Identifier: Apache-2.0

package tokens

import (
	"crypto/sha256"
	"encoding/base32"
	"strings"
)

// maxIdTagLength is the most bytes of an OCPP 1.6 idTag.
const maxIdTagLength = 20

// IdTag is the OCPP 1.6 idTag of a token uid: the uid, or an alias of 20 characters for a
// longer one. The alias is the same for a uid in any case, as OCPI ids are the same in any
// case.
func IdTag(uid string) string {
	if len(uid) <= maxIdTagLength {
		return uid
	}
	sum := sha256.Sum256([]byte(strings.ToUpper(uid)))
	return "O" + base32.StdEncoding.EncodeToString(sum[:])[:maxIdTagLength-1]
}
