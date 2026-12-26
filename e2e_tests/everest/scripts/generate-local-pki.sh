#!/usr/bin/env bash
# Makes the certificates of the end-to-end tests with a CA of its own, new on every run, so
# that the tests need no outside service. The files have the names that the scripts for the
# test PKI of Hubject give them; setup-everest.sh takes them from there.
#
# usage: generate-local-pki.sh [cs-id] [pcid] [emaid]

set -euo pipefail

cs_id="${1:-cs001}"
pcid="${2:-HUBOPENPROVCERT999}"
emaid="${3:-EMP77TWTW99999}"
store_pass=123456

script_dir=$( cd -- "$( dirname -- "${BASH_SOURCE[0]}" )" &> /dev/null && pwd )
cd "${script_dir}/../config/certificates"
tmp=$(mktemp -d)
trap 'rm -rf "${tmp}"' EXIT

# issue NAME SUBJECT EXTENSIONS [ISSUER]: NAME.key and NAME.crt in $tmp, self-signed
# without an issuer
issue() {
  local name="$1" subject="$2" extensions="$3" issuer="${4:-}"
  local signer=(-signkey "${tmp}/${name}.key")
  if [ -n "${issuer}" ]; then
    signer=(-CA "${tmp}/${issuer}.crt" -CAkey "${tmp}/${issuer}.key")
  fi
  openssl ecparam -name prime256v1 -genkey -noout -out "${tmp}/${name}.key"
  openssl req -new -sha256 -key "${tmp}/${name}.key" -subj "${subject}" -out "${tmp}/${name}.csr"
  printf '%b' "${extensions}" > "${tmp}/${name}.ext"
  openssl x509 -req -sha256 -in "${tmp}/${name}.csr" "${signer[@]}" -set_serial "0x$(openssl rand -hex 15)" \
    -days 30 -extfile "${tmp}/${name}.ext" -out "${tmp}/${name}.crt" 2> /dev/null
}

ca="basicConstraints=critical,CA:true\nkeyUsage=critical,keyCertSign,cRLSign\nsubjectKeyIdentifier=hash\n"
leaf="basicConstraints=critical,CA:false\nkeyUsage=critical,digitalSignature,keyAgreement\nsubjectKeyIdentifier=hash\n"

issue root "/CN=V2G Root CA (local test)/O=MaEVe e2e/C=GB/DC=V2G" "${ca}"
issue sub1 "/CN=CPO Sub1 CA (local test)/O=MaEVe e2e/C=GB/DC=CPO" "${ca}" root
issue sub2 "/CN=CPO Sub2 CA (local test)/O=MaEVe e2e/C=GB/DC=CPO" "${ca}" sub1
# the gateway accepts the organization "Thoughtworks" (--org-name)
issue cs "/CN=${cs_id}/O=Thoughtworks/C=GB/DC=CPO" "${leaf}" sub2
issue oem "/CN=${pcid}/O=Thoughtworks/C=GB" "${leaf}" sub2
issue contract "/CN=${emaid}/O=Thoughtworks/C=GB" "${leaf}" sub2

cp "${tmp}/root.crt" root-V2G-cert.pem
cp "${tmp}/sub1.crt" cpo_sub_ca1.pem
cp "${tmp}/sub2.crt" cpo_sub_ca2.pem
cat cpo_sub_ca1.pem cpo_sub_ca2.pem > trust.pem
cp "${tmp}/cs.key" "${cs_id}.key"
# only the leaf: EVerest ignores a file with more than one certificate, and the gateway
# trusts the sub CAs
cp "${tmp}/cs.crt" "${cs_id}.pem"
openssl pkcs12 -export -inkey "${tmp}/oem.key" -in "${tmp}/oem.crt" -certfile trust.pem \
  -name oem_prov_cert -out "${pcid}.p12" -password "pass:${store_pass}"
openssl pkcs12 -export -inkey "${tmp}/contract.key" -in "${tmp}/contract.crt" -certfile trust.pem \
  -name contract_cert -out "${emaid}.p12" -password "pass:${store_pass}"
# made from the files above by setup-everest.sh
rm -f evccTruststore.jks evccKeystore.jks

openssl verify -CAfile root-V2G-cert.pem -untrusted trust.pem "${cs_id}.pem"
