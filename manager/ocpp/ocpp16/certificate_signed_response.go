// SPDX-License-Identifier: Apache-2.0

package ocpp16

type CertificateSignedStatusEnumType string

const CertificateSignedStatusEnumTypeAccepted CertificateSignedStatusEnumType = "Accepted"
const CertificateSignedStatusEnumTypeRejected CertificateSignedStatusEnumType = "Rejected"

type CertificateSignedResponseJson struct {
	// Status corresponds to the JSON schema field "status".
	Status CertificateSignedStatusEnumType `json:"status" yaml:"status" mapstructure:"status"`
}

func (*CertificateSignedResponseJson) IsResponse() {}
