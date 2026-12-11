# Temporary file for process substitution
temp_file := /tmp/temp.ext

all: csms.pem

csms.key:
	openssl ecparam -name prime256v1 -genkey -noout -out csms.key

csms.csr: csms.key
	openssl req -new -nodes -key csms.key \
		-subj "/CN=CSMS/O=Thoughtworks" \
		-addext "subjectAltName = DNS:localhost, DNS:gateway, DNS:lb" \
		-out csms.csr

csms.pem: csms.csr
	echo "basicConstraints = critical, CA:false" > $(temp_file)
	echo "keyUsage = critical, digitalSignature, keyEncipherment" >> $(temp_file)
	echo "subjectAltName = DNS:localhost, DNS:gateway, DNS:lb" >> $(temp_file)
	openssl x509 -req -in csms.csr \
		-out csms.pem \
		-signkey csms.key \
		-days 365 \
		-extfile $(temp_file)
	rm -f $(temp_file)

# CA certs are committed to the repo for CI reliability.
# To refresh from Hubject QA PKI:
.PHONY: refresh-ca-certs clean
refresh-ca-certs:
	../../scripts/get-ca-cert.sh

# The certificates of the internal listener of the manager, for local runs with internal
# TLS ([api.internal_tls] of the manager, see docs/manager.md): a local internal CA, the
# server certificate of the manager and the client certificate of the gateway. "make"
# does not make them: run "make internal-certs".
INTERNAL_GATEWAY_ID := spiffe://maeve.local/gateway

.PHONY: internal-certs
internal-certs: internal-ca.pem manager-internal.pem gateway-client.pem

internal-ca.key manager-internal.key gateway-client.key:
	openssl ecparam -name prime256v1 -genkey -noout -out $@

internal-ca.pem: internal-ca.key
	openssl req -new -x509 -key internal-ca.key \
		-subj "/CN=Maeve Internal CA (local)" \
		-addext "basicConstraints = critical, CA:true, pathlen:0" \
		-addext "keyUsage = critical, keyCertSign, cRLSign" \
		-days 730 \
		-out internal-ca.pem

manager-internal.csr: manager-internal.key
	openssl req -new -key manager-internal.key -subj "/CN=manager" -out manager-internal.csr

# the names of the manager in docker-compose and on this machine
manager-internal.pem: manager-internal.csr internal-ca.pem
	echo "basicConstraints = critical, CA:false" > $@.ext
	echo "keyUsage = critical, digitalSignature" >> $@.ext
	echo "extendedKeyUsage = serverAuth" >> $@.ext
	echo "subjectAltName = DNS:manager, DNS:localhost, IP:127.0.0.1" >> $@.ext
	openssl x509 -req -in manager-internal.csr \
		-CA internal-ca.pem -CAkey internal-ca.key -set_serial "0x$$(openssl rand -hex 16)" \
		-days 365 \
		-extfile $@.ext \
		-out manager-internal.pem
	rm -f $@.ext

gateway-client.csr: gateway-client.key
	openssl req -new -key gateway-client.key -subj "/CN=$(subst /,\/,$(INTERNAL_GATEWAY_ID))" -out gateway-client.csr

# the identity of the gateway is its URI SAN (and its common name): the manager names it
# in gateway_client_names
gateway-client.pem: gateway-client.csr internal-ca.pem
	echo "basicConstraints = critical, CA:false" > $@.ext
	echo "keyUsage = critical, digitalSignature" >> $@.ext
	echo "extendedKeyUsage = clientAuth" >> $@.ext
	echo "subjectAltName = URI:$(INTERNAL_GATEWAY_ID)" >> $@.ext
	openssl x509 -req -in gateway-client.csr \
		-CA internal-ca.pem -CAkey internal-ca.key -set_serial "0x$$(openssl rand -hex 16)" \
		-days 365 \
		-extfile $@.ext \
		-out gateway-client.pem
	rm -f $@.ext

clean:
	rm -f csms.pem csms.key csms.csr
	rm -f internal-ca.pem internal-ca.key manager-internal.pem manager-internal.key manager-internal.csr \
		gateway-client.pem gateway-client.key gateway-client.csr
