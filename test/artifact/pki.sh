#!/usr/bin/env bash
# Usage: pki.sh <dir> <server-san>...
# Writes a throwaway test PKI into <dir> (created, mode 0700):
#   ca.pem                        self-signed CA (ECDSA P-256)
#   crl.pem                       the CA's CRL, nothing revoked, valid 30 days
#   crl-reader-revoked.pem        the next CRL: reader revoked, valid 30 days
#   server.pem, server.key        CN = the first SAN; every SAN as DNS, or IP
#                                 when it parses as one; serverAuth
#   compiler.pem/.key, reader.pem/.key, stranger.pem/.key
#                                 clientAuth, CN compiler, reader, stranger:
#                                 a test config maps compiler and reader, and
#                                 leaves stranger (signed by the same CA) out
# Keys are 0600, the rest 0644. For tests only: the CA key is deleted.
set -Eeuo pipefail
dir=${1:?usage: pki.sh <dir> <server-san>...}
shift
[[ $# -gt 0 ]] || { echo "pki.sh: at least one server SAN is required" >&2; exit 2; }

mkdir -p "$dir"
chmod 0700 "$dir"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# openssl's progress goes to a log, shown only when a step fails.
exec 3>&2 2>"$work/openssl.log"
trap 'cat "$work/openssl.log" >&3' ERR
umask 077

sans=()
for san in "$@"; do
    if [[ $san =~ ^[0-9.]+$ || $san == *:* ]]; then sans+=("IP:$san"); else sans+=("DNS:$san"); fi
done

openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 30 \
    -subj "/CN=vx-muro test CA" -keyout "$work/ca.key" -out "$dir/ca.pem" \
    -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign"

# leaf <file> <CN> <extendedKeyUsage> [subjectAltName]
leaf() {
    local file=$1 name=$2 eku=$3 san=${4:-}
    local -a ext=(-addext "basicConstraints=critical,CA:FALSE" -addext "keyUsage=critical,digitalSignature"
        -addext "extendedKeyUsage=$eku")
    [[ -z "$san" ]] || ext+=(-addext "subjectAltName=$san")
    openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$name" \
        -keyout "$dir/$file.key" -out "$work/$file.csr" "${ext[@]}"
    openssl x509 -req -in "$work/$file.csr" -CA "$dir/ca.pem" -CAkey "$work/ca.key" -CAserial "$work/ca.srl" -CAcreateserial \
        -days 30 -copy_extensions copyall -out "$dir/$file.pem"
}
leaf server "$1" serverAuth "$(IFS=,; echo "${sans[*]}")"
leaf compiler compiler clientAuth
leaf reader reader clientAuth
leaf stranger stranger clientAuth

# openssl ca needs a database even for an empty CRL.
: >"$work/index.txt"
cat >"$work/ca.cnf" <<EOF
[ca]
default_ca = test
[test]
database = $work/index.txt
crlnumber = $work/crlnumber
default_md = sha256
default_crl_days = 30
EOF
echo 01 >"$work/crlnumber"
openssl ca -batch -config "$work/ca.cnf" -gencrl -keyfile "$work/ca.key" -cert "$dir/ca.pem" -out "$dir/crl.pem"
openssl ca -batch -config "$work/ca.cnf" -revoke "$dir/reader.pem" -keyfile "$work/ca.key" -cert "$dir/ca.pem"
openssl ca -batch -config "$work/ca.cnf" -gencrl -keyfile "$work/ca.key" -cert "$dir/ca.pem" -out "$dir/crl-reader-revoked.pem"

chmod 0644 "$dir"/*.pem
chmod 0600 "$dir"/*.key
