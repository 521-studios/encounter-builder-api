# Plan: split EB campaigns into modules and runs (oxgu.1)

Status: PLAN, approved by PM and 521-architect for PR A (2026-12-16), with architect's changes folded in. Bead `bd_521Studios-oxgu.1`.
Design: [modules-and-parties.md](../../../521-architect/docs/architecture/modules-and-parties.md), option 1 plus parties option A.
Blocks: `8l2c.5` (EB OpenAPI on the new paths), `oxgu.2` (web), `oxgu.3` (run links).

## Goals and constraints

- **Module:** authored content. **Run:** one GM's play-through of a module.
- Access checks `sub` against the module's owner or the run's GM. There is no lets-roll call on the request path.
- Staging data carries over, the test GM's campaigns included, and encounter ids are kept, so lets-roll's `eb_encounter_id` back-links still match.
- EB never breaks for the current web app or for lets-roll during the migration. The old `/campaigns/{game_id}/…` paths keep working until `oxgu.2` moves the web app and lets-roll's deep link.
- `sub` is stable across the auth-service cut-over (auth-service.md: "sub stays stable", the lets-roll user id), so owners keyed by today's `sub` survive it.

## Data model (same table, new keys; no infrastructure change)

| pk | sk | Holds |
|---|---|---|
| `MODULE#<id>` | `META` | `id, owner_sub, name, created_at, updated_at` |
| `MODULE#<id>` | `ENCOUNTER#<eid>` | authored encounter (every field not listed under progress) |
| `MODULE#<id>` | `CHAPTER#<cid>` | chapter, as today |
| `MODULE#<id>` | `SETTINGS` | expected-party defaults, as today |
| `RUN#<id>` | `META` | `id, module_id, gm_sub, name, lets_roll_game_id?, party_id?, created_at` |
| `RUN#<id>` | `PROGRESS#<eid>` | play state of one encounter (below), plus the `released` guard attribute |
| `OWNER#<sub>` | `MODULE#<id>` | pointer: list a user's modules |
| `GM#<sub>` | `RUN#<id>` | pointer: list a user's runs |
| `LRGAME#<game_id>` | `RUN#<rid>` | pointer: one per run linked to this lets-roll game (a group plays several modules over time) |
| `LRGAME#<game_id>` | `DEFAULT` | `{run_id}`: the run the compat `/campaigns` routes, kill reports and lets-roll's deep link resolve to |

- Ids are new ULIDs for modules and runs. **Encounter and chapter ids are kept.**
- I use pointer items rather than GSIs. They're written in the same `TransactWriteItems` as their target and need no table change. `DynamoAPI` gains `TransactWriteItems` and `BatchWriteItem`.
- A lets-roll game may link several runs. Each `LRGAME#/RUN#` pointer is written in the same transaction as its run `META`. `DEFAULT` is set once, with `attribute_not_exists`, by the migration or by the compat first-write. (architect)

### Authored vs progress

Progress (moves to `RUN#/PROGRESS#<eid>`):
- `status`, `closeout_notes`, `completed_at`, `released_at`
- `combat_push`, `kills`, `release_push`
- **The play-time state nested in content:**
  - each treasure line's `state`, `state_note`, `qty_moving`
  - each coin drop's `state`, `state_note`
  - each pool's `not_found`

  These are stored as `outcomes: { <content item id>: {state, state_note, qty_moving, not_found} }` and merged back on read. A release reads the merged view, as today.

Authored: everything else, including `party_level`/`party_size` and the map region and image.

Expected party stays authored (architect). A later run override goes on `RUN#/META` as optional `party_level`/`party_size`, and the display uses the override if set, otherwise the module default. No migration is needed for it, and it is not part of oxgu.1.

Outcomes keyed to content items that later disappear from the module are kept but ignored on read. Authored edits never rewrite a released run's receipts. A release also stores the authored part as `released_as` on the progress item, and the run serves that from then on; only chapter, exits and map stay the module's (y95w).

## API

| New path | Access | Notes |
|---|---|---|
| `GET/POST /api/app/modules` | caller | list mine (`OWNER#`) / create (owner = caller) |
| `GET/PUT/DELETE /api/app/modules/{mid}` | owner | `META` (name). DELETE with runs still pointing at the module returns 409 listing them. Runs are never cascade-deleted, because they hold play history. |
| `/api/app/modules/{mid}/encounters…`, `/chapters…`, `/settings` | owner | today's handlers, authored fields only. Map-image upload URLs live here. |
| `GET/POST /api/app/runs` | caller | list mine (`GM#`) / create `{module_id}` (the caller must own the module, for now) |
| `GET /api/app/runs/{rid}` | gm | `META` |
| `GET /api/app/runs/{rid}/encounters[/{eid}]` | gm | the module's authored encounter merged with this run's progress (the shape the web app reads today) |
| `PUT /api/app/runs/{rid}/encounters/{eid}` | gm | progress fields only |
| `POST /api/app/runs/{rid}/encounters/{eid}/release`, `/release/retry`, `/push-combat`, `/kills` | gm | today's handlers. Push uses `run.lets_roll_game_id`; release uses `run.party_id`. |
| `POST /api/app/lets-roll/games/{gid}/runs/{rid}/encounters/{eid}/kill-reports` | service | lets-roll's service token, as today |

