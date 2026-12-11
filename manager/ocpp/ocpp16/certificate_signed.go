// SPDX-License-Identifier: Apache-2.0

package ocpp16

type CertificateSignedJson struct {
	// CertificateChain corresponds to the JSON schema field "certificateChain".
	CertificateChain string `json:"certificateChain" yaml:"certificateChain" mapstructure:"certificateChain"`
}

func (*CertificateSignedJson) IsRequest() {}
