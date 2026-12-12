#!/bin/bash
# A throwaway CA and a host certificate for this container's FQDN. SSL and
# SCITOKENS authentication both need the server certificate.
set -euo pipefail
gs=/etc/grid-security
[ -s $gs/hostcert.pem ] && exit 0
fqdn=$(hostname -f)
mkdir -p $gs/certificates && cd $gs
openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj "/CN=IRI Test CA" \
  -keyout certificates/ca.key -out certificates/ca.pem 2>/dev/null
openssl req -newkey rsa:2048 -nodes -subj "/CN=$fqdn" -keyout hostkey.pem -out host.csr 2>/dev/null
printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth,clientAuth\n' "$fqdn" > host.ext
openssl x509 -req -in host.csr -CA certificates/ca.pem -CAkey certificates/ca.key -CAcreateserial \
  -days 30 -extfile host.ext -out hostcert.pem 2>/dev/null
rm -f host.csr host.ext certificates/ca.key
ln -sf ca.pem "certificates/$(openssl x509 -hash -noout -in certificates/ca.pem).0"
chmod 600 hostkey.pem; chmod 644 hostcert.pem