**Compat:** the old `/api/app/campaigns/{game_id}/…` routes stay. They resolve `LRGAME#<game_id>/DEFAULT` to the run, and the run to its module.
- They keep today's lets-roll `am_gm` check, because the caller there is identified by a game.
- A `PUT` splits the body into authored and progress parts and writes both in one transaction. The released guard is the condition on the progress item.
- A game with no run yet (a GM opening EB from a lets-roll game for the first time after the migration) creates a module and run on the first write, owned by the caller. This is what happens today when a campaign item is first written.
- The compat routes are removed after `oxgu.2` ships and lets-roll's "Open in Encounter Builder" link stops passing `?campaign=<game_id>`. That needs a lets-roll PR, which I'll ask for at that time.

**Map image keys:** the web app resends `map_image` on every save, and today the key must sit under `maps/<campaign_id>/…`.
- After the migration the prefix becomes `maps/<module_id>/…`.
- `Resolve` will accept the **currently stored key unchanged** whatever its prefix. Only a *new* key must sit under the module's prefix. Inline content images get the same rule (`keepContentImages` already skips known keys).
- So no S3 objects move. Old objects stay where they are.

## Migration

`cmd/migrate` is a Go command using the same store package. Its source of GM `sub`s is a CSV of `game_id,gm_user_id`, exported from lets-roll staging (`tools/db`: `select id, user_id from games`).

For each `CAMPAIGN#<game_id>` partition:
1. Create `MODULE#` (owner = the game's GM, name = the lets-roll game name, read from the same CSV), `RUN#` (gm = the same, `lets_roll_game_id` = game_id, `party_id` = game_id as a stopgap, because PT parties are still keyed by game id), the `OWNER#`/`GM#`/`LRGAME#/RUN#` pointers, and `LRGAME#/DEFAULT`.
2. Copy each encounter: authored to `MODULE#/ENCOUNTER#<eid>`, progress to `RUN#/PROGRESS#<eid>`. Copy chapters and settings across as they are.

How it runs:
- **Idempotent and non-destructive.** `CAMPAIGN#` items are never written or deleted. A rerun reuses the existing `LRGAME#` run and module, and copies an item only if the `CAMPAIGN#` copy's `updated_at` is newer.
- `--dry-run` prints counts per game: encounters, chapters, settings, games with no GM in the CSV. Games with no GM are skipped and reported, not guessed.
- Before the first real run, take an on-demand DynamoDB backup (PITR is already on).

## Rollout (staging; prod is not in use until M4, but runs the same steps when dispatched)

1. **PR A (no behaviour change):** add the store and model for module/run, plus `cmd/migrate` and its tests. Deploy, then dry-run on staging and send the counts to the PM.
2. **Migrate staging** for real, then spot-check that the test GM's campaigns read back identically through a test harness that compares the old shape with the merged run view.
3. **PR B (the switch):** new routes, with the compat routes moved onto the new layout. Immediately after the staging deploy, rerun migrate to catch any write made on the old code during the deploy window (newest-wins on `updated_at`). Then run the staging E2E suite and the lets-roll push e2e (recipe: memory `staging-push-e2e`).
4. **oxgu.2 (web)** moves to the new paths and adds the modules list and "Run this module".
5. **Contract:** after oxgu.2 and the lets-roll deep-link change, and a week's soak, remove the compat routes and delete the `CAMPAIGN#` items (a backup first).

**Rollback:**
- Until step 3, there is nothing to roll back: old code and old items are untouched.
- After step 3, redeploy the previous Lambda version (guarded CD dispatch). It reads the untouched `CAMPAIGN#` items. Writes made on the new layout since the switch are lost unless I copy them back. `cmd/migrate --reverse` copies module, run and progress back into `CAMPAIGN#` newest-wins, and is built in PR A so it exists before it's needed.

## As run on staging (2026-12-16)

- **PR A** (#61), **module-only report** (#62) and **PR B** (#63) are merged. PR B
  shipped only the compat switch (`store.Compat` behind the existing routes; `requireGM`
  calls `Ensure`). The new `/modules` and `/runs` routes moved to oxgu.2.
- **Order used:** on-demand backup, dry run, then the **write pass immediately before PR
  B deployed** with the staging E2E idle, then a rerun right after. The migration copies
  writes but never deletes, so anything deleted between an earlier write and the switch
  would come back in the module. Keeping that window to minutes avoids it, and the
  report lists module-only items (new or resurrected) for hand deletion. Production at
  M4 uses the same order: `migrate -write`, deploy, then `migrate -write -force`.
  Without `-force`, a forward write refuses any game that already has a DEFAULT run,
  so a stray rerun can't bring back deleted encounters. Backfill new run pointers
  with `migrate -pointers -write`, which re-puts runs only.
- **Counts:** game 1: 46 encounters, 9 chapters, settings. Game 2: 27 encounters,
  2 chapters. Game 3: settings only. The rerun after the switch wrote 0.
- **Verification:** the full staging E2E (43 specs, including a templated combat push)
  passed against the switched Lambda. All 1,203 requests since the switch returned 2xx.
- **Co-GMs:** none. lets-roll's `am_gm` is the game owner only, and `game_roles` has no
  GM role, so `gm_sub` = `games.user_id` is exact.
- **For oxgu.2** (from architect review): with several runs per module, deleting a module
  encounter must return 409 while any run holds a released progress item for it. Uploads
  on `/modules` paths use `maps/<module_id>/`, and `Resolve` must accept the stored key.

## Out of scope here

- PT's own `PARTY#<ulid>` migration (the party-treasure session). When PT migrates (32oq.1), it must hand EB a game_id→party_id map so runs get re-pointed. That dependency is on oxgu.3.
- Module sharing and co-GMs.
- The web UI (`oxgu.2`).
- Run ↔ party linking UI (`oxgu.3`).
- OpenAPI (`8l2c.5`), which follows PR B on the new paths.
