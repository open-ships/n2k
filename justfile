golangci_lint_version := "v2.12.0"
golangci_installer_commit := "f838df1edb6265abbfa24f5cbb7381b21c735642"
golangci_installer_sha256 := "1022ddb4d87ed252350ed03fc9677e250a4ae95cc6bcd4658c2a20a8a23d390f"
secure_go_toolchain := "go1.26.12"
govulncheck_version := "v1.5.0"
gosec_version := "v2.27.1"

# list available recipes
default:
    @just --list

# ensure dev tools are installed at the right versions
setup:
    @if command -v golangci-lint >/dev/null && golangci-lint --version 2>&1 | grep -q "{{trim_start_match(golangci_lint_version, "v")}}"; then \
        echo "golangci-lint {{golangci_lint_version}} already installed"; \
    else \
        echo "Installing golangci-lint {{golangci_lint_version}}..."; \
        installer=$(mktemp) || exit 1; trap 'rm -f "$installer"' EXIT; \
        curl -fsSL https://raw.githubusercontent.com/golangci/golangci-lint/{{golangci_installer_commit}}/install.sh -o "$installer" && \
        echo "{{golangci_installer_sha256}}  $installer" | shasum -a 256 -c - && \
        sh "$installer" -b "$(go env GOPATH)/bin" {{golangci_lint_version}}; \
    fi
    @if command -v govulncheck >/dev/null \
        && govulncheck -version 2>&1 | grep -q "govulncheck@{{govulncheck_version}}" \
        && go version "$(command -v govulncheck)" 2>&1 | grep -q "{{secure_go_toolchain}}"; then \
        echo "govulncheck {{govulncheck_version}} already installed"; \
    else \
        echo "Installing govulncheck {{govulncheck_version}}..."; \
        GOTOOLCHAIN={{secure_go_toolchain}} go install golang.org/x/vuln/cmd/govulncheck@{{govulncheck_version}}; \
    fi
    @if command -v gosec >/dev/null \
        && go version -m "$(command -v gosec)" 2>&1 | grep -q "github.com/securego/gosec/v2[[:space:]]*{{gosec_version}}" \
        && go version "$(command -v gosec)" 2>&1 | grep -q "{{secure_go_toolchain}}"; then \
        echo "gosec {{gosec_version}} already installed"; \
    else \
        echo "Installing gosec {{gosec_version}}..."; \
        GOTOOLCHAIN={{secure_go_toolchain}} go install github.com/securego/gosec/v2/cmd/gosec@{{gosec_version}}; \
    fi

# run all tests
test:
    go test ./...

# require every tracked Go file to match gofmt
format-check:
    @unformatted=$(git ls-files -z '*.go' | xargs -0 gofmt -l); \
        if [ -n "$unformatted" ]; then \
            echo "tracked Go files require gofmt:" >&2; \
            echo "$unformatted" >&2; \
            exit 1; \
        fi

# verify VERSION, changelog, and published-tag consistency
release-check:
    git fetch origin --tags --force
    bash scripts/release-check.sh

# run the public, reproducible protocol evidence suite (not NMEA certification)
conformance-local:
    go run ./cmd/conformance

# prove every package-qualified evidence pattern selects compiled tests
conformance-check:
    go run ./cmd/conformance -check

# run the opt-in NGT/NGX lab matrix from a local configuration file
actisense-hardware config:
    N2K_ACTISENSE_HARDWARE_CONFIG="{{config}}" go test -count=1 -v . -run '^TestActisenseHardwareMatrix$'

# compare runtime PGN support against the current upstream schema
upstream-parity:
    UPSTREAM_PARITY=1 go test ./pgn -run TestUpstreamParity -count=1 -v

# regenerate source metadata from the pinned upstream schema revision
generate-pgn:
    go run ./cmd/pgngen

# run tests with verbose output
test-v:
    go test -v ./...

# run tests with race detector
test-race:
    go test -race ./...

