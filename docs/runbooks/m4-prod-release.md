# Encounter Builder production release (M4, pmib)

One release decision for Devon. Closes oxgu for real users (signed-in EB with no
Let's Roll game) and moves EB's sign-in to auth-service (cy73.24). Written
2026-12-18 by the encounter-builder session. **Nothing here has been run against
production.** Every command below that writes to production is Devon's (or run with
his explicit go), in order.

## What production is today (read-only checks, 2026-12-18)

| Piece | State |
|---|---|
| EB-api Lambda `encounter-builder-api-production` | last deployed 2026-08-20 (dispatch of `3d4568a`). Env: `OIDC_ISSUER=https://lets-roll.521studios.com`, `OIDC_AUDIENCE=encounter-builder-web`, no `MAPS_BUCKET` |
| DynamoDB `encounter-builder-api-production` | **0 items, 0 bytes**; PITR enabled |
| EB-web `encounters.521studios.com` | bundle from the 2026-08-20 dispatch (`0baea89`), still shows "You don't GM any campaigns yet. Create one in lets-roll…" |
| S3 `521studios-production-encounter-builder-web` | prefixes `0baea89…/` and `current/` |
| infra-frontend prod `encounter_builder_cf` | routes `/api/app/*` and `/api/pfsrd2/*` (healthz 200 on both). **No `maps_s3` block**, unlike staging |
| Maps bucket `521studios-production-encounter-builder-maps` | does not exist yet (EB-api terraform creates it in step 2) |
| GitHub deploy role (prod) | `github-actions-encounter-builder-api-role`, AdministratorAccess, so the new resources in step 2 apply |
| auth-service prod | discovery 200; SPA client `encounter-builder-web-production` registered (public, redirect `https://encounters.521studios.com/auth/callback`) |
| pfsrd2-data-api prod | `suggest/unified` 200; no price fields yet (the picker just shows no price) |

Because the table is empty, the oxgu.1 migration in step 1 is expected to be a no-op.
It stays in the runbook so it's proven, not assumed, on release day.

## Order

0. Pre-flight (no prod writes except saving rollback copies)
1. oxgu.1 migration, CAMPAIGN# → MODULE#/RUN#: dry run, plus the write pass if prod has items
2. EB-api prod apply (still on the lets-roll issuer), then the migration's `-force` rerun if step 1 wrote
3. infra-frontend prod: wire `/maps/*` to the new maps bucket
4. EB-web prod dispatch (still on the lets-roll issuer)
5. Issuer switch, lets-roll → auth-service (cy73.24): EB-api then EB-web, back to back

The migration's write pass comes before the API apply, the order staging used. The new
API stops serving the old layout's routes, so the old code must still be live while
the data is copied.

**Steps 2–4 run back to back.** The live August web calls only `/api/app/campaigns/…`
(checked in its bundle). `main`'s API no longer has those routes (ujm4), so from step 2
until step 4 the production web can load but can't list or save anything. That's
acceptable on a prod with no data, but don't leave a gap.

Steps 1–4 leave sign-in as it is today. Step 5 is the only one that changes how users
sign in. It can't be split: the SPA's token issuer and the API's trusted issuer must
match.

Shell variables used below:

```bash
export P="--profile 521-Production-Admin --region us-east-2"
export TABLE=encounter-builder-api-production
export FN=encounter-builder-api-production
export WEB_BUCKET=521studios-production-encounter-builder-web
export RB=~/.cache/eb-prod-release   # rollback copies, kept off /tmp (RAM on ares)
mkdir -p "$RB"
```

## 0. Pre-flight

**Gate:** staging Staging E2E green on the EB-api and EB-web `main` commits being
released.

1. Save the current Lambda code and config (the deploy workflow publishes no Lambda
   versions, so this is the only way back to the August code):
   ```bash
   aws lambda get-function-configuration $P --function-name $FN > "$RB/lambda-config-before.json"
   curl -sSL -o "$RB/lambda-before.zip" "$(aws lambda get-function $P --function-name $FN --query Code.Location --output text)"
   unzip -l "$RB/lambda-before.zip"   # expect: bootstrap
   ```
