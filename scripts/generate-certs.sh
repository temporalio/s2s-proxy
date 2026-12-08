#!/bin/bash
set -e

mkdir -p ./develop/certificates

# Each proxy trusts the peer's self-signed certificate as a CA.
for proxy in proxy1 proxy2; do
    hostname="onebox-${proxy}.cluster.tmprl.cloud"
    echo "Generating cluster certificate for ${hostname}"
    openssl req -x509 -newkey rsa:4096 -days 365 -nodes \
        -keyout "develop/certificates/${proxy}.key" \
        -out "develop/certificates/${proxy}.pem" \
        -addext "basicConstraints = critical,CA:TRUE" \
        -addext "subjectAltName = DNS:${hostname}" \
        -subj "/C=US/ST=WA/O=Temporal/CN=${hostname}"
done
