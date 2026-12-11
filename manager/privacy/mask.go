// SPDX-License-Identifier: Apache-2.0

// Package privacy hides personal data in what the manager shows: the identifiers of the
// tokens of the drivers (RFID UIDs, contract ids) in OCPP payloads.
package privacy

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

const (
	// keptCharacters is how many characters of a token identifier stay readable: the last
	// ones, enough to tell two tokens apart when a fault is looked into.
	keptCharacters = 4
	// maskCharacter replaces a character of a token identifier.
	maskCharacter = "*"
)

// maskedPayload is what is shown of a payload that is not JSON: whether it holds a token
// identifier cannot be told.
var maskedPayload = json.RawMessage(`{"_masked":true}`)

// MaskTokenValue returns the identifier of a token with all but its last 4 characters
// replaced: "04A2B3C4D5" is "******C4D5". An identifier of 4 characters or fewer is
// "****", whatever its length.
func MaskTokenValue(v string) string {
	n := utf8.RuneCountInString(v)
	if n <= keptCharacters {
		return strings.Repeat(maskCharacter, keptCharacters)
	}
	kept := v
	for i := 0; i < n-keptCharacters; i++ {
		_, size := utf8.DecodeRuneInString(kept)
		kept = kept[size:]
	}
	return strings.Repeat(maskCharacter, n-keptCharacters) + kept
}

// tokenKeys are the names of the members of an OCPP payload whose string value is the
// identifier of a token:
//   - idTag and parentIdTag of OCPP 1.6 (Authorize, StartTransaction, StopTransaction,
//     RemoteStartTransaction, ReserveNow, the entries of a local authorization list and
//     their idTagInfo);
//   - idToken of OCPP 2.0.1 where it is a string: the identifier inside an idToken or a
//     groupIdToken object (Authorize, TransactionEvent, RequestStartTransaction,
//     ReserveNow, CustomerInformation, the entries of a local authorization list and
//     their idTokenInfo);
//   - additionalIdToken of OCPP 2.0.1: a further identifier of the same token, in the
//     additionalInfo of an idToken object;
//   - customerIdentifier of the OCPP 2.0.1 CustomerInformation.
var tokenKeys = map[string]bool{
	"idTag":              true,
	"parentIdTag":        true,
	"idToken":            true,
	"additionalIdToken":  true,
	"customerIdentifier": true,
}

// embeddedKey is the name of the member that can hold another JSON document as a string:
// the data of an OCPP 1.6 DataTransfer, which carries the ISO 15118 messages of the
// 2.0.1 kind.
const embeddedKey = "data"

// MaskTokenFields returns the OCPP payload with the identifiers of tokens masked
// (MaskTokenValue): the string values of the members that are named idTag, parentIdTag,
// idToken, additionalIdToken or customerIdentifier, at any depth, and those inside a
// member named data that is a string holding a JSON object or array. Everything else is
// kept as it is, with the order of the members; a payload that holds no token identifier
// is returned unchanged.
//
// What names a token elsewhere is not found: free text, the data of a DataTransfer that
// is no JSON, and a contract certificate, whose subject holds the contract id.
//
// An empty payload is returned as it is. A payload that is not JSON is returned as
// {"_masked":true}.
func MaskTokenFields(payload json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(payload)) == 0 {
		return payload
	}
	masked, changed, ok := maskDocument(payload)
	if !ok {
		return maskedPayload
	}
	if !changed {
		return payload
	}
	return masked
}

// maskDocument returns the JSON document with its token identifiers masked, whether one
// was, and whether the document is JSON at all.
func maskDocument(document []byte) (masked []byte, changed, ok bool) {
	if !json.Valid(document) {
		return nil, false, false
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.UseNumber()
	m := masker{decoder: decoder}
	if err := m.value(""); err != nil {
		return nil, false, false
	}
	return m.out.Bytes(), m.changed, true
}

// masker copies a JSON document token by token, so that the order of the members and the
// numbers stay as they were written.
type masker struct {
	decoder *json.Decoder
	out     bytes.Buffer
	changed bool
}

// value copies the next value of the document, which is the value of the member key of an
// object ("" for a value that is not).
func (m *masker) value(key string) error {
	token, err := m.decoder.Token()
	if err != nil {
		return err
	}
	switch v := token.(type) {
	case json.Delim:
		if v == '{' {
			return m.object()
		}
		return m.array()
	case string:
		m.string(key, v)
	case json.Number:
		m.out.WriteString(v.String())
	case bool:
		if v {
			m.out.WriteString("true")
		} else {
			m.out.WriteString("false")
		}
	case nil:
		m.out.WriteString("null")
	}
	return nil
}

// object copies the members of an object whose opening brace was read.
func (m *masker) object() error {
	m.out.WriteByte('{')
	for first := true; m.decoder.More(); first = false {
		token, err := m.decoder.Token()
		if err != nil {
			return err
		}
		key, isString := token.(string)
		if !isString {
			return io.ErrUnexpectedEOF
		}
		if !first {
			m.out.WriteByte(',')
		}
		m.write(key)
		m.out.WriteByte(':')
		if err := m.value(key); err != nil {
			return err
		}
	}
	// the closing brace
	if _, err := m.decoder.Token(); err != nil {
		return err
	}
	m.out.WriteByte('}')
	return nil
}

// array copies the elements of an array whose opening bracket was read. An element is not
// the value of a member: a string in an array is kept.
func (m *masker) array() error {
	m.out.WriteByte('[')
	for first := true; m.decoder.More(); first = false {
		if !first {
			m.out.WriteByte(',')
		}
		if err := m.value(""); err != nil {
			return err
		}
	}
	// the closing bracket
	if _, err := m.decoder.Token(); err != nil {
		return err
	}
	m.out.WriteByte(']')
	return nil
}

// string copies the string value of the member key: masked when the member names a token
// identifier, and with the token identifiers of the JSON document that it holds masked
// when it is the data of a DataTransfer.
func (m *masker) string(key, value string) {
	switch {
	case tokenKeys[key]:
		m.changed = true
		m.write(MaskTokenValue(value))
		return
	case key == embeddedKey && holdsDocument(value):
		if masked, changed, ok := maskDocument([]byte(value)); ok && changed {
			m.changed = true
			m.write(string(masked))
			return
		}
	}
	m.write(value)
}

// holdsDocument reports whether the string looks like a JSON object or array.
func holdsDocument(value string) bool {
	trimmed := strings.TrimSpace(value)
	return strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")
}

// write appends the string as JSON, without the escapes that only HTML needs.
func (m *masker) write(value string) {
	encoder := json.NewEncoder(&m.out)
	encoder.SetEscapeHTML(false)
	// a string is always encoded; the encoder ends it with a line feed
	_ = encoder.Encode(value)
	m.out.Truncate(m.out.Len() - 1)
}
