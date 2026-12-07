#!/bin/bash
# Creates a local, self-signed code-signing identity for middlebird in its own
# keychain (~/.middlebird/codesign.keychain-db). macOS privacy permissions such as
# Full Disk Access are tied to a binary's signature; Go's default ad-hoc
# signature changes with every build, so the permission would be lost on each
# rebuild. Signed with this stable identity, it survives rebuilds.
#
# For unattended installs, supply MIDDLEBIRD_SIGN_PASSWORD from a secret store.
set -eu
umask 077
NAME="Middlebird Local Code Signing"
KC="${MIDDLEBIRD_SIGN_KEYCHAIN:-$HOME/.middlebird/codesign.keychain-db}"

has_identity() {
    security find-identity -p codesigning "$KC" | grep -Fq "\"$NAME\""
}

# codesign can fail to resolve an identity outside the user's search list
# even with --keychain. Append our keychain without reordering other entries.
register_keychain() {
    local listed line path
    local -a entries=()
    listed=$(security list-keychains -d user) || return 1
    while IFS= read -r line; do
        [ -n "$line" ] || continue
        if [[ $line =~ ^[[:space:]]*\"(.*)\"[[:space:]]*$ ]]; then
            path=${BASH_REMATCH[1]}
        else
            echo "Could not read the keychain search list; leaving it intact." >&2
            return 1
        fi
        [ "$path" != "$KC" ] || return 0
        entries+=("$path")
    done <<< "$listed"
    entries+=("$KC")
    security list-keychains -d user -s "${entries[@]}"
}

if [ -f "$KC" ] && has_identity; then
    register_keychain
    echo "Reusing the signing identity in $KC."
    exit 0
fi
PW="${MIDDLEBIRD_SIGN_PASSWORD:-}"
if [ -z "$PW" ]; then
    if ! [ -t 0 ]; then
        echo "Run setup in a terminal or supply MIDDLEBIRD_SIGN_PASSWORD from your secret store." >&2
        exit 1
    fi
    IFS= read -rs -p "Signing keychain password: " PW
    printf '\n' >&2
    if [ ! -f "$KC" ]; then
        IFS= read -rs -p "Confirm password: " confirmation
        printf '\n' >&2
        [ "$PW" = "$confirmation" ] || { echo "Passwords differ." >&2; exit 1; }
        unset confirmation
    fi
    [ -n "$PW" ] || { echo "A nonempty password is required." >&2; exit 1; }
fi
if [ -f "$KC" ]; then
    security unlock-keychain -p "$PW" "$KC"
    if has_identity; then
        register_keychain
        echo "Reusing the signing identity in $KC."
        exit 0
    fi
fi
mkdir -p "$(dirname "$KC")"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
cat > "$TMP/request.cnf" <<'CONF'
[req]
distinguished_name = dn
x509_extensions = signing
[dn]
[signing]
basicConstraints = critical,CA:false
keyUsage = critical,digitalSignature
extendedKeyUsage = critical,codeSigning
CONF
openssl req -x509 -newkey rsa:2048 -nodes -days 7300 -subj "/CN=$NAME" \
    -config "$TMP/request.cnf" -keyout "$TMP/key.pem" -out "$TMP/cert.pem"
# -legacy: macOS's security tool cannot read OpenSSL 3's default PKCS#12 ciphers.
LEGACY=""
if openssl version | grep -qE '^OpenSSL [3-9]'; then LEGACY="-legacy"; fi
openssl rand -hex 32 > "$TMP/export-password"
openssl pkcs12 -export $LEGACY -inkey "$TMP/key.pem" -in "$TMP/cert.pem" -name "$NAME" -out "$TMP/id.p12" -passout "file:$TMP/export-password"
[ -f "$KC" ] || security create-keychain -p "$PW" "$KC"
security set-keychain-settings "$KC"
security unlock-keychain -p "$PW" "$KC"
security import "$TMP/id.p12" -k "$KC" -P "$(cat "$TMP/export-password")" -T /usr/bin/codesign >/dev/null
security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k "$PW" "$KC" >/dev/null
register_keychain
echo "Created signing identity \"$NAME\" in $KC. \`make build\` now signs bin/middlebird with it."