2. Take an on-demand DynamoDB backup:
   ```bash
   aws dynamodb create-backup $P --table-name $TABLE --backup-name pre-m4-release-$(date +%Y%m%d)
   aws dynamodb list-backups $P --table-name $TABLE --query 'BackupSummaries[].[BackupName,BackupStatus]' --output text
   ```
   Wait for `AVAILABLE`.
3. Record the item count: `aws dynamodb scan $P --table-name $TABLE --select COUNT`.
   If it isn't 0, step 1 has real work: read its "if there are items" branch first.
4. Confirm the web rollback copy exists: `aws s3 ls s3://$WEB_BUCKET/` lists
   `0baea8926d6d474f7eefb3d3420461dc749161bc/`.
5. For step 5, before release day:
   - Devon's own account exists in prod auth-service, and he can sign in at
     `https://auth.521studios.com`.
   - lets-roll prod is on a build with lets-roll #231 (`b166bca`, cy73.27): `/api/v1`
     accepts auth-service user tokens. Without it, linking a run to a lets-roll game
     fails after step 5; modules still work.

## 1. oxgu.1 migration (CAMPAIGN# → MODULE#/RUN#)

Same tool and order as staging on 2026-12-16 (`docs/plans/oxgu1-module-run-split.md`,
"As run on staging"). Run it from `service/`, on ares with the usual caps.

```bash
cd service
AWS_PROFILE=521-Production-Admin AWS_REGION=us-east-2 GOFLAGS=-p=4 GOMAXPROCS=4 nice -n 19 \
  go run ./cmd/migrate -table $TABLE                # dry run
```

**Expected (empty table):** `DRY RUN, 0 campaigns in encounter-builder-api-production`.
Nothing to write; go to step 2.

**If there are items** (someone saved on the August build):
1. Export the GM map from lets-roll prod. `AWS_PROFILE=521-Production-Admin tools/db`
   opens psql; run
   `\copy (select id, user_id, name from games) to '~/.cache/eb-prod-release/games.csv' csv`.
2. Dry run with it: `go run ./cmd/migrate -table $TABLE -games $RB/games.csv`.
   Every campaign must have a GM; a skipped one is reported, never guessed.
3. The write pass, immediately before step 2's dispatch:
   `go run ./cmd/migrate -table $TABLE -games $RB/games.csv -write`.
4. Right after step 2 is green, rerun once to catch saves made on the old code while
   it deployed: `go run ./cmd/migrate -table $TABLE -games $RB/games.csv -write -force`.
   That's staging's order (write, deploy, `-write -force`); `-force` exists for exactly
   this one rerun. After step 2, the old web can't write anything (see Order), so no
   later rerun is needed.

**Checks:** the dry run prints the counts. After a write, a second dry run reports
each game as already migrated. A spot check reads one module back with the API
(`GET /api/app/modules`) as its owner.

**Rollback:** `go run ./cmd/migrate -table $TABLE -reverse -write` copies module, run
and progress back into `CAMPAIGN#`, newest wins. Pair it with step 2's rollback,
because only the old code reads `CAMPAIGN#`. Before step 2, a forward write needs no
rollback: the old code ignores MODULE#/RUN# items. Last resort: restore the pre-flight
backup to a new table (`aws dynamodb restore-table-from-backup`) and point the Lambda
at it.

## 2. EB-api prod apply

The prod job in `.github/workflows/deploy.yml` deploys `main` as it is: lets-roll
issuer, `OIDC_AUDIENCE` default (`encounter-builder-web`), no combat push, no
party-treasure release, no kill-report identity. That matches today's prod sign-in.

```bash
gh workflow run deploy.yml -R 521-studios/encounter-builder-api --ref main -f environment=production
gh run watch -R 521-studios/encounter-builder-api "$(gh run list -R 521-studios/encounter-builder-api --workflow deploy.yml -L 1 --json databaseId --jq '.[0].databaseId')"
```

The plan should only **add or change**: the maps bucket and its settings, the maps,
auth-client-secret and party-treasure-invoke role policies, and Lambda env and code.
The destroy guard refuses any delete or replace. **If it refuses, stop.** Don't
re-dispatch with `confirm_destroy=true` without reading the plan, because the table is
one of the resources.

