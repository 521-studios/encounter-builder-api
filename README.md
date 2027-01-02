# encounter-builder-api

Backend for the Encounter Builder — a Go Lambda serving encounters + treasure
for the 521 Studios cluster. Authenticates via auth-service
(bearer JWTs verified against its JWKS) and asks membership-service who runs
which game. Stores encounters in DynamoDB.

Part of the 521 cluster; see `../521-architect/docs/architecture/encounter-treasure-cluster.md`.

**New here?** Read `CLAUDE.md`, then the lane document, which covers this repo and the web app: what they own, traps,
checks before a merge and a release, what is waiting. It's `docs/LANE.md` in
[encounter-builder-web](https://github.com/521-studios/encounter-builder-web/blob/main/docs/LANE.md).

## Layout
- `service/` — Go module (chi router; `cmd/lambda` + `cmd/local` entrypoints; `internal/`)
- `terraform/` — Lambda + Function URL + DynamoDB
- `.github/workflows/` — CI (gofmt + test) and deploy (staging auto / prod manual)

## Local
    docker compose up        # Air hot-reload on :8090
    # or
    cd service && go run ./cmd/local
