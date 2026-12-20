// SPDX-License-Identifier: Apache-2.0

package schemas

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net/url"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema"
	"github.com/santhosh-tekuri/jsonschema/loader"
)

type FSLoader struct {
	FS fs.FS
}

func (f FSLoader) Load(u string) (io.ReadCloser, error) {
	parsedUrl, err := url.Parse(u)
	if err != nil {
		return nil, err
	}
	if parsedUrl.Scheme == "fs" {
		return f.FS.Open(parsedUrl.Path[1:])
	}
	return nil, nil
}

// Compile loads the schema file from the file system and compiles it. It fails
// when the file is missing or is not a valid JSON schema.
func Compile(schemaFs fs.FS, schemaFile string) (*jsonschema.Schema, error) {
	compiler := jsonschema.NewCompiler()
	compiler.Draft = jsonschema.Draft6
	loader.Register("fs", FSLoader{
		FS: schemaFs,
	})
	return compiler.Compile(fmt.Sprintf("fs:///%s", schemaFile))
}

// Validate checks the data against the schema file. A *jsonschema.ValidationError is
// returned when the data does not match the schema; any other error means that the
// schema could not be loaded or compiled.
func Validate(data json.RawMessage, schemaFs fs.FS, schemaFile string) error {
	schema, err := Compile(schemaFs, schemaFile)
	if err != nil {
		return err
	}
	return ValidateCompiled(schema, data)
}

// ValidateCompiled checks the data against a compiled schema, like Validate.
//
// The validator checks multipleOf with binary floating point numbers, for which most
// decimals are no multiple of 0.1 (1.3 is not, 1.4 is), and stops at the first failure.
// A multipleOf that fails while the value is a multiple in decimal (the limits of the
// OCPP 1.6 charging schedules, multipleOf 0.1) is taken: the value is replaced by 0, a
// multiple of every number, and the data is checked again, so that nothing after it goes
// unchecked.
// shortcut: 0 must pass the rest of the schema where it replaces the value; right for the
// OCPP schemas (no minimum, enum, not or oneOf around a multipleOf). A validator that
// checks multipleOf in decimal makes it unneeded.
func ValidateCompiled(schema *jsonschema.Schema, data json.RawMessage) error {
	doc, err := jsonschema.DecodeJSON(bytes.NewReader(data))
	if err != nil {
		return err
	}
	for {
		err = schema.ValidateInterface(doc)
		var invalid *jsonschema.ValidationError
		if !errors.As(err, &invalid) {
			return err
		}
		for len(invalid.Causes) == 1 {
			invalid = invalid.Causes[0]
		}
		if len(invalid.Causes) > 0 || !decimalMultiple(invalid) || !setZero(doc, invalid.InstancePtr) {
			return err
		}
	}
}

// decimalMultiple reports whether the failure is a multipleOf whose value is a multiple
// in decimal. The failure names both numbers as they are written ("1.3 not multipleOf
// 0.1").
func decimalMultiple(failure *jsonschema.ValidationError) bool {
	value, multiple, ok := strings.Cut(failure.Message, " not multipleOf ")
	if !ok || !strings.HasSuffix(failure.SchemaPtr, "/multipleOf") {
		return false
	}
	v, okValue := new(big.Rat).SetString(value)
	m, okMultiple := new(big.Rat).SetString(multiple)
	return okValue && okMultiple && v.Sign() != 0 && m.Sign() != 0 && new(big.Rat).Quo(v, m).IsInt()
}

// setZero replaces the value at the JSON pointer of the validator ("#/a/0/b", each token
// escaped) with the number 0. It reports false when there is no such value.
func setZero(doc any, ptr string) bool {
	tokens := strings.Split(strings.TrimPrefix(ptr, "#/"), "/")
	for i, token := range tokens {
		token, err := url.PathUnescape(token)
		if err != nil {
			return false
		}
		token = strings.NewReplacer("~1", "/", "~0", "~").Replace(token)
		last := i == len(tokens)-1
		switch node := doc.(type) {
		case map[string]any:
			if _, ok := node[token]; !ok {
				return false
			}
			if last {
				node[token] = json.Number("0")
				return true
			}
			doc = node[token]
		case []any:
			index, err := strconv.Atoi(token)
			if err != nil || index < 0 || index >= len(node) {
				return false
			}
			if last {
				node[index] = json.Number("0")
				return true
			}
			doc = node[index]
		default:
			return false
		}
	}
	return false
}
