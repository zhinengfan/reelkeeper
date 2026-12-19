#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
export GOTOOLCHAIN=local
# Darwin rejects Go 1.22 test binaries without LC_UUID.
case "$(go env GOOS)/$(go env GOVERSION)" in
  darwin/go1.22*) export GOFLAGS="${GOFLAGS:-} -ldflags=-linkmode=external" ;;
esac
make fmt-check
go mod verify
go build -mod=readonly ./...
go vet -mod=readonly ./...
go vet -mod=readonly -tags integration ./...
go test -mod=readonly -tags playhook -count=1 ./internal/play
go test -mod=readonly -p 1 -timeout 900s -count=1 ./...
RK_SEED_STATUS_FIXTURE=1 go test -mod=readonly -tags integration -count=1 -run '^TestIntegrationStatus$' ./cmd/rk
go test -mod=readonly -race -count=10 ./internal/store -run '^Test(CompetingTitleTransitionsEmitOnce|TitleRetryRollsBackWithEvent)$'
go test -mod=readonly -race -count=10 ./internal/source/cms
go test -mod=readonly -race -count=10 ./internal/play -run '^Test(StartupCached|StartupMirrorStillAppearsInDiagnosticsAtBudgetExpiry|MeasureFair|FairSchedule|FirstSegment|Truncated|HTMLManifest|MasterVariant|MediaFailures|ExplicitM3U8|QuorumSettle|MirrorDetail)'
go test -mod=readonly -race -count=5 ./cmd/rk -run '^TestAutoRoundSharesStrictCMSGateAcrossFinderVerifierAndDiscovery$'
