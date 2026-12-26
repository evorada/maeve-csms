// SPDX-License-Identifier: Apache-2.0

package ocpp201

type CustomerInformationResponseJson struct {
	// CustomData corresponds to the JSON schema field "customData".
	CustomData *CustomDataType `json:"customData,omitempty" yaml:"customData,omitempty" mapstructure:"customData,omitempty"`

	// Status corresponds to the JSON schema field "status".
	Status CustomerInformationStatusEnumType `json:"status" yaml:"status" mapstructure:"status"`

	// StatusInfo corresponds to the JSON schema field "statusInfo".
	StatusInfo *StatusInfoType `json:"statusInfo,omitempty" yaml:"statusInfo,omitempty" mapstructure:"statusInfo,omitempty"`
}

type CustomerInformationStatusEnumType string

const CustomerInformationStatusEnumTypeAccepted CustomerInformationStatusEnumType = "Accepted"
const CustomerInformationStatusEnumTypeInvalid CustomerInformationStatusEnumType = "Invalid"
const CustomerInformationStatusEnumTypeRejected CustomerInformationStatusEnumType = "Rejected"

func (*CustomerInformationResponseJson) IsResponse() {}