**Checks**
```bash
curl -s -o /dev/null -w '%{http_code}\n' https://encounters.521studios.com/api/app/healthz        # 200
curl -s -o /dev/null -w '%{http_code}\n' https://encounters.521studios.com/api/app/openapi.yaml   # 200 (new code: the August build has no such route)
curl -s -o /dev/null -w '%{http_code}\n' https://encounters.521studios.com/api/app/modules        # 401 (route exists, needs a token)
aws lambda get-function-configuration $P --function-name $FN --query 'Environment.Variables' # MAPS_BUCKET now set; OIDC_ISSUER still lets-roll
aws s3api head-bucket $P --bucket 521studios-production-encounter-builder-maps                 # exists
```

**Rollback:** put the August code and env back.
```bash
aws lambda update-function-code $P --function-name $FN --zip-file fileb://$RB/lambda-before.zip --architectures arm64
aws lambda wait function-updated $P --function-name $FN
aws lambda update-function-configuration $P --function-name $FN \
  --environment "$(jq '{Variables: .Environment.Variables}' $RB/lambda-config-before.json)"
```
The new maps bucket and role policies are additive and harmless to the old code. Leave
them. The next prod apply from `main` puts the code back in step with terraform. If
step 4 already ran, roll the web back too (step 4's rollback): the new web needs the
new API.

## 3. infra-frontend prod: `/maps/*`

Production's `encounter_builder_cf` block lacks `maps_s3`, which staging has. Without
it, map uploads succeed but the images don't display. This needs a PR to infra-frontend
`terraform/environments/production/main.tf` that adds, inside `module "encounter_builder_cf"`:

```hcl
  maps_s3 = {
    bucket_name            = data.terraform_remote_state.encounter_builder_api.outputs.maps_bucket_name
    bucket_arn             = data.terraform_remote_state.encounter_builder_api.outputs.maps_bucket_arn
    bucket_regional_domain = data.terraform_remote_state.encounter_builder_api.outputs.maps_bucket_regional_domain
  }
```

It must merge only after step 2, since those remote-state outputs don't exist in
prod state until then. The 521-infra session owns that repo.

```bash
gh workflow run terraform-apply.yml -R 521-studios/infra-frontend --ref main -f environment=production
```

The plan adds an OAC, a bucket policy and an origin/behaviour on the existing
distribution. It must destroy nothing.

**Checks**
```bash
curl -s -o /dev/null -w '%{http_code} %{content_type}\n' https://encounters.521studios.com/maps/nope.png
# 403 or 404 from S3, not 200 text/html (that's the SPA fallback, meaning /maps/* isn't routed)
```

**Rollback:** revert the PR and dispatch the same workflow. The bucket and its objects
are untouched.

## 4. EB-web prod dispatch

Deploys `main` with the prod job as it is: `VITE_OIDC_AUTHORITY=https://lets-roll.521studios.com`,
client id default `encounter-builder-web` (lets-roll's Doorkeeper client, the one the
August build uses).

```bash
gh workflow run deploy.yml -R 521-studios/encounter-builder-web --ref main -f environment=production
```

The job uses the GitHub `production` environment. If that environment has a required
reviewer, approve the run in the Actions UI.

**Checks**
```bash
JS=$(curl -s https://encounters.521studios.com/ | grep -o 'assets/index-[^"]*\.js' | head -1)
curl -s "https://encounters.521studios.com/$JS" | grep -o "Create module\|GM any campaigns" | sort -u   # only "Create module"
aws s3 ls s3://$WEB_BUCKET/                                                                                # new <sha>/ prefix
```
Then Devon, signed in on `https://encounters.521studios.com`:
1. "Your modules" shows (no lets-roll dead end).
2. Create module "ZZ release check".
3. Add an encounter, wait for "Saved", reload: it's still there.
4. Delete the encounter, then the module.

This is oxgu's acceptance in prod.

**Rollback:** serve the August build again.
```bash
OLD=0baea8926d6d474f7eefb3d3420461dc749161bc
aws s3 sync s3://$WEB_BUCKET/$OLD/ s3://$WEB_BUCKET/current/ --delete \
  --cache-control "public, max-age=31536000, immutable" --exclude index.html $P
aws s3 cp s3://$WEB_BUCKET/$OLD/index.html s3://$WEB_BUCKET/current/index.html --cache-control no-cache $P
AWS_PROFILE=521-Production-Admin ./scripts/invalidate.sh encounters.521studios.com   # from the encounter-builder-web repo
```
The August web only calls `/api/app/campaigns/…`, which the new API doesn't have, so
a web rollback **must be paired with step 2's API rollback** (and step 1's `-reverse`
if the migration wrote anything). Rolling forward with a fix is usually the better
move.

