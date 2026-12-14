# HTTP API Reference

Every control-plane operation in Forge — creating a guild, registering a node, uploading a file, connecting a WebSocket, checking readiness — goes through the Go API server. This page is the endpoint-by-endpoint reference: request/response shapes, status codes, and the queue/topic keys that tie the HTTP surface to the Redis/NATS control plane underneath.

!!! note "Scope"
    This reference covers the HTTP and WebSocket surface only. For the domain model behind guild creation see [Guild Concepts](../concepts/guild-model/); for placement and reconciliation behavior behind the node routes see [Scheduler](../concepts/placement-reconciliation/).

## Routes only the leader serves

With several server replicas, only the one holding the leader lease decides placements. A follower forwards these routes to the leader's `api_address`, the address in the database's `leader` row (`api/leader_forwarding.go`):

| Method | Path |
|---|---|
| POST | `/api/guilds/{id}/relaunch` |
| POST | `/api/guilds/{id}/retry` |
| POST | `/api/guilds/{id}/upgrade` |
| POST | `/api/guilds/{id}/upgrades/{upgrade_id}/apply` |
| DELETE | `/api/guilds/{id}/upgrades/{upgrade_id}` |
| POST | `/catalog/blueprints/{id}/guilds/preflight` |
| POST | `/catalog/launch-preflights/{id}/requirements/{requirement_id}/secret` |
| POST | `/catalog/launch-preflights/{id}/requirements/{requirement_id}/oauth` |
| POST | `/catalog/blueprints/{id}/guilds/preparations` |
| POST | `/catalog/apps/{app_id}/{version}/preparations` |
| GET, DELETE | `/catalog/launch-preparations/{id}` |
| POST | `/catalog/blueprints/{id}/guilds` |
| POST | `/oauth/organizations/{org_id}/providers/{provider_id}/authorize` |
| GET | `/oauth/callback` |

The same routes under `/rustic`, where the contract is also mounted, are forwarded too. Launch preflights, launch preparations and pending OAuth flows live in the leader's memory, which is why the routes that use them go to the leader.

A follower answers `503 Service Unavailable` with `Retry-After: 5` instead when no replica holds a live lease, when the leader cannot be reached, or when the request was already forwarded once (it carries `X-Forge-Forwarded-By-Follower`). A single server takes the lease at start and serves them itself. A forwarded launch answered `503` may still have created the guild before the leader went away: look the guild up by the `guild_id` you chose before launching again.

### Launch preparation failures

Every preparation response has a `kind`: `launch`, `install` or `update`. Only a `launch` run holds capacity and reserves its placements; an install's or an update's prepares the same units on the same nodes and reserves nothing.

`GET /catalog/launch-preparations/{id}` keeps `status` at `preparing` while failed units are recorded and the others continue, and turns `failed` once the run ends with any unit failed. Every failed unit (Python on a node, or an agent environment with the agents that share it) is listed in `error.units`, with its `reason`, `cause`, `terminal`, `message` and, once the status is `failed`, `lines`, the tail of uv's output scrubbed of secrets, read from the file the node wrote to the log store for that unit (see [Logs](#get-apiguildsguild_idagentsagent_idlog)), else the node's own answer. `error.message` is the first failed unit's message and `error.terminal` is true when every failed unit's cause is final. Temporary causes are retried on the launch schedule; while a unit waits, `retrying` gives the attempt and `retry_in_s`, counted from `generated_at`. A launch's run answers only the user and organization that created it (`X-Forge-Effective-User`, `X-Forge-Effective-Org`); an install's or an update's, any member of its organization, who may also cancel it with `DELETE`. The response is capped at 512 KB.

### POST /catalog/apps/{app_id}/{version}/preparations

Starts an install run for an installed app version: Python on each node, then each agent environment, on the nodes the scheduler would place the app's agents on, materialized with the organization's default configuration (`api/app_preparation.go`). It reserves nothing and creates no guild; the run's guild id is a synthetic `prep-install-…` id.

