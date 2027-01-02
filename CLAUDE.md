# encounter-builder-api

Go Lambda backend for the Encounter Builder, part of the 521 cluster. Serves
`/api/app/*`; authenticates via auth-service (the 521 OIDC provider) and stores encounters
in DynamoDB. Architecture: `../521-architect/docs/architecture/encounter-treasure-cluster.md`.

## Layout
```
encounter-builder-api/
├── service/                  # Go module (root at service/)
│   ├── cmd/lambda/           # Lambda entrypoint (chi via API-GW-v2 proxy)
│   ├── cmd/local/            # local net/http server (:8090)
│   └── internal/
│       ├── api/              # NewRouter + handlers (routes under /api/app)
│       └── auth/             # OIDC bearer-token verification (JWKS)
├── terraform/                # Lambda + Function URL + DynamoDB
└── .github/workflows/        # ci.yml (gofmt+vet+test), deploy.yml (guarded CD)
```

## Auth
Every non-health route requires a valid bearer access token minted by
auth-service, except `mountExamples`' (r8kxw): the list of example modules and reading one answer with
no token, and `TestOnlyExamplesAnswerWithNoToken` walks every route for it. `internal/auth` fetches the provider's JWKS (via OIDC
discovery from `OIDC_ISSUER`), caches it, and verifies RS256 signature + `iss`
+ `exp` + (optional) `aud` offline on the request path, and refuses an ID token (it has `azp`). The verified `sub` is on
the request context (`auth.Subject(ctx)`). This is app-level authZ on top of the
Function URL's AWS_IAM/CloudFront-OAC network gate.

The bearer is read from `Authorization: Bearer <jwt>`, or, as a fallback, from
`X-Access-Token` (raw JWT). The fallback exists because behind CloudFront Lambda
OAC the viewer's `Authorization` header is overwritten by the OAC SigV4
signature, so the SPA forwards the OIDC token in `X-Access-Token` (passed through
by the CloudFront origin-request-policy). The JWT is fully verified either way.

API tokens (8l2c.3, `../521-architect/docs/architecture/public-api.md`): `aud` may
also be `encounter-builder-<ENV>-api`, a token minted from a user's personal API token.
Those are scope-checked (GET needs `eb.read` or `eb.write`, anything else `eb.write`;
a miss is 403 `insufficient_scope`); SPA tokens aren't. Role checks apply to both.

Who can see the app (04mpl.6, `../521-architect/docs/architecture/admin-app.md`): auth-service's `apps` claim
must name `encounter-builder`, or the answer is 403 `not_open` (`open` in router.go). Missing claim = empty list, so
auth-service ships the claim first and goes back last. Not checked: the two invite routes, requests with no token, and
Let's Roll's own calls. A new route goes inside a checked group; `TestClosedToWhoCantSeeIt` walks the router. Accepting
an invite first asks auth-service to let the person in (`internal/invited`, scope `apps:invite`), before the link is used up.

API contract: `openapi.yaml` (root symlink to `service/internal/api/openapi.yaml`,
embedded and served at `/api/app/openapi.yaml`). `TestOpenAPICoversEveryRoute` fails
when a router route is missing from it, or it documents one that doesn't exist; new
routes ship in the spec. Kept out of it (`internal` in the test): the server-to-server
kill-reports route. API clients build on `/me`, `/modules`, `/runs`.

Env: `OIDC_ISSUER` (required), `OIDC_AUDIENCE` (the SPA client_id), `ENV`,
`LETS_ROLL_URL` (lets-roll's API host; set it, as unset it falls back to
`OIDC_ISSUER`, which is auth-service), `SVC_OIDC_ISSUER` (service-token
issuer; defaults to `OIDC_ISSUER`),
`MEMBERSHIP` (6gju.14; "true" asks membership-service who GMs a game and which games a
user has, `internal/membership`, on `LETS_ROLL_URL`'s host with EB's `mem:read` token;
otherwise lets-roll's `/api/v1/games` with the user's own token),
`ENCOUNTERS_TABLE`, `MAPS_BUCKET` (optional; unset makes map uploads 503),
`PARTY_TREASURE_URL` (optional; unset disables the release push, retry 503s, and
`/me` reports `party_treasure: false` so the SPA hides Release),
`LETS_ROLL_TASK_ROLE_ARN` (optional; lets-roll's ECS task role, whose STS
identity in `X-LR-Identity` admits calls that carry no
service token; unset, as in staging and production, makes those a 401).

