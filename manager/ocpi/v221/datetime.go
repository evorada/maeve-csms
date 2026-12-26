// SPDX-License-Identifier: Apache-2.0

package v221

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

// dateTimeLayout is how a DateTime is written: UTC, whole seconds, with a Z.
const dateTimeLayout = "2006-01-02T15:04:05Z"

// DateTime is an OCPI DateTime. It is written in UTC with a Z and without fractions of a
// second; it is read as RFC 3339 with or without fractions and with or without a zone (no
// zone is UTC).
type DateTime struct {
	time.Time
}

func (d DateTime) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.UTC().Format(dateTimeLayout))
}

func (d *DateTime) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte("null")) {
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return fmt.Errorf("an OCPI DateTime is a string: %w", err)
	}
	parsed, err := ParseDateTime(text)
	if err != nil {
		return err
	}
	d.Time = parsed
	return nil
}

// ParseDateTime reads an OCPI DateTime: RFC 3339 with or without fractions of a second,
// with or without a zone (no zone is UTC).
func ParseDateTime(text string) (time.Time, error) {
	// a fraction of a second is read whether the layout has one or not
	if t, err := time.Parse(time.RFC3339, text); err == nil {
		return t, nil
	}
	t, err := time.ParseInLocation("2006-01-02T15:04:05", text, time.UTC)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is not an OCPI DateTime (RFC 3339)", text)
	}
	return t, nil
}