## 5. Issuer switch: lets-roll → auth-service (cy73.24)

**Prep (any time before; merging changes nothing until a prod dispatch):** one PR per
repo, editing only the `deploy-production` job's env, to mirror staging:

encounter-builder-api `.github/workflows/deploy.yml`, `deploy-production` env:
```yaml
      OIDC_ISSUER: https://auth.521studios.com
      LETS_ROLL_URL: https://lets-roll.521studios.com
      SVC_OIDC_ISSUER: https://auth.521studios.com
      OIDC_AUDIENCE: encounter-builder-web-production
```
Its plan step passes them the way staging's does:
`-var="svc_oidc_issuer=${SVC_OIDC_ISSUER}" -var="oidc_audience=${OIDC_AUDIENCE}"`.
Leave `LETS_ROLL_COMBAT_PUSH` out: prod has no `lr:eb-push` client yet, so the push
stays off.

encounter-builder-web `.github/workflows/deploy.yml`, `deploy-production` → "Build SPA" env:
```yaml
          VITE_OIDC_AUTHORITY: https://auth.521studios.com
          VITE_OIDC_CLIENT_ID: encounter-builder-web-production
          VITE_LETS_ROLL_URL: https://lets-roll.521studios.com
```

**Release:** API first, then the web straight after. Between the two, signed-in
requests fail with "invalid token", because the old SPA still holds lets-roll tokens.
That lasts a few minutes, which is fine on a prod with no users yet.
```bash
gh workflow run deploy.yml -R 521-studios/encounter-builder-api --ref main -f environment=production
# when green:
gh workflow run deploy.yml -R 521-studios/encounter-builder-web --ref main -f environment=production
```

**Checks**
```bash
aws lambda get-function-configuration $P --function-name $FN --query 'Environment.Variables.[OIDC_ISSUER,OIDC_AUDIENCE,SVC_OIDC_ISSUER]'
# ["https://auth.521studios.com","encounter-builder-web-production","https://auth.521studios.com"]
curl -s -o /dev/null -w '%{http_code}\n' "https://auth.521studios.com/authorize?client_id=encounter-builder-web-production&redirect_uri=https%3A%2F%2Fencounters.521studios.com%2Fauth%2Fcallback&response_type=code&scope=openid&state=x&code_challenge=abc&code_challenge_method=S256"
# 302 (to /login)
```
Then Devon signs out, signs in again on `https://encounters.521studios.com` (it should
go to auth.521studios.com), and repeats step 4's module check. If he has a lets-roll
game, he also opens one module's "Run this module" and links the run to that game.
That exercises lets-roll `/api/v1` with an auth-service token (cy73.27). Then the
ZZ module is deleted.

**Rollback:** revert both prep PRs and dispatch both prod jobs again (API, then web),
or, faster, out of band:
```bash
aws lambda update-function-configuration $P --function-name $FN \
  --environment "$(aws lambda get-function-configuration $P --function-name $FN \
    --query 'Environment' | jq '.Variables.OIDC_ISSUER="https://lets-roll.521studios.com" | .Variables.OIDC_AUDIENCE="encounter-builder-web" | .Variables.SVC_OIDC_ISSUER="https://lets-roll.521studios.com"')"
```
plus the S3 copy and invalidation from step 4's rollback, with `OLD=<step 4's sha>`
(that bundle was built for lets-roll and matches the new API, so no API code rollback). The out-of-band fix drifts from terraform until the reverts are
dispatched, so revert the PRs as well.

## After the release

- Close oxgu (prod acceptance in step 4) and cy73.24 (prod side), and update pmib.
- cy73.26 (remove lets-roll's Doorkeeper provider) is unblocked on EB's side once step
  5 holds. party-treasure (cy73.25) still has to move too.
- Not in this release, and each stays off in prod: combat push (`LETS_ROLL_COMBAT_PUSH`,
  needs a prod `lr:eb-push` client), the party-treasure release (`PARTY_TREASURE_URL`),
  and kill reports (`LETS_ROLL_TASK_ROLE_ARN` or prod service tokens). Each is a later,
  separate switch.
- Keep `$RB` until the release has held for a week, then delete it.