# Fixed input budgets avoid the timed coordinator cancellation race (golang/go#75804).
# Each harness still fails on any error and has a hard timeout for hangs.
fuzz-smoke:
    go test ./internal/actisense -run=^$ -fuzz=FuzzParser -fuzztime=10000x -timeout=2m
    go test ./internal/adapter -run=^$ -fuzz=FuzzCANAdapter -fuzztime=10000x -timeout=2m
    go test ./internal/canbus -run=^$ -fuzz=FuzzUSBCANParseFrames -fuzztime=10000x -timeout=2m
    go test ./internal/gateway -run=^$ -fuzz=FuzzActisenseReader -fuzztime=10000x -timeout=2m
    go test ./pgn -run=^$ -fuzz=FuzzDecodeEncodeMessage -fuzztime=10000x -timeout=2m
    go test ./pgn -run=^$ -fuzz=FuzzPhysicalHeadingSetter -fuzztime=10000x -timeout=2m
    go test ./internal/transport -run=^$ -fuzz=FuzzPassiveReceiver -fuzztime=10000x -timeout=2m

# longer bounded exploration of every fuzz harness; never requires hardware
fuzz-long $duration="2m":
    go test ./internal/actisense -run=^$ -fuzz=FuzzParser -fuzztime="$duration" -timeout=15m
    go test ./internal/adapter -run=^$ -fuzz=FuzzCANAdapter -fuzztime="$duration" -timeout=15m
    go test ./internal/canbus -run=^$ -fuzz=FuzzUSBCANParseFrames -fuzztime="$duration" -timeout=15m
    go test ./internal/gateway -run=^$ -fuzz=FuzzActisenseReader -fuzztime="$duration" -timeout=15m
    go test ./pgn -run=^$ -fuzz=FuzzDecodeEncodeMessage -fuzztime="$duration" -timeout=15m
    go test ./pgn -run=^$ -fuzz=FuzzPhysicalHeadingSetter -fuzztime="$duration" -timeout=15m
    go test ./internal/transport -run=^$ -fuzz=FuzzPassiveReceiver -fuzztime="$duration" -timeout=15m

# software lifecycle/resource soak; duration and hard process timeout are explicit
reliability-soak $duration="1h" $timeout="70m":
    #!/usr/bin/env bash
    set -euo pipefail
    artifact_dir="${N2K_SOAK_ARTIFACT_DIR:-conformance-artifacts}"
    mkdir -p "$artifact_dir"
    N2K_SOAK_DURATION="$duration" go test -json -count=1 -timeout="$timeout" -run '^TestReliabilitySoak$' . | tee "$artifact_dir/soak-test-events.jsonl"

# run tests with coverage
test-cover:
    go test -coverpkg=./... -coverprofile=c.out ./...

# format all Go source files
fmt:
    gofmt -w .

# regenerate pgn/manifest.json from the initialized runtime PGN metadata
pgn-manifest:
    UPDATE_PGN_MANIFEST=1 go test ./pgn -run TestPGNManifestMatchesMetadata -count=1

# sync the pinned upstream source metadata and runtime PGN manifest
pgn-sync:
    go run ./cmd/pgngen
    UPDATE_PGN_MANIFEST=1 go test ./pgn -run TestPGNManifestMatchesMetadata -count=1

# check generated metadata and the manifest against the pinned schema revision
pgn-sync-check:
    go run ./cmd/pgngen --check
    go test ./pgn -run TestPGNManifestMatchesMetadata -count=1

# run go vet
vet:
    go vet ./...

# run golangci-lint
lint:
    golangci-lint run ./...

# run security review (vulnerability scan + static analysis)
secure:
    GOTOOLCHAIN={{secure_go_toolchain}} govulncheck ./...
    GOTOOLCHAIN={{secure_go_toolchain}} gosec -exclude-dir=.claude -exclude-generated -exclude=G115 ./...

# tidy go modules
tidy:
    go mod tidy

# measure typical read, decode, reassembly, delivery and write paths
bench:
    go test -run='^$' -bench=. -benchmem . ./pgn ./internal/adapter

# compare a stripped, pure Go reader on a fixed target across hosts
benchmark-size:
    #!/usr/bin/env bash
    set -euo pipefail
    tmp=$(mktemp -d)
    trap 'rm -rf "$tmp"' EXIT
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 go build -trimpath -buildvcs=false -ldflags='-s -w' -o "$tmp/reader" ./testdata/size
    printf 'reader (linux/amd64, %s) %d bytes\n' "$(go env GOVERSION)" "$(wc -c < "$tmp/reader")"
