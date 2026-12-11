// SPDX-License-Identifier: Apache-2.0

package ocpp16

type InstallCertificateJson struct {
	// CertificateType corresponds to the JSON schema field "certificateType".
	CertificateType CertificateUseEnumType `json:"certificateType" yaml:"certificateType" mapstructure:"certificateType"`

	// Certificate corresponds to the JSON schema field "certificate".
	Certificate string `json:"certificate" yaml:"certificate" mapstructure:"certificate"`
}

func (*InstallCertificateJson) IsRequest() {}
