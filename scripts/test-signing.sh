#!/bin/bash
# Runs only on a disposable macOS CI runner, with an isolated keychain.
set -euo pipefail
: "${RUNNER_TEMP:?requires a disposable runner}"
dir=$(mktemp -d "$RUNNER_TEMP/middlebird-signing.XXXXXXXX")
export MIDDLEBIRD_SIGN_KEYCHAIN="$dir/test.keychain-db"
export MIDDLEBIRD_SIGN_PASSWORD
MIDDLEBIRD_SIGN_PASSWORD=$(openssl rand -hex 32)
trap 'security delete-keychain "$MIDDLEBIRD_SIGN_KEYCHAIN" >/dev/null 2>&1 || true; rm -rf "$dir"' EXIT

# Stub only Go compilation. The setup, Keychain, codesign and Makefile
# replacement of the executable are the actual installation paths.
mkdir -p "$dir/tools" "$dir/build/bin"
printf 'int main(void) { return 0; }\n' >"$dir/probe.c"
cc "$dir/probe.c" -o "$dir/probe"
export SIGNING_TEST_BINARY="$dir/probe"
cat >"$dir/tools/go" <<'STUB'
#!/bin/sh
set -eu
while [ "$#" -gt 1 ]; do
    if [ "$1" = -o ]; then exec cp "$SIGNING_TEST_BINARY" "$2"; fi
    shift
done
exit 1
STUB
chmod +x "$dir/tools/go"
repo=$(pwd)
security list-keychains -d user >"$dir/search-before"
make sign-setup
security list-keychains -d user >"$dir/search-after"
python3 - "$dir/search-before" "$dir/search-after" "$MIDDLEBIRD_SIGN_KEYCHAIN" <<'PYTEST'
import shlex
import sys
from pathlib import Path
before, after = (shlex.split(Path(p).read_text()) for p in sys.argv[1:3])
assert after == before + [sys.argv[3]], (before, after)
PYTEST
identity() { security find-certificate -c 'Middlebird Local Code Signing' -p "$MIDDLEBIRD_SIGN_KEYCHAIN" | openssl x509 -noout -fingerprint -sha256; }
before=$(identity)
(cd "$dir/build" && PATH="$dir/tools:$PATH" make -f "$repo/Makefile" build VERSION=test)
codesign --verify --strict "$dir/build/bin/middlebird"
codesign -d -r- "$dir/build/bin/middlebird" 2>&1 | grep -q 'dev.middlebird'
# Setup with the password unset must reuse an existing identity.
(unset MIDDLEBIRD_SIGN_PASSWORD; make sign-setup </dev/null)
test "$before" = "$(identity)"
security list-keychains -d user | cmp - "$dir/search-after"
security lock-keychain "$MIDDLEBIRD_SIGN_KEYCHAIN"
digest=$(shasum -a 256 "$dir/build/bin/middlebird")
if (cd "$dir/build" && MIDDLEBIRD_SIGN_PASSWORD=$(openssl rand -hex 32) PATH="$dir/tools:$PATH" make -f "$repo/Makefile" build VERSION=test); then
    echo "Unexpected success with an incorrect keychain password" >&2
    exit 1
fi
test "$digest" = "$(shasum -a 256 "$dir/build/bin/middlebird")"
(cd "$dir/build" && PATH="$dir/tools:$PATH" make -f "$repo/Makefile" build VERSION=test)
codesign --verify --strict "$dir/build/bin/middlebird"

# Verify the app wraps the same CLI and keeps the configured signing identity.
app="$dir/build/bin/Middlebird.app"
for pass in 1 2; do
    python3 packaging/macos/bundle.py "$dir/build/bin/middlebird" "$MIDDLEBIRD_SIGN_KEYCHAIN" "Middlebird Local Code Signing"
    codesign --verify --strict "$app"
    "$app/Contents/MacOS/middlebird"
done
test "$(plutil -extract CFBundleIconFile raw "$app/Contents/Info.plist")" = Middlebird.icns
cmp packaging/macos/Middlebird.icns "$app/Contents/Resources/Middlebird.icns"
codesign -dv --verbose=2 "$app" 2>&1 | grep -q '^Authority=Middlebird Local Code Signing'
