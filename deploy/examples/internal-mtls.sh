#!/usr/bin/env bash
# internal-mtls.sh: a self-signed CA, a server certificate for agentbox's internal listener and
# a client certificate for the view page's backend, written into the two Secrets the chart
# reads (agentbox.internal.tlsSecretName, viewer.clientTlsSecretName).
#
# THIS IS FOR A FIRST INSTALL OR A TEST CLUSTER. Nothing renews these certificates: they expire
# after DAYS, and the CA key is deleted when the script ends, so rotation means running it again
# with --force and restarting both workloads. In production let cert-manager issue and renew
# them (deploy/README.md, "The internal listener and the view page").
#
# Usage: deploy/examples/internal-mtls.sh [--force]
#
# Environment:
#   NAMESPACE        default agentbox
#   FULLNAME         the release's full name (default agentbox): the server certificate is for
#                    <FULLNAME>-internal.<NAMESPACE>.svc.cluster.local
#   SERVER_SECRET    default <FULLNAME>-internal-tls
#   CLIENT_SECRET    default <FULLNAME>-viewer-client-tls
#   CLIENT_NAME      common name of the client certificate (default <FULLNAME>-viewer); list it
#                    in agentbox.internal.allowedClientNames
#   DAYS             validity in days (default 365)
#
# Needs openssl (1.1.1 or later) and kubectl. Keys are written to a private temporary directory
# that is removed on exit; nothing is printed but the names of the Secrets.
set -euo pipefail

NAMESPACE="${NAMESPACE:-agentbox}"
FULLNAME="${FULLNAME:-agentbox}"
SERVER_SECRET="${SERVER_SECRET:-${FULLNAME}-internal-tls}"
CLIENT_SECRET="${CLIENT_SECRET:-${FULLNAME}-viewer-client-tls}"
CLIENT_NAME="${CLIENT_NAME:-${FULLNAME}-viewer}"
DAYS="${DAYS:-365}"
FORCE=0
[ "${1:-}" = "--force" ] && FORCE=1

server_name="${FULLNAME}-internal.${NAMESPACE}.svc.cluster.local"

if [ "$FORCE" = 0 ]; then
  for s in "$SERVER_SECRET" "$CLIENT_SECRET"; do
    if kubectl -n "$NAMESPACE" get secret "$s" >/dev/null 2>&1; then
      echo "internal-mtls.sh: Secret $NAMESPACE/$s exists; pass --force to replace both" >&2
      exit 1
    fi
  done
fi

umask 077
dir="$(mktemp -d)"
trap 'rm -rf "$dir"' EXIT
cd "$dir"

key() { openssl ecparam -name prime256v1 -genkey -noout -out "$1"; }

key ca.key
openssl req -x509 -new -key ca.key -sha256 -days "$DAYS" -subj "/CN=${FULLNAME} internal CA" \
  -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" -out ca.crt

# issue NAME SUBJECT EXTENSIONS: NAME.key and NAME.crt signed by the CA.
issue() {
  key "$1.key"
  openssl req -new -key "$1.key" -subj "$2" -out "$1.csr"
  printf '%s\n' "basicConstraints=critical,CA:FALSE" "keyUsage=critical,digitalSignature" "$3" > "$1.ext"
  openssl x509 -req -in "$1.csr" -CA ca.crt -CAkey ca.key -CAcreateserial -sha256 -days "$DAYS" \
    -extfile "$1.ext" -out "$1.crt" 2>/dev/null
}

issue server "/CN=${server_name}" \
  "extendedKeyUsage=serverAuth
subjectAltName=DNS:${server_name},DNS:${FULLNAME}-internal.${NAMESPACE}.svc,DNS:${FULLNAME}-internal"
issue client "/CN=${CLIENT_NAME}" \
  "extendedKeyUsage=clientAuth
subjectAltName=DNS:${CLIENT_NAME}"

openssl verify -CAfile ca.crt server.crt client.crt >/dev/null

# One CA signs both sides, so ca.crt is the same file in both Secrets: for the server it is the
# CA of allowed clients, for the client the CA of the server certificate.
secret() {
  kubectl -n "$NAMESPACE" create secret generic "$1" \
    --from-file=tls.crt="$2.crt" --from-file=tls.key="$2.key" --from-file=ca.crt=ca.crt \
    --dry-run=client -o yaml | kubectl -n "$NAMESPACE" apply -f - >/dev/null
  echo "secret/$1 written in namespace $NAMESPACE"
}
secret "$SERVER_SECRET" server
secret "$CLIENT_SECRET" client
echo "server name: ${server_name}; client name: ${CLIENT_NAME}; valid for ${DAYS} days"
