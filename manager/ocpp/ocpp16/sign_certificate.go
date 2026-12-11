// SPDX-License-Identifier: Apache-2.0

package ocpp16

type SignCertificateJson struct {
	// Csr corresponds to the JSON schema field "csr".
	Csr string `json:"csr" yaml:"csr" mapstructure:"csr"`
}

func (*SignCertificateJson) IsRequest() {}