Kill reports: lets-roll posts them to `/lets-roll/games/{gid}/runs/{rid}/encounters/{eid}/kill-reports`
(only a run linked to that game resolves). The `/campaigns` routes are gone (ujm4).
The other way (ribnv), a kill the GM marks in EB goes to lets-roll's `POST /games/{gid}/eb_kills` while the room is
executing (`pushKill`, same auth as the combat push); it is saved even if that fails, and the answer's `lets_roll_kill` says so.
lets-roll's pull (we5k.2.2.1, scope `eb:pull`, same caller check): `GET /lets-roll/games/{gid}/encounters`
lists the prepared/executing encounters of every run linked to the game, in module order (`LRGAME#<gid>/RUN#<rid>`
pointers; `?all=1` adds the closed-out rooms); `GET …/runs/{rid}/encounters/{eid}` is one room's push body
plus its `status`, and never writes (t0bu8: looking isn't playing); `POST …/pull` returns the same and moves a
prepared, complete or skipped room to executing, clearing a closed-out one's kills for a fresh fight and answering `reopened: true` (released: 409 with `status`; lets-roll fights it from the read); `POST …/receipt` stores the lets-roll encounter id;
`POST …/put-back` with that id returns a room nobody was hurt in to prepared (z0t85; 409 if a creature is down or it's another encounter's). Internal, so not in openapi.yaml.

Service tokens (we5k.2.6, `../521-architect/docs/architecture/auth-service.md`):
a kill report carrying `X-Service-Token` is judged only as a client-credentials
JWT with `aud` = `encounter-builder-<env>-svc` and scope `eb:kill-report`, at most
5 min to live. Without that header it falls back to `X-LR-Identity` (lrident),
the scheme from before auth-service, which no deployed environment turns on.
Outbound, when the service issuer differs from `LETS_ROLL_URL` (as deployed),
the combat push sends EB's client-credentials token (scope `lr:eb-push`,
`internal/svctoken`, secret `auth-service/<env>/clients/encounter-builder-<env>`)
in `X-Service-Token` and the GM's token in `X-Access-Token`, instead of the STS
identity. If that secret can't be read, the push stays off.

## Storage (oxgu.1)
A payload over DynamoDB's 400 KB item limit is stored gzipped as a binary attribute (hm8b;
`encodePayload`/`decodePayload`). JSON answers are gzipped too: Lambda caps one at 6 MB, and a
list returns every encounter in full. A save over the 1 MiB request cap is a 413.

One DynamoDB table. Authored content lives in `MODULE#<id>` (META, ENCOUNTER#,
CHAPTER#, SETTINGS) and play state in `RUN#<id>` (META, PROGRESS#<eid>). `store.Compat`
splits or merges each encounter (`model.SplitEncounter`/`MergeEncounter`) by the
route's scope. `LRGAME#<game_id>/DEFAULT` marks a migrated game's main run (its
pushes say `eb_main_run`; it can't be unlinked). `/api/app/modules[/{mid}/encounters|chapters|settings]`
serves a caller's own modules (authored fields only; answers carry `module_id`, never
`campaign_id`). `/api/app/runs[/{rid}/encounters…]` serves a GM's runs of their
modules: encounters merged with the run's play state, writes play state only (an
authored edit is a 400), push and release only once the run is linked to a lets-roll
game or party. Handlers read the route's scope (`api/scope.go`), not URL ids. The old `CAMPAIGN#<game_id>` items are kept read-only
for `cmd/migrate` and its `-reverse` rollback. Plan: docs/plans/oxgu1-module-run-split.md.

