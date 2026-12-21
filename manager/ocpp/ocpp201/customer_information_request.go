// SPDX-License-Identifier: Apache-2.0

package ocpp201

type CustomerInformationRequestJson struct {
	// Flag indicating whether the Charging Station should clear all information about
	// the customer referred to.
	//
	Clear bool `json:"clear" yaml:"clear" mapstructure:"clear"`

	// CustomData corresponds to the JSON schema field "customData".
	CustomData *CustomDataType `json:"customData,omitempty" yaml:"customData,omitempty" mapstructure:"customData,omitempty"`

	// CustomerCertificate corresponds to the JSON schema field "customerCertificate".
	CustomerCertificate *CertificateHashDataType `json:"customerCertificate,omitempty" yaml:"customerCertificate,omitempty" mapstructure:"customerCertificate,omitempty"`

	// A (e.g. vendor specific) identifier of the customer this request refers to.
	// This field contains a custom identifier other than IdToken and Certificate.
	// One of the possible identifiers (customerIdentifier, customerIdToken or
	// customerCertificate) should be in the request message.
	//
	CustomerIdentifier *string `json:"customerIdentifier,omitempty" yaml:"customerIdentifier,omitempty" mapstructure:"customerIdentifier,omitempty"`

	// IdToken corresponds to the JSON schema field "idToken".
	IdToken *IdTokenType `json:"idToken,omitempty" yaml:"idToken,omitempty" mapstructure:"idToken,omitempty"`

	// Flag indicating whether the Charging Station should return
	// NotifyCustomerInformationRequest messages containing information about the
	// customer referred to.
	//
	Report bool `json:"report" yaml:"report" mapstructure:"report"`

	// The Id of the request.
	//
	//
	RequestId int `json:"requestId" yaml:"requestId" mapstructure:"requestId"`
}

func (*CustomerInformationRequestJson) IsRequest() {}