The body is optional: `{"user_id": "...", "organization_id": "..."}`, as the install endpoints take. It may name only the caller, by the [identity rule](#who-is-asking): a body naming another user or organization is refused with `403`. Without it, the run is the caller's.

| Status | Body | Meaning |
|---|---|---|
| 202 | preparation | Install run started |
| 200 | preparation | A running or ready install run of the same version and configuration |
| 204 | none | Nothing to prepare: the app doesn't materialize with the organization's defaults (a required setting with no default). The first launch prepares it. |
| 403 | error | The user may not launch the app, or the body names another user or organization |
| 404 | error | The version isn't installed for the organization |
| 422 | error | No user or organization |
| 503 | error or failed preparation | As for a launch preparation, below |

Poll it at `GET /catalog/launch-preparations/{id}`. An app update prepares the new version on an `update` run the same way, under the chat's organization; the update record (`GET /api/guilds/{id}/upgrades/{upgrade_id}`) names it in `preparation_id` once it has started. A run that ends failed fails the update with its first failed unit's message, and the chat stays on its version. Cancelling the run with `DELETE` fails the update; cancelling the update cancels the run.

The run lives only in the leader's memory, so when an update's run ends `failed` with failed units, the update keeps the run's final snapshot in `preparation`: the same body as `GET /catalog/launch-preparations/{id}` returned at that moment, with its status, error and each unit's agents, cause, `terminal` verdict, message and lines, capped as the snapshot caps them (`api/app_preparation.go`). It is written in the same database update as the change to `failed`, so an update never reads `failed` without it. The lines were already scrubbed on the node, as in the log store, and node ids are stored as they are. The snapshot lasts as long as the update's row; it has no expiry of its own. No snapshot is kept for a cancelled update, nor for one that failed in `preparing` without a run's units: a plan that doesn't decode, "the chat is gone", "couldn't tell whether the chat runs", recovery's "the server preparing the update stopped" after the leader changed, a run that failed to start, or one that failed with no units (an expired run included). Those keep only `problem`.

`GET /api/guilds/{id}/upgrades/{upgrade_id}` returns `preparation` with the units' lines. `last_upgrade` on `GET /api/guilds/{id}/app` and each update in `GET /api/guilds/{id}/upgrades` carry it without them (no `lines` key), which keeps those responses small.

A `503` from creating or reading a preparation is either forwarding's, with `Retry-After`, or, when creating, a preparation that couldn't be set up (no capable node), whose body is a failed preparation and which has no `Retry-After`.

## Who is asking

Every route takes the caller the same way (`api/identity.go`):

- **Local identity mode** (`FORGE_IDENTITY_MODE=local`, as Studio runs Forge): every request is the local user's (`FORGE_LOCAL_USER_ID`), in the local organization (`FORGE_LOCAL_ORGANIZATION_ID`), whatever `X-Forge-*` headers it carries.
- **Hosted** (any other mode): the authenticating front end vouches for the user in `X-Forge-Effective-User` and the organization in `X-Forge-Effective-Org`. A request without them is refused with `403`. See [Identity headers](../guides/distributed-deployment/#identity-headers).
- **A body or query may name only the caller.** Older clients send `user_id`, `org_id`, `organization_id` or `requested_by`; a value naming the caller is accepted, one naming another user or organization is refused with `403`. Left out, it is the caller's.

This holds for a launch, its preflight and its preparation, an app install and an install preparation, `POST /api/guilds`, the store and dependency routes, a chat update's routes, and retry, stop and remove agent.

The **organization admin** role is held by the local user in local identity mode. On hosted Forge a request holds it only when the front end sends `X-Forge-Effective-Role: org_admin` with both identity headers, and only while the server runs with `FORGE_TRUST_ROLE_HEADER=1`. It decides for the organization; it opens no one else's chat.

## Who may open or act on a chat

A guild's **creator** is the user who created it (`created_by`). Its **participants** are its members (`GET /catalog/guilds/{guild_id}/users`). Forge holds one table of permissions and the role each needs (`api/permissions.go`), enforces it on every guild-scoped route, and tells the client which permissions the caller holds. A client shows a control when the caller holds its permission, and decides nothing else.

| Permission | Who holds it | Routes |
|---|---|---|
| `guild.open` | creator, participant | `GET /api/guilds/{id}`, its history (`GET /api/guilds/{id}/{user_id}/messages`), files and agent files (list, download), `GET …/sbom`, `GET …/app`, `GET …/upgrades[/{upgrade_id}]`, `GET …/agents/{agent_id}/log`, `GET /catalog/guilds/{guild_id}/blueprints/`, `GET /catalog/guilds/{guild_id}/users`, the sockets (`/ws/guilds/{id}/usercomms/…`, `/ws/guilds/{id}/syscomms/…`, `/rustic/guilds/{guild_id}/ws`), spans (`/rustic/observe/guilds/{guild_id}/…`), `GET /addons/boards/` and a board's messages |
| `guild.files.write` | creator, participant | upload and delete guild files and agent files, any member's included |
| `guild.boards.write` | creator, participant | `POST /addons/boards/`, add and remove a board's messages |
| `guild.relaunch` | creator | `POST /api/guilds/{id}/relaunch` (relaunch and restart) |
| `guild.retry` | creator | `POST /api/guilds/{id}/retry` |
| `guild.stop` | creator | `POST /api/guilds/{id}/stop` |
| `guild.agents.manage` | creator | `POST /api/guilds/{id}/agents/{agent_id}/remove` |
| `guild.update` | creator | `POST …/upgrade/plan`, `POST …/upgrade`, `DELETE …/upgrades/{upgrade_id}`, `POST …/upgrades/{upgrade_id}/apply` |
| `guild.members.manage` | creator | `POST` and `DELETE /catalog/guilds/{guild_id}/users/{user_id}` |
| `guild.delete` | creator | `DELETE /api/guilds/{id}` |
| `org.effects.manage` | organization admin | `POST /api/effect-agreements` with `scope: org`, withdrawing the organization's agreement |

**Refusals.** A caller who can't open the guild gets `404`, so a guild's existence isn't disclosed. A member whose role lacks the route's permission gets `403` naming it:

```json
{"detail": "only the chat's creator can do this", "permission": "guild.retry"}
```

A client should fetch the caller's permissions again on such a `403`: a member may have been removed, or a role changed, mid-session.

**What the caller holds.** A permission means "Forge would accept it here now", so the lists leave out what this Forge refuses for everyone: `guild.delete` and `guild.update` outside local identity mode, where `DELETE /api/guilds/{id}` and the update routes answer `501` (the same condition as the `guild_deletion_v1` and `app_upgrades_v1` capabilities). The routes still check the role alone, so there a creator gets the route's `501` and a participant `403`. Clients ignore a permission name they don't know.

- `GET /api/guilds/{id}` returns `permissions`, the guild permissions the caller holds, in the table's order. In local identity mode (Studio) that is every one of them; for a hosted creator `["guild.open", "guild.files.write", "guild.boards.write", "guild.relaunch", "guild.retry", "guild.stop", "guild.agents.manage", "guild.members.manage"]`; for a participant `["guild.open", "guild.files.write", "guild.boards.write"]`.
- `GET /api/me/permissions` returns `{"permissions": [...]}`, the organization permissions the caller holds: `["org.effects.manage"]` for an organization admin, else `[]`. It takes the caller as [Who is asking](#who-is-asking) says.
- `GET /capabilities` lists `permissions_v1`. A client talking to a Forge without it keeps its own rules; Forge refuses in any case.
- `can_update` on `GET /api/guilds/{id}/app` (`guild.update`) and `can_manage` on `GET /api/effect-agreements` (`org.effects.manage`) are computed from the same table and kept for one release.

Permissions are read per request from the shared database (the guild's `created_by` and its members) and the front end's headers, so every server replica gives the same answer.

**Guild lists take the caller.** `GET /catalog/users/{user_id}/guilds/` accepts only the caller's own id (in local identity mode the local user's), and its `org_id` only the caller's organization; another is `403`. `GET /catalog/organizations/{organization_id}/guilds/` accepts only the caller's organization and lists only the guilds the caller may open: those they created or are a member of.

A route whose path names a user (the history, the canonical sockets) also refuses with `403` a user other than the caller. The creator is never removed from the members (`409`). In local identity mode the local user is the creator of every guild. Routes the manager agent and Forge's own components call (`/manager/…`, `/internal/…`) are outside the check. A request the guild's manager receives as a chat message (stop, add or remove an agent) is the guild's own to handle; the table governs Forge's routes.

## Dependency profiles and implementation versions

An organization binds each dependency an app's agents need to a **profile**: an implementation (a resolver class and its package) with the organization's properties, at one version of the implementation, its **saved version**. An organization keeps every version of an implementation it has stored. Moving a profile to another version is the admin's explicit step (`PUT /catalog/dependency-profiles/{id}/implementation`).

**The version each launch gets.** An agent whose app version locks its environment gets, for each need its bindings serve, a version of the profile's implementation that fits its lock (`dependencies/versions.go`):

1. the saved version, if it fits;
2. else the newest stored version that fits;
3. else none: the need is unbound (below).

The whole profile is built from the chosen version: class, provided type, capabilities, its resolver's own needs and their keys, credential requirements and package. The profile's own fields (id, name, properties, aliases, capabilities) are kept. Credentials, the resolver's own needs and effects then use that version.

A version **fits** an agent when its package names a distribution the lock pins, at the same version (names compared PEP 503 normalised, versions as PEP 440 exact versions, extras not compared; a pin that isn't one exact `==` version, or a package the lock pins twice, doesn't fit); when it provides the type and capabilities the need asks for; when the profile's properties validate against its `properties_schema`; when its resolver's own needs resolve against the same lock, at every depth; and when it is usable: this Forge can read it, and it has passed the checks for new versions (below). An implementation whose package the lock doesn't pin, or that has no package (a platform resolver), fits only at the saved version, installed constrained by the lock as before. Each stored row is matched on its own package. A fit is a prediction from the lock: a conflict through extras or other transitive packages shows only when the environment is built, and a build that fails is final, with no retry at another version.

An agent **without a lock** gets the saved version: one with no `forge_lock`, one whose lock an agent override dropped, and one not run by `uvx`.

**One version for a shared need.** Two agents with different locks may get different versions of one profile, each installing its own package. A need used at guild or organization scope is bound once for the chat, at the one version that fits every agent sharing it, else none.

**Where the lock is read.** Preflight, launch, a chat update, a manager-added agent, effects and consent, and the fit check read each locked agent's lock from the apps folder (`FORGE_APPS_DIR`), checked against the installed package's hash, before its needs are resolved. A lock that can't be read (missing, or not matching its hash) fails as a misconfiguration (cause `forge_misconfigured`, with the message "This machine has no copy of …" or "This machine's copy of … doesn't match the installed one"; preflight answers `500` with it). Forge never falls back to the saved version for it.

**Recording the version.** Each dependency spec Forge binds carries `implementation_version`, the version it was bound to, in the agent's or the guild's stored `dependency_map`. Relaunch, re-placement, the spawn intake's credential check and the logs read it, so a chat keeps its version when a new version is stored or the profile moves; a chat update chooses again against the new version's locks. A stored spec without it is read as its profile's saved version. A client that doesn't know the field ignores it.

**No version fits.** The need is unbound, and preflight returns it as a `dependency` requirement whose `dependency.reasons` names the profile, the app version and the versions considered, and whose `dependency.no_fitting_version` says the same as fields:

```json
"no_fitting_version": {
  "profile_id": "search",
  "profile_name": "Browser Search",
  "implementation_id": "ai.rustic.browser-search",
  "saved_version": "1.1.3",
  "versions_considered": ["1.1.3", "1.3.0"],
  "app_id": "ai.rustic.scout",
  "app_version": "6.1.0"
}
```

`profile_name` is the profile's display name, else its id; `versions_considered` lists every stored version of the implementation, oldest first, those this Forge can't read included.

**New versions.** A version stored after a profile was saved is chosen for it only once it has passed the checks a profile move gets: the fit check for every installed app version it would serve, and the credential check (its OAuth requirements against the provider catalog). The server that leads runs them when a version is added (`POST /catalog/dependency-implementations`) and every minute for versions still waiting, and records the result per profile and version (`dependency_version_check`: `passed`, `failed` with the problem, or `pending`). A version that fails stays stored and is not chosen; the admin can still move the profile to it. A check that runs out of time records nothing and runs again. Saving a profile doesn't make a version still waiting usable unchecked. A chat whose lock the saved version fits never gets another version.

**The fit check.** Saving or moving a profile, and saving a binding, resolve every installed app version the change affects against each locked agent's lock, as a launch would, and build the environments the change adds. A change some app version fits only through another stored version is accepted. One that leaves an app version with no fitting version, or whose packages don't build against a lock, is refused with `409`, `detail` "profile "…"'s packages don't fit the locked packages of …" and the `conflicts` per lock.

## Effects and agreements

Some agents do things outside the chat window: open a Chrome window on the user's computer, or keep a browser profile with cookies between chats. Whoever causes it declares it, as an **effect**: a dependency implementation in its entry's `effects`, an agent class in `rustic_effects` (written on its registry entry at `forge app pack`), and, for app-packaged classes whose installed packages predate `rustic_effects`, Forge's platform registry under `class_effects`. Forge refuses to start an agent with an effect its guild's owner hasn't agreed to (`api/effects.go`).

**Which effects a launch has.** The guild's dependency map (once per guild), each agent's dependency map and bound profiles, and each agent's class. A resolver's effects are its implementation id's **newest** declaration this Forge can read, whatever version a profile pins or a launch is bound to; a profile's properties, with the schema defaults of the version the agent is bound to (see [Implementation versions](#dependency-profiles-and-implementation-versions)), decide `when`. A raw resolver spec that matches no profile takes every implementation with its class (a module-path alias, such as `…filesystem.filesystem.FileSystemResolver`, is the catalog's class). An effect applies where its `where` is the deployment's or empty: **desktop** is local identity mode with the built-in node; everything else, desktop Studio connected to a hosted Forge included, is **hosted**.

**Who agrees.** An agreement covers one declaration (`source_kind`, `source_id`, `effect_id`, `declaration_sha256`, a hash of the effect's id, where and summary): changing the wording asks again. One with `scope: org` covers every guild of the organization; one with `scope: user` covers the guilds that user owns. The owner is the guild's creator from the database, or the caller of a new launch. Agreements live in the database every server shares.

**When.** At every new launch: preflight, launch, launch preparation, `POST /api/guilds`, relaunch, retry, a manager-added agent, a chat update, and intake of every spawn request. Effects are evaluated before credentials, so a credential error can't skip them. A launch already accepted continues: its crash restarts, re-placements and retries on another node are not checked again, and a withdrawal applies at the next new launch.

### The `effect` requirement

A preflight, a relaunch's or retry's `412`, and an update plan list effects as requirements of kind `effect`, configured when an agreement covers them:

```json
{
  "id": "req_4c1f0d8e2a7b9c6d5e3f1a20",
  "kind": "effect",
  "label": "Searches in its own browser on this computer, which keeps cookies between chats and accepts cookie banners for you.",
  "optional": false,
  "status": "missing",
  "reason": "effect_not_agreed",
  "scopes": [],
  "sources": [
    {"origin": "profile", "profile_key": "browser", "profile_name": "Browser search"},
    {"origin": "agent", "agent_id": "g#scholar", "agent_name": "Scholar"}
  ],
  "effect": {
    "id": "browser-profile",
    "summary": "Searches in its own browser on this computer, which keeps cookies between chats and accepts cookie banners for you.",
    "where": "desktop",
    "declaration_sha256": "9f2c…",
    "source_kind": "implementation",
    "source_id": "ai.rustic.browser-search",
    "source_name": "Browser search",
    "profile_id": "browser",
    "implementation_id": "ai.rustic.browser-search",
    "implementation_version": "1.2.0",
    "need_keys": ["search"],
    "provided_type": "rustic_ai.serpapi.agent_ext.search.SearchTool",
    "guild": false
  },
  "action": {
    "kind": "allow_effect", "method": "POST", "href": "/rustic/api/effect-agreements",
    "body": {"scope": "user", "source_kind": "implementation", "source_id": "ai.rustic.browser-search",
             "effect_id": "browser-profile", "declaration_sha256": "9f2c…"}
  },
  "actions": [
    {"kind": "allow_effect", "method": "POST", "href": "/rustic/api/effect-agreements", "body": {"…": "as above"}},
    {"kind": "bind_dependency", "method": "PUT", "href": "/rustic/catalog/dependency-bindings"}
  ]
}
```

An agent class's effect has `source_kind: agent`, `source_id` `<app id>:<class>` (or `platform:<class>` for a class without an app), `agent_class` and `app_id`, and no Change profile. `bind_dependency` is offered only when a profile causes the effect on a new launch; a stored guild keeps its bindings. A configured row has `agreement_id` and `agreement_scope` and no action.

| `status` | `reason` | Meaning |
|---|---|---|
| `configured` | — | an agreement covers it |
| `missing` | `effect_not_agreed` | no agreement covers it: Allow records one |
| `unavailable` | `effect_unavailable_here` | a desktop-only effect on hosted Forge (a `headless: false` browser): only another profile clears it |
| `missing` | `unknown_resolver` | a resolver class no implementation has, whose class name an implementation declaring effects shares: it could hide an effect |
| `check_failed` | `effect_check_failed` | the catalog, the agreements or an implementation row the guild uses couldn't be read; no agreement clears it, trying again does once they can be |

Effects fail closed where other requirements don't: a relaunch whose credentials can't be resolved still goes ahead, but one whose effects can't be checked is refused.

### Refusals

`POST /api/guilds` and a manager-added agent (`POST /manager/guilds/{guild_id}/agents/ensure`) refuse before anything starts, with `422`:

```json
{
  "detail": "This chat needs your agreement: Searches in its own browser on this computer, which keeps cookies between chats and accepts cookie banners for you (browser-profile, from Browser search)",
  "reason": "effect_not_agreed",
  "requirements": [{"kind": "effect", "…": "as above"}]
}
```

`reason` is `effect_not_agreed`, `unknown_resolver`, `effect_unavailable_here` or `effect_check_failed` (then `requirements` is empty). The added agent isn't created.

Intake refuses a spawn request whatever it carries, reading the stored guild: it publishes a launch failure with reason `spawn_rejected` and cause **`consent_required`** (final), and answers the request with `{"request_id": "…", "success": false, "error": "<the detail above>", "reason": "spawn_rejected", "cause": "consent_required"}`. A check that can't read the database returns the request for redelivery.

### Agreement routes

Each takes the caller as [Who is asking](#who-is-asking) says. `GET /capabilities` lists `effect_agreements_v1`.

| Method | Path | Success | Notes |
|---|---|---|---|
| POST | `/api/effect-agreements` | `201`, or `200` with the active agreement | Body `{scope, source_kind, source_id, effect_id, declaration_sha256}`, as the Allow action sends it. `scope: org` needs `org.effects.manage`, an organization admin (`403` naming it otherwise). `422` for a declaration the source doesn't make now (reload the requirements). Two servers recording the same agreement at once end with one row. |
| GET | `/api/effect-agreements?source_kind=…&source_id=…` | `200` | `{organization: [...], own: [...], can_manage}`: the organization's active agreements, the caller's own, and whether the caller holds `org.effects.manage` (deprecated: read `GET /api/me/permissions`; kept for one release) |
| DELETE | `/api/effect-agreements/{agreement_id}` | `200` with the withdrawn agreement | An organization admin withdraws the organization's (`403` naming `org.effects.manage` for a member); a user their own. Another user's, or another organization's, is `404`. |

An agreement:

```json
{
  "id": "eag_3b8e5f0c1d2a4b6c8e9f0a1b",
  "org_id": "acme",
  "scope": "org",
  "user_id": "",
  "source_kind": "implementation",
  "source_id": "ai.rustic.browser-search",
  "effect_id": "browser-profile",
  "declaration_sha256": "9f2c…",
  "agreed_by": "user-1",
  "agreed_at": "2026-12-13T10:00:00Z"
}
```

A withdrawn one also has `withdrawn_by` and `withdrawn_at`.

### An implementation's effects

`GET /catalog/dependency-implementations` (and the implementation `POST /catalog/dependency-implementations` returns) lists each implementation's `effects` as the evaluator reads them, so a client shows and agrees to them without working anything out: the id's newest declaration this Forge can read (every version of an id lists the same), only those whose `where` is this deployment's or empty, each with the `declaration_sha256` an agreement to it names. `when` is listed but doesn't filter: a profile's properties decide it at launch. `effects` is `[]` for an implementation that declares none here.

```json
{
  "id": "ai.rustic.browser-search",
  "version": "1.0.0",
  "effects": [{
    "id": "browser-profile",
    "summary": "Searches in its own browser on this computer, which keeps cookies between chats and accepts cookie banners for you.",
    "where": "desktop",
    "declaration_sha256": "9f2c…"
  }],
  "…": "…"
}
```

### Effects across versions

Storing an implementation version, older or newer, is refused (`422`) when its effects, or the conditions under which they apply, go beyond the newest stored version's. A newer version must declare every effect an older one does, applying wherever (`where`: the same deployment, or empty) and whenever (`when`: a subset of the older one's conditions) the older one does; an older version stored after a newer one may declare nothing the newest doesn't cover. Built-in versions a Forge release brings are checked the same way, and one that fails is left out with an error in the log.

### Install and update review

`POST /catalog/apps/inspect` and the store's `…/inspect` list the app's agents' effects on this deployment, and installing records an agreement for each not yet agreed: `scope: org` for an organization admin, `scope: user` for anyone else. An update's review (`upgrade.effects_to_agree`) lists the new version's effects no agreement covers yet.

```json
{
  "effects": [{
    "id": "browser-profile",
    "summary": "Reads web pages in its own browser on this computer, which keeps cookies between chats and accepts cookie banners for you.",
    "where": "desktop",
    "declaration_sha256": "51aa…",
    "source_kind": "agent",
    "source_id": "ai.rustic.scholar:rustic_ai.playwright.agent.PlaywrightScraperAgent",
    "class_name": "rustic_ai.playwright.agent.PlaywrightScraperAgent",
    "agent_names": ["Web Reader"],
    "agreed": false
  }],
  "effect_agreement_scope": "org",
  "upgrade": {"effects_to_agree": [], "…": "…"}
}
```

`unavailable: true` marks a desktop-only effect on hosted Forge, which installing doesn't agree to. A chat update refused at apply says the new version "needs keys, accounts or your agreement that aren't set".

## Guild routes

Guild routes persist a `protocol.GuildSpec`, bootstrap the store rows, and enqueue the system `GuildManagerAgent` (GMA) that drives the rest of launch. The **persisted** spec — not the one you submitted — is canonical from this point on; every downstream spawn re-reads it via `store.ToGuildSpec`.

| Method | Path | Handler | Success | Notes |
|---|---|---|---|---|
| POST | `/api/guilds` | `HandleCreateGuild` | 201 / 422 | Body: `CreateGuildRequest{spec, org_id, user_id}`; the creator and organization are the caller's ([Who is asking](#who-is-asking)). `422` for an agent with an effect the caller hasn't agreed to ([Refusals](#refusals)) |
| GET | `/api/guilds/{id}` | `HandleGetGuild` | 200 / 404 | Returns the persisted guild spec plus `status` and the caller's `permissions` |
| DELETE | `/api/guilds/{id}` | `HandleDeleteGuild` | 204 / 403 / 409 / 501 | Needs `guild.delete`. The caller deletes; `user_id` and `org_id`, which older clients send, may name only the caller. `501` outside local identity mode |
| GET | `/api/me/permissions` | `handleGetMyPermissions` | 200 / 403 | The organization permissions the caller holds ([Who may open or act on a chat](#who-may-open-or-act-on-a-chat)) |
| POST | `/api/guilds/{id}/relaunch` | `HandleRelaunchGuild` | 200 / 400 / 404 | Re-enqueues the GMA if the manager agent isn't already running; replies `{"is_relaunching": <bool>}` |
| POST | `/manager/guilds/ensure` | `HandleManagerEnsureGuild` | 200 | One of several `/manager/*` metastore round-trips from the Python `GuildManagerAgent` |

### GET /api/guilds/{guild_id}/agents/{agent_id}/log

One agent's recent lines: its stdout and stderr, and the node's own lines about its launch (source `forge`), oldest first. Any replica answers, from the shared log store (`FORGE_LOG_STORE`, see [Distributed Deployment](../guides/distributed-deployment/#share-the-log-store)); no node is asked (`api/agent_log.go`). A node removes the launch's secret values and secret-like strings from each line, then writes the launch's new lines as a segment, `agents/{org_id}/{guild_id}/{agent_id}/{launch_id}/{seq}.log`, every 5 s while there are any and when the launch ends. A launch keeps at most 5 MB of segments, its oldest removed first, so lines of every attempt, on any node, are read together. A node also writes each preparation unit's output to `preparations/{preparation_id}/{node_id}/{unit}.log`, replaced on each attempt. The leader removes a launch's segments and a preparation's files hourly, 7 days after they were last written.

| Query | Default | Notes |
|---|---|---|
| `launch_id` | the agent's newest launch in the store | an earlier launch's lines, for 7 days after it ends |
| `limit` | 200 | at most 500 |

The response is `{launch_id, lines: [{at, source, text, node_id}], dropped, reason}`. With no lines, `reason` says why: `no_launch` (the agent has none in the store yet), `not_retained` (the launch is past the 7 days), `not_supported` (the node running it has no `log_store` capability: it predates the store or couldn't open it) or `store_mismatch` (the node writes another store than this server reads; the server logs the two locations). `node_gone` is no longer sent. `dropped` counts the older lines of the segments read, not of older segments.

The guild's creator and its participants may read the agents' lines ([Who may open or act on a chat](#who-may-open-or-act-on-a-chat)); anyone else gets `404`. A user agent's lines go only to that user (`403` for others). An agent that isn't in the guild gets `404`.

`GET /capabilities` names, besides the capabilities, this Forge's `forge_version` and each live node's `forge_version` and `uv_version`, for issue reports.

### POST /api/guilds

Creates and bootstraps a guild for the caller, who becomes its creator, in the caller's organization; `org_id` and `user_id` may name only them (`403` otherwise). A guild with an effect the caller hasn't agreed to is refused with `422` before anything is stored ([Refusals](#refusals)). Internally this calls `guild.Bootstrap`, which applies defaults, merges dependency maps (spec-level, then forge-home `agent-dependencies.yaml`, then the conf path), rewrites filesystem dependency roots via `ApplyFilesystemGlobalRoot`, persists `GuildModel` + `AgentModel` rows with status `requested`, and pushes a `SpawnRequest` for the `GuildManagerAgent` onto the control queue.

```bash
curl -X POST http://localhost:PORT/api/guilds \
  -H 'Content-Type: application/json' \
  -d '{
    "org_id": "acme",
    "spec": {
      "id": "my-guild-01",
      "name": "My Guild",
      "description": "demo",
      "agents": [
        {"name": "Echo", "description": "echoes",
         "class_name": "rustic_ai.agents.EchoAgent"}
      ]
    }
  }'
```

Response, `201 Created`:

```json
{ "id": "my-guild-01" }
```

Guild creation is asynchronous by design: a `201` means the request was **accepted**, not that the guild is running. Track real launch progress through the `syscomms` WebSocket — `InfraEvent`s on `infra_events_topic` and `AgentsHealthReport`/`HealthCheckRequest` on `guild_status_topic`. See [WebSocket routes](#websocket-routes) below.

### GET /api/guilds/{id}

Returns the persisted guild (agents, routes, dependency map, status) and `permissions`, the guild permissions the caller holds ([Who may open or act on a chat](#who-may-open-or-act-on-a-chat)). `404` if the ID doesn't exist in the store (`store.ErrNotFound`) or the caller can't open it.

### POST /api/guilds/{id}/relaunch

Records a row in `guilds_relaunch` and re-enqueues the `GuildManagerAgent` spawn for a guild whose manager agent isn't currently running. Refuses when guild status is `stopped` or `stopping`. The response body is `{"is_relaunching": <bool>}` — `false` means the manager was already running so nothing was re-enqueued.

| Status | Guild status | Meaning |
|---|---|---|
| `200` | any except stopped/stopping | `{"is_relaunching": true}` if the GMA was re-enqueued, `{"is_relaunching": false}` if it was already running |
| `400` | `stopped` / `stopping` | relaunch refused |
| `404` | not found | no such guild |

### Manager metastore routes

`/manager/*` is the internal channel the Python `GuildManagerAgent` uses to read and write guild/agent metadata during its own bootstrap. It is a family of round-trips, not a single call:

| Method | Path | Handler | Purpose |
|---|---|---|---|
| POST | `/manager/guilds/ensure` | `HandleManagerEnsureGuild` | Ensure guild exists; body `EnsureGuildRequest{guild_spec, organization_id}` |
| GET | `/manager/guilds/{guild_id}/spec` | `HandleManagerGetGuildSpec` | Read the persisted spec + status |
| PATCH | `/manager/guilds/{guild_id}/status` | `HandleManagerUpdateGuildStatus` | Set guild status |
| POST | `/manager/guilds/{guild_id}/agents/ensure` | `HandleManagerEnsureAgent` | Ensure an agent row (201 created / 200 existing; 409 if the ID exists with a different spec, except the guild manager, whose row is refreshed) |
| PATCH | `/manager/guilds/{guild_id}/agents/{agent_id}/status` | `HandleManagerUpdateAgentStatus` | Set agent status |
| POST | `/manager/guilds/{guild_id}/routes` | `HandleManagerAddRoutingRule` | Add a routing rule; returns `{rule_hashid}` |
| DELETE | `/manager/guilds/{guild_id}/routes/{rule_hashid}` | `HandleManagerRemoveRoutingRule` | Soft-delete a routing rule |
| POST | `/manager/guilds/{guild_id}/lifecycle/heartbeat` | `HandleManagerProcessHeartbeat` | Reconcile agent/guild status from a heartbeat |

`POST /manager/guilds/ensure` confirms the guild exists in the Go store before spawning child agents. If the guild already exists it flips status to `starting`; on the guild-missing branch it normalizes manager-supplied spec IDs (`normalizeManagerSpecIDs`), applies the filesystem global root, and writes the guild via `store.FromGuildSpec` — this is a secondary spec-writer alongside `guild.Bootstrap`. It replies with `EnsureGuildResponse{guild_spec, was_created, status}`.

!!! warning "Optional manager token"
    When `FORGE_MANAGER_API_TOKEN` is set, every `/manager/*` handler requires it — as the `X-Forge-Manager-Token` header or a `Bearer` token — and returns `401` otherwise. If the variable is unset, the routes are unauthenticated.

!!! tip "Lifecycle statuses"
    `GuildStatus` values: `requested`, `starting`, `running`, `stopped`, `stopping`, `unknown`, `warning`, `backlogged`, `error`, `not_launched`. `AgentStatus` values: `not_launched`, `starting`, `running`, `stopped`, `error`, `deleted`.

## Node control routes

These routes back the `NodeRegistry` (`scheduler.GlobalNodeRegistry`) that the placement `Scheduler` reads for capacity and health. A node is healthy only while `time.Since(LastHeartbeat) < 10s`; the reconciler declares it **dead** and evicts it at 15s.

| Method | Path | Handler | Success | Failure |
|---|---|---|---|---|
| POST | `/nodes/register` | `RegisterNodeHandler` | 201 | 422 on empty/absent `node_id`; 426 for a node older than the server |
| POST | `/nodes/{node_id}/heartbeat` | `NodeHeartbeatHandler` | 200 | 404 if unknown node |
| DELETE | `/nodes/{node_id}` | `NodeDeregisterHandler` | 204 | — |
| GET | `/nodes` | `ListNodesHandler` | 200 | returns only healthy nodes |

### POST /nodes/register

Registers or updates a worker node's capacity in the `NodeRegistry`.

```bash
curl -X POST http://localhost:PORT/nodes/register \
  -H 'Content-Type: application/json' \
  -d '{
    "node_id": "worker-1",
    "capacity": { "cpus": 8, "memory": 16384, "gpus": 0 },
    "forge_version": "0.11.0"
  }'
```

`201 Created` on success. An empty or absent `node_id` returns `422`.

`forge_version` is the node binary's Forge version. Nodes run the same Forge as their server or a newer one, so the server answers a node that sends no version, or an older one, with `426 Upgrade Required`: `Forge node 0.10.1 is older than this server (0.11.0). Upgrade nodes before servers.` Nothing is placed on a refused node. `forge client` logs the refusal and keeps registering every 5 seconds until it is accepted. The server logs each node's refusal once and counts every refusal in `forge_node_version_refusals`.

### POST /nodes/{node_id}/heartbeat

Refreshes `LastHeartbeat` (and, with a body, the ready dependency profiles) for a node registered on this replica. If the node isn't known to this replica's registry — after a server restart, or after the node's record expired and the record poll deregistered it — the server returns `404`, and the node client calls `/nodes/register` again in response.

```go
if r.StatusCode == http.StatusNotFound {
    // this registry has forgotten us; re-register the node
    _ = registerNode(ctx, config.ServerURL, body)
}
```

The heartbeat is not the node's liveness: that is the record the node writes to the broker's store every 5s (`forge:node:{node_id}` on Redis, the `forge-nodes` KV bucket on NATS), which every replica reads. A node's launches are placed elsewhere only once that record expires.

### DELETE /nodes/{node_id}

Explicitly deregisters a node from this replica's registry (`204 No Content`). It does not re-place the node's launches; the leader does that when the node's record expires. A node that is still writing its record is registered again at the next record poll.

### GET /nodes

Returns the JSON array of currently healthy `NodeState` entries — the same set `Scheduler.Schedule` filters over for best-fit placement.

!!! note "Placement is in-memory"
    Both the `NodeRegistry` and `PlacementMap` live in server memory. A control-plane restart loses tracked spawn state; recovery leans on the distributed `AgentStatusStore` (Redis/NATS, TTL'd) rather than these HTTP routes. See [Scheduler](../concepts/placement-reconciliation/) for the full reconciliation story.

## File routes

File routes wrap `filesystem.LocalFileStore`, a `gocloud.dev/blob`-backed store keyed by `(orgID, guildID, agentID)`. Guild-scoped routes use the sentinel agent segment `GUILD_GLOBAL`; agent-scoped routes resolve to that agent's own slice of the workspace. Both native routes and `/rustic`-prefixed proxy-compat routes exist for the legacy local Rustic UI.

| Method | Path (native) | Path (proxy-compat) | Purpose |
|---|---|---|---|
| GET | `/api/guilds/{id}/files/` | `/rustic/api/guilds/{id}/files/` | list guild-global files |
| POST | `/api/guilds/{id}/files/` | `/rustic/api/guilds/{id}/files/` | upload (multipart field `file`, optional `file_meta` JSON) |
| GET | `/api/guilds/{id}/files/{filename}` | `/rustic/api/guilds/{id}/files/{filename}` | download (`?download=true` forces attachment) |
| DELETE | `/api/guilds/{id}/files/{filename}` | `/rustic/api/guilds/{id}/files/{filename}` | delete file + its `.meta` sidecar |
| GET/POST | `/api/guilds/{id}/agents/{agent_id}/files/` | `/rustic/api/guilds/{id}/agents/{agent_id}/files/` | agent-scoped list/upload |
| GET/DELETE | `/api/guilds/{id}/agents/{agent_id}/files/{filename}` | `/rustic/api/guilds/{id}/agents/{agent_id}/files/{filename}` | agent-scoped download/delete |

Uploading is **create-only**: if the object already exists, the store returns `ErrFileAlreadyExists`, surfaced as `409 Conflict`. Filenames are sanitized (`SanitizeFilename`) to reject `/`, `\`, and `..` — no path traversal, no writing outside the resolved scope.

```bash
curl -X POST http://localhost:PORT/api/guilds/my-guild-01/files/ \
  -F 'file=@report.pdf' \
  -F 'file_meta={"content_type":"application/pdf"}'
```

Each stored file gets a JSON sidecar object (`.{filename}.meta`) holding `content_length`, `content_type`, and `uploaded_at`. `List` hides dotfiles, sidecars, and nested paths; `Delete` removes both the file and its sidecar and errors if the sidecar is missing.

The guild's `DependencyMap['filesystem']` entry (`path_base`, `protocol`, `storage_options`) determines whether files land on local disk, S3, or GCS — the HTTP surface is identical regardless of backend.

## Catalog, registry, and other contract routes

Guild, file, and node routes are part of a larger contract-first surface generated from the OpenAPI document (`api/contract/gen.go`) and dispatched through `api/contract_server.go`. Beyond the routes detailed above, the same surface exposes:

| Prefix | Purpose |
|---|---|
| `/catalog/agents`, `/catalog/agents/{class_name}` | agent catalog registration and lookup |
| `/catalog/blueprints/`, `/catalog/blueprints/{id}` (+ `/icons`, `/reviews`, `/share`, `/organizations/shared`) | blueprint CRUD, launch (`POST /catalog/blueprints/{id}/guilds`), icons, reviews, and sharing |
| `/catalog/categories/`, `/catalog/tags/` | category and tag browsing |
| `/catalog/organizations/{id}/…`, `/catalog/users/{id}/…`, `/catalog/guilds/{id}/…` | blueprint/guild listings scoped by org, user, or guild; the guild lists take the caller ([Who may open or act on a chat](#who-may-open-or-act-on-a-chat)) |
| `/api/registry/agents/`, `/api/registry/message_schema/` | live agent-class registry and message-schema lookup |
| `/api/guilds/{id}/{user_id}/messages` | historical user + broadcast messages (`HandleGetHistoricalMessages`) |
| `/addons/boards/`, `/addons/boards/{board_id}/messages` | message-board add-on |
| `/dependencies`, `/dependencies/provided-type/{type}`, `/catalog/agents/{class_name}/dependencies`, `/catalog/blueprints/{id}/dependencies` | dependency catalog lookups |

!!! note "The `/rustic` re-mount"
    When the UI API is enabled, this **entire** contract surface is registered a second time under a `/rustic` base URL (e.g. `/rustic/api/guilds`, `/rustic/catalog/blueprints/`). Guild file listing/upload and historical-message routes additionally rewrite response URLs into `/rustic`-prefixed, origin-qualified links for the local UI. In local identity/quota mode the public surface also serves stub routes under `/api/users`, `/api/organizations`, `/api/roles`, and `/api/quotas`.

## Model-fit routes

The model-fit service profiles host hardware and probes the local `llama-server` runtime to rank Forge's curated local model catalog for a given machine, so the Rustic launch UI can preselect an `llm` dependency binding.

| Method | Path | Purpose |
|---|---|---|
| GET | `/rustic/modelfit/local-models` | ranked `FitResult` list |
| GET | `/rustic/modelfit/capabilities` | full `SystemProfile` (hardware + runtime detection) |

`GET /rustic/modelfit/local-models` accepts:

- `use_case` — filter by a catalog `use_case_tag` (e.g. `chat`, `coding`)
- `limit` — integer cap on results; a non-integer value returns `400 invalid limit`
- `runnable_only` — truthy values `1`/`true`/`yes`/`y`/`on` restrict to models whose `fit_level != too_tight`

```bash
curl 'http://localhost:PORT/rustic/modelfit/local-models?use_case=coding&runnable_only=true&limit=3'
```

Each `FitResult` includes `dependency_key`, `display_name`, `model_name`, `fit_level` (`perfect`/`good`/`marginal`/`too_tight`), `runnable`, `score`, `utilization_pct`, `available_memory_bytes`, `estimated_tokens_per_second`, `use_case_tags`, and ordered `explanations` strings.

`GET /rustic/modelfit/capabilities` returns the merged `SystemProfile`: total/available RAM, CPU info, GPU devices, `SelectedBackend`, `RuntimeUsableAcceleration`, `Confidence` (`unknown` < `heuristic` < `strong` < `probe`), and machine-readable `ReasonCodes` such as `nvidia_present_but_runtime_cpu_only` or `runtime_binary_missing`.

Model-fit only **informs** — it never mutates an `AgentSpec`. Nothing here writes to the guild store.

## OAuth routes

OAuth routes drive the Authorization Code + PKCE flow the `oauth.Manager` runs on behalf of an organization, and back the `oauth:orgID|providerID` keys that `helper/envvars.BuildAgentEnv` resolves into agent env vars at launch. They mount under the `/rustic` prefix, and only when the UI API is enabled and at least one provider is configured.

| Method | Path | Purpose |
|---|---|---|
| GET | `/rustic/oauth/organizations/:org_id/providers` | list configured providers with connection status |
| POST | `/rustic/oauth/organizations/:org_id/providers/:provider_id/authorize` | body `{clientId, clientSecret, redirectUrl}` → returns `{authUrl}` |
| GET | `/rustic/oauth/organizations/:org_id/providers/:provider_id/callback` | OAuth redirect target; exchanges code+state, returns an HTML page |
| GET | `/rustic/oauth/organizations/:org_id/providers/:provider_id/status` | returns `{isConnected}` |
| DELETE | `/rustic/oauth/organizations/:org_id/providers/:provider_id` | disconnect; returns `{providerId, disconnected}` |

An unknown `provider_id` returns `404`; an invalid `org_id` returns `400`. Authorize returns `422` when `clientId` is missing, or when `clientSecret` is missing for a provider with `use_pkce: false`. A provider using PKCE accepts a public client (a desktop or native app) with no `clientSecret`; Forge then sends `client_id` in the token request body. A provider using dynamic client registration returns `422` if either is sent.

```bash
curl -X POST http://localhost:PORT/rustic/oauth/organizations/acme/providers/github/authorize \
  -H 'Content-Type: application/json' \
  -d '{"clientId":"...","clientSecret":"...","redirectUrl":"http://localhost:PORT/rustic/oauth/organizations/acme/providers/github/callback"}'
```

A few things to know before wiring a provider:

- Providers are declared in `conf/oauth-providers.yaml` (`display_name`, `description`, `auth_url`, `token_url`, `scopes`, `redirect_url`, `use_pkce` defaulting to `true`). `${ENV}` interpolation applies to the URL fields.
- Client ID/secret are supplied per-request by the caller and persisted into the token store only after a successful exchange. The secret is optional for providers using PKCE. A provider whose config sets `client_id` (a public client) needs neither: send `{}`, and `422` comes back if either is sent.
- A provider must be explicitly activated via `oauth.Manager.CheckAndUpdateProvider` (driven by an agent's `OAuthNeed` during registry validation) before `authorize`/`status`/`disconnect` will accept it.
- Token storage is chosen with `FORGE_OAUTH_TOKEN_STORE` (`memory`, the default, or `keychain`); `GetAccessToken` transparently refreshes within 60 seconds of expiry.

!!! warning "org_id validation"
    `org_id` must be non-empty and must not contain `|` or control characters — that delimiter is reserved for the `oauth:orgID|providerID` store key.

## WebSocket routes

WebSockets are Forge's real-time client edge, split into two socket kinds per guild: `usercomms` (conversational traffic) and `syscomms` (system/health/infra-event traffic). Canonical routes speak raw `protocol.Message` JSON; `/rustic`-prefixed routes speak a UI-oriented proxy-compat shape over the same backend topics.

| Kind | Canonical route | Proxy-compat route |
|---|---|---|
| usercomms | `GET /ws/guilds/:id/usercomms/:user_id/:user_name` | `GET /rustic/ws/:ws_id/usercomms` |
| syscomms | `GET /ws/guilds/:id/syscomms/:user_id` | `GET /rustic/ws/:ws_id/syscomms` |

Every socket route is open only to the guild's creator and participants (`404` otherwise). The canonical `usercomms` and `syscomms` routes also refuse (`403`) a `user_id` that isn't the caller: the socket starts that user's own agent, whose traffic is that user's alone.

The proxy-compat routes require a bootstrap session: `GET /rustic/guilds/:guild_id/ws?user=<name>` returns `{"wsId": "..."}`, a short-lived (30-minute) mapping from `ws_id` to `guildID`/`userID`/`user`. The session's user is the caller: the local user in local identity mode, the `X-Forge-Effective-User` on hosted Forge; `user` is only the display name. The `usercomms`/`syscomms` proxy routes then dereference that `ws_id`. Sessions live in the memory of the replica that made them.

```bash
# canonical, direct guild+user addressing
wscat -c ws://localhost:PORT/ws/guilds/my-guild-01/usercomms/u1/alice
wscat -c ws://localhost:PORT/ws/guilds/my-guild-01/syscomms/u1

# proxy-compat, via bootstrap session
curl 'http://localhost:PORT/rustic/guilds/my-guild-01/ws?user=alice'
# -> {"wsId": "..."}
wscat -c ws://localhost:PORT/rustic/ws/<wsId>/usercomms
```

Both routes validate guild existence up front (`store.GetGuild`, `404` on `store.ErrNotFound`) before upgrading the connection. `syscomms` immediately publishes a `HealthCheckRequest` to `guild_status_topic` on connect; `usercomms` publishes a `UserAgentCreationRequest` to `system_topic` to register the user proxy agent.

Outbound subscriptions differ by kind:

- **usercomms** — subscribed only to `user_notifications:<user_id>`.
- **syscomms** — subscribed to four families on one socket: `user_system_notification:<user_id>`, `guild_status_topic`, `guild_activity_topic`, `infra_events_topic`. Clients demux by the `format` field (and sometimes `topic_published_to`).

The guild manager publishes `AgentActivityUpdate`, the map of what each agent is doing, on `guild_activity_topic`; the proxy-compat socket passes it on as format `agentActivity`, its data unchanged. `GET /capabilities` lists `agent_activity_v1`. See [Gateway & WebSockets](../features/gateway-websockets/#agent-activity).

```json
{
  "schema_version": 1,
  "event_id": "abc123",
  "kind": "agent.process.failed",
  "severity": "error",
  "timestamp": "2026-03-25T23:31:55.000Z",
  "guild_id": "test-guild",
  "agent_id": "echo-agent",
  "attempt": 1,
  "message": "agent process failed after retry exhaustion",
  "detail": { "error": "Read-only file system" }
}
```

!!! note "No origin check at this layer"
    The WebSocket upgrader's `CheckOrigin` always returns `true`. Access control must live upstream of the gateway (network boundary, auth proxy, etc.).

```mermaid
sequenceDiagram
    participant UI as Client (browser/CLI)
    participant GW as Gateway (Go)
    participant MB as Messaging Backend
    participant Agent as Guild Agents (Python)

    UI->>GW: GET /ws/guilds/:id/usercomms/:user_id/:user_name
    GW->>MB: Subscribe user_notifications:<user_id>
    GW->>MB: Publish UserAgentCreationRequest -> system_topic
    UI->>GW: client JSON message
    GW->>MB: Publish wrapped protocol.Message -> user:<user_id>
    MB->>Agent: deliver on user:<user_id>
    Agent->>MB: publish reply -> user_notifications:<user_id>
    MB->>GW: deliver reply
    GW->>UI: outbound JSON (canonical or proxy-compat shape)
```

## Health, readiness, and observability routes

| Method | Path | Purpose |
|---|---|---|
| GET | `/metrics` | Prometheus text exposition on the main API server (the client metrics server exposes its own separately) |
| GET | `/healthz` | main API server liveness — `{"status":"ok"}` |
| GET | `/readyz` | main API server readiness — `{"status":"ready"}` |
| GET | `/ping` | main API server liveness alias — `{"status":"ok"}` |
| GET | `/__health` | contract health check — `{"message":"All is well"}` |
| GET | `/openapi.json`, `/openapi.sha256` | served OpenAPI document and its checksum |
| GET | `/rustic/observe/guilds/:guild_id/messages/:msg_id/spans` | Rustic-compatible span query against the local sqlite-otel store |

The observe route accepts `durationInMs` and `rootThreadId` query params and returns Zipkin-like spans. It returns `501 Not Implemented` with the message `observability spans query is only available with desktop sqlite telemetry` unless the server is running with `--otel-mode desktop_sqlite` — external OTLP users query their own backend instead.

```bash
forge server --otel-enabled \
  --otel-mode desktop_sqlite \
  --otel-sqlite-binary /usr/local/bin/sqlite-otel \
  --otel-sqlite-port 4318

curl 'http://localhost:PORT/rustic/observe/guilds/my-guild-01/messages/123456/spans?durationInMs=5000'
```

The client's own metrics server binds separately, defaulting to `:9091` (`--client-metrics-addr`), and samples host CPU/RAM/disk on a ticker for the `forge_node_*` gauges.

## Queue and topic key reference

The HTTP surface is the front door; these are the underlying Redis/NATS keys and topics the routes above ultimately read and write. Useful when tracing a spawn or a message end to end, or when standing up telemetry dashboards.

**Control-plane queues (scheduler/control):**

| Key | Purpose |
|---|---|
| `forge:control:requests` | global control ingest queue — spawn/stop requests land here first; only the leader consumes it |
| `forge:control:processing:<owner>` | Redis list where the leader keeps the requests it took and has not yet acknowledged |
| `forge:control:node:<node_id>` | per-node dispatch queue after the scheduler places an agent |
| `forge:control:response:<request_id>` | response list (Redis transport) / NATS subject `ctrl.response.<request_id>` on the `CTRL_RESPONSES` stream |
| `forge:node:<node_id>` | a node's record — lease and inventory — on Redis (`SET ... PX`, 50s TTL); on NATS, a key in the `forge-nodes` KV bucket |
| `forge:agent:status:<guild_id>:<agent_id>` | distributed `AgentStatusStore` entry (`starting`/`running`, TTL'd) |

The leader lease is not a broker key: it is the single-row `leader` table in the server's database.

**Messaging/gateway topics:**

| Topic | Carries |
|---|---|
| `user:<user_id>` | inbound usercomms messages |
| `user_notifications:<user_id>` | outbound usercomms replies |
| `user_system:<user_id>` | inbound syscomms messages |
| `user_system_notification:<user_id>` | outbound syscomms notifications |
| `system_topic` | `UserAgentCreationRequest` and other system-level control messages |
| `guild_status_topic` | `HealthCheckRequest` / `AgentsHealthReport` |
| `guild_activity_topic` | `AgentActivityUpdate`, the manager's map of what each agent is doing |
| `infra_events_topic` | `InfraEvent` lifecycle stream (guild/agent launch progress, failures) |
| `user_message_broadcast` | broadcast history used by `gateway.RetrieveHistory` |

**Control message envelope**, shared by both queue families:

```json
{ "command": "spawn", "payload": { "...": "SpawnRequest fields" } }
```

## Related pages

- [Guild Concepts](../concepts/guild-model/) — the domain model behind `POST /api/guilds`
- [Scheduler](../concepts/placement-reconciliation/) — placement, reconciliation, and the node lifecycle behind `/nodes/*`
- [Telemetry](../features/telemetry/) — metrics names, OTel export modes, and the sqlite-otel sidecar behind `/metrics` and `/rustic/observe/*`
- [Security & OAuth](../features/secrets-oauth/) — secret providers, the OAuth manager, and keychain-backed token storage