Sharing (65f2k, `../521-architect/docs/architecture/module-sharing.md`): the owner makes a link that works once,
and whoever accepts it can read the module, or write in it too: chapters, rooms and settings, not its name or book
(`store/share.go`, `api/share.go`). A writer can't delete a room one of the owner's runs has started (`DeleteUnstarted`). In `mountModules` each module route
names the access it needs; one that names none is the owner's, and `TestModuleRoutesByAccess` walks them all. Guests
never run a shared module: `POST /modules/{id}/copy` makes it theirs (rooms as stored JSON, same ids, pictures copied).
Every room, chapter, settings and module is read with a `rev` (`store/rev.go`), a hash of its stored JSON, never stored
itself. A PUT that sends it back is a 409 with `current` if someone has saved since; one without it writes over what's there.
A run's `rev` is the module's room's. A new type read with a rev needs `Stored` and `SetRev` (`model/modulerun.go`).
Invite tokens travel only in bodies, never a path or a log. No answer may carry another person's `sub`.

A module's and a chapter's own text and pictures (qkv8e) are `content`, a `model.Story`: rows as in a room's content, but only
markdown, box_text and image. The module's are in its SETTINGS, not its META, because someone with write access may change them.
A save that leaves `content` out keeps it. Pictures sit under `maps/<module>/settings/` or the chapter's own prefix.

Example modules (r8kxw, module-sharing.md section 11): an admin (`auth.Admin`) opens their own module with
`PUT /modules/{id}/open`, and everyone may read and copy it (`store/open.go`, `api/open.go`; list row `OPEN`/`MODULE#<id>`).
`store.ModuleAccess` leaves that out, so an invite still works; `withAccess` adds it, with `via: "open"`, whose reader sees
`open.holder` and never `owner_name`. Change a module's META only through `EditModule`, or a rename could undo a closing.
Copies carry `credits`, which nothing removes. `OpenTerms` is the version of the text in the web app: change both together.

`cmd/forget` lists or deletes all we hold of one person (oh8o9.3.4), from `store.PersonData`. A new kind of
item or image that belongs to a person must be added there and to its test.

Monster images (evzz): a creature row's `image.key` is an upload under the encounter's
`maps/` prefix, from `map-image/upload-url` or `image-from-url` (`internal/imagefetch`: a pasted
link is downloaded once under an SSRF guard and never logged).
Hidden data (jzaga): `internal/imageclean` cuts EXIF (location), XMP, comments and trailing bytes from every picture,
keeping only its rotation. A link's is cleaned before it's stored; a browser's upload sits as sent, `no-store` and
pending, until the first save that uses it (`keepUpload`) replaces it under the same key or deletes an unreadable one. Push and pull send it as
`image_path`, a path; lets-roll adds the host.

## Dev
```bash
docker compose up                        # Air hot-reload on :8090
# on ares (Devon, 2026-12-17): every go build/vet/test, reviewers' too, throttled + capped;
# check `uptime` and /proc/pressure/memory between rounds
cd service && GOFLAGS=-p=4 GOMAXPROCS=4 nice -n 19 ionice -c3 \
  systemd-run --user --scope -q -p MemoryMax=2G go test ./...   # unit tests
# live-provider auth check (needs network):
cd service && OIDC_ISSUER=https://auth.staging.521studios.com go test ./internal/auth -run Live
tofu fmt -check -recursive terraform  # on ares the IaC CLI is tofu; terraform isn't installed
```

## Deploy
Guarded CD (matches infra-frontend): staging auto-applies on merge to `main`;
production is manual `workflow_dispatch`. The apply refuses to destroy/replace
any resource (notably the DynamoDB table) unless dispatched with
`confirm_destroy=true`. Build is `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 -> bootstrap`.

## Conventions
- `gofmt` clean (CI + pre-commit gate); `go vet` clean; tests via `go test`.
- All work via PR; staging deploys on merge.
