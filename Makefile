VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/jannosiilbek/Middlebird/internal/version.Version=$(VERSION)
# The embedded Info.plist names Middlebird in macOS permission prompts (Reminders, Calendars).
ifeq ($(shell uname -s),Darwin)
LDFLAGS += -extldflags=-Wl,-sectcreate,__TEXT,__info_plist,$(CURDIR)/packaging/macos/Info.plist
endif

# Local code-signing identity (see scripts/sign-setup.sh). macOS ties Full
# Disk Access to the binary's signature; a stable one survives rebuilds.
SIGN_KEYCHAIN ?= $(if $(MIDDLEBIRD_SIGN_KEYCHAIN),$(MIDDLEBIRD_SIGN_KEYCHAIN),$(HOME)/.middlebird/codesign.keychain-db)
SIGN_ID := Middlebird Local Code Signing

.PHONY: all build macos-app install mcpb sign-setup test e2e sim lint vuln docs check clean

all: check build

# Build to a temporary file, sign it, then rename it into place, so a
# running `middlebird serve` never sees its binary modified underneath it.
build:
	go build -trimpath -ldflags '$(LDFLAGS)' -o bin/middlebird.new ./cmd/middlebird
	@if [ -f "$(SIGN_KEYCHAIN)" ]; then \
		if [ -n "$$MIDDLEBIRD_SIGN_PASSWORD" ]; then \
			security unlock-keychain -p "$$MIDDLEBIRD_SIGN_PASSWORD" "$(SIGN_KEYCHAIN)" || exit 1; \
		fi; \
		codesign -f --keychain "$(SIGN_KEYCHAIN)" -s "$(SIGN_ID)" -i dev.middlebird bin/middlebird.new || exit 1; \
		echo "signed bin/middlebird with $(SIGN_ID)"; \
	elif [ "$$(uname -s)" = Darwin ]; then \
		echo "note: bin/middlebird is ad-hoc signed; run \`make sign-setup\` once so macOS permissions survive rebuilds"; \
	fi
	mv -f bin/middlebird.new bin/middlebird

# AppKit uses the bundle icon in Finder and privacy settings.
macos-app: build
	python3 packaging/macos/bundle.py bin/middlebird "$(SIGN_KEYCHAIN)" "$(SIGN_ID)"

# Puts `middlebird` on PATH as a symlink to bin/middlebird, so rebuilds need no
# reinstall and macOS permissions stay with bin/middlebird.
BINDIR ?= $(shell brew --prefix 2>/dev/null || echo /usr/local)/bin
install: build
	mkdir -p "$(BINDIR)"
	ln -sf "$(CURDIR)/bin/middlebird" "$(BINDIR)/middlebird"
	@echo "linked $(BINDIR)/middlebird -> bin/middlebird"

# Claude Desktop extension: the stdio proxy (`middlebird mcp`) plus its manifest.
# Install by opening bin/middlebird.mcpb; the token goes in the extension settings.
mcpb: build
	rm -rf bin/mcpb && mkdir -p bin/mcpb/server
	sed 's/@VERSION@/0.0.0-$(VERSION)/' packaging/mcpb/manifest.json > bin/mcpb/manifest.json
	cp -p bin/middlebird bin/mcpb/server/middlebird
	rm -f bin/middlebird.mcpb && cd bin/mcpb && zip -qr -X ../middlebird.mcpb manifest.json server
	@echo "built bin/middlebird.mcpb"

sign-setup:
	MIDDLEBIRD_SIGN_KEYCHAIN="$(SIGN_KEYCHAIN)" scripts/sign-setup.sh

test:
	go test -race ./...

# The end-to-end features (e2e/features) against `middlebird serve --sim`, each
# scenario in its own simulated world. TAGS picks scenarios, e.g.
# `make e2e TAGS=@inbox`; failed ones leave their logs under e2e/out/.
e2e:
	MIDDLEBIRD_E2E=1 go test -count=1 ./e2e $(if $(TAGS),-args --godog.tags='$(TAGS)')

# Middlebird on a simulated world (WORLD, default e2e/worlds/demo.yaml) in a
# throwaway home. It prints its address and serves the simulation control API.
WORLD ?= e2e/worlds/demo.yaml
sim:
	MIDDLEBIRD_HOME="$$(mktemp -d)" go run ./cmd/middlebird serve --sim $(WORLD)

lint:
	go vet ./...
	golangci-lint run

vuln:
	govulncheck ./...

docs:
	go run ./cmd/middlebird docs --out docs/reference.md --openapi docs/openapi.json

check: lint test vuln

clean:
	rm -rf bin
