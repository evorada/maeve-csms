// SPDX-License-Identifier: Apache-2.0

package devicemodel

import (
	"fmt"
	"regexp"
	"strconv"

	"github.com/thoughtworks/maeve-csms/manager/ocpp/ocpp201"
)

// The name of a setting of an OCPP 2.0.1 charge station, which the settings sync sends as
// SetVariables: Component[;instance][;evse]/Variable[;instance][;attributeType]. The format
// is read, never built: an EVSE without an instance of its component reads as the
// instance, and an attribute type without an instance of its variable as the instance.
//
// settingNamePattern matches:
// - Component name - mandatory (first component)
// - Component instance - optional (first component following a ';')
// - EVSE id - optional (second component following a ';')
// - Variable name - mandatory (first component following a '/')
// - Variable instance - optional (first component following a ';')
// - Attribute type - optional (second component following a ';')
var settingNamePattern = regexp.MustCompile(`^([A-Za-z0-9*\-_=:+|@.]+)(?:;([A-Za-z0-9*\-_=:+|@.]+))?(?:;(\d+))?/([A-Za-z0-9*\-_=:+|@.]+)(?:;([A-Za-z0-9*\-_=:+|@.]+))?(?:;(Actual|Target|MinSet|MaxSet))?$`)

// ParseSettingName sets the component, the variable and the attribute type of set from the
// name of a setting.
func ParseSettingName(name string, set *ocpp201.SetVariableDataType) error {
	matches := settingNamePattern.FindStringSubmatch(name)
	if len(matches) != 7 {
		return fmt.Errorf("invalid ocpp 2.0.1 name: %s", name)
	}
	set.Component = ocpp201.ComponentType{
		Name: matches[1],
	}
	if matches[2] != "" {
		set.Component.Instance = &matches[2]
	}
	if matches[3] != "" {
		evseId, err := strconv.Atoi(matches[3])
		if err != nil {
			return fmt.Errorf("invalid ocpp 2.0.1 name (EVSE id is not an integer): %s", name)
		}
		set.Component.Evse = &ocpp201.EVSEType{
			Id: evseId,
		}
	}

	set.Variable = ocpp201.VariableType{
		Name: matches[4],
	}
	if matches[5] != "" {
		set.Variable.Instance = &matches[5]
	}
	if matches[6] != "" {
		set.AttributeType = (*ocpp201.AttributeEnumType)(&matches[6])
	}

	return nil
}
