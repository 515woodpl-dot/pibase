# pibase

pibase is a hosted backend for websites and apps: sign up, create a project,
put its API address and key in your app, and run SQL in the dashboard to shape
how your app's data and sign-in work. It runs on a Raspberry Pi 4 or a small
server as one PostgreSQL 16 cluster and one Go gateway. M1 provides a PostgREST-compatible data subset,
database-enforced RLS, RPC, migrations, and owner SQL tooling. Auth user
management, storage, operations, project branching, realtime, and optional TOTP
multi-factor authentication are included.

## Requirements

- Docker with Compose
- A USB3 SSD for persistent Pi deployments; do not use an SD card for PostgreSQL
- No `sudo` is used by these project scripts

## Start

```sh
./scripts/init-env.sh
docker compose up --build -d
curl --fail http://localhost:18080/healthz
```

`scripts/init-env.sh` creates local development secrets in the ignored `.env` file. Do not commit it.

Compose runs `storage-init` before the gateway and dashboard. It aligns the
storage and backup volume ownership with `PIBASE_UID` and `PIBASE_GID`, including
volumes created by an earlier run with a different UID. This may take longer
when an existing volume contains many files. It leaves a `.pibase-volume` file
in each, because Docker resets the owner of an empty volume whenever a
container mounts it. The gateway and dashboard refuse to start, with a message
naming the folder, when they cannot write there.

Create a project (the keys are printed once; store them securely):

```sh
./scripts/create-project.sh "My project"
```

On a DigitalOcean droplet or any Ubuntu server, `scripts/setup-droplet.sh` does
all of this plus HTTPS, swap, firewall and daily backups; see
[docs/VPS.md](docs/VPS.md). With `--dashboard app.yourname.com` the dashboard is
public: people sign up (with spam protection and email confirmation) and can
install it on their phone as an app. See "Public dashboard" in that guide.
On a Raspberry Pi, `scripts/pi-public.sh` does the same through a Cloudflare
Tunnel (your own domain, no router ports) and `scripts/pi-backups.sh` schedules
daily backups; see [docs/PI-OPERATIONS.md](docs/PI-OPERATIONS.md).
To charge for it, [docs/BILLING.md](docs/BILLING.md) sets up monthly plans with
Stripe: a 14-day trial, Stripe Checkout and customer portal, and projects that
pause (data kept) when billing lapses past a 7-day grace period.

The command creates an isolated database and four project-specific roles. It revokes public database access, creates protected `auth` and `storage` schemas, encrypts the JWT signing secret with AES-256-GCM, stores only SHA-256 API-key hashes, and returns distinct anon and service JWTs. The service key must never be shipped to browsers.

Customer-authored `SECURITY DEFINER` functions can bypass intended policies if written incorrectly; their safety is the customer's responsibility.

## Data API (M1)

Use the returned project URL and anon key with the standard open-source
JavaScript client, `@supabase/supabase-js` (MIT licence), or call the API
directly:

```sh
curl 'http://localhost:18080/rest/v1/todos?select=id,title&done=eq.false&order=id.desc&limit=20' \
  -H "apikey: $ANON_KEY" \
  -H 'Prefer: count=exact'
```

M1 supports:

- select lists, `eq`, `neq`, `gt`, `gte`, `lt`, `lte`, `like`, `ilike`, `in`,
  and `is` filters;
- ordering, limit/offset, a 1,000-row cap, and exact counts;
- insert, update, delete, representation returns, and conflict-target upsert;
- named-argument functions at `/rest/v1/rpc/<name>`;
- one-level, single-column foreign-key embedding in both directions;
- anon, authenticated JWT, and service-role request contexts with RLS enforced
  by PostgreSQL.

Every request has a 1 MiB body cap, five-second statement timeout, bounded
database concurrency, a per-project 100 requests/second window, daily request
counting, and a configurable database-size quota. Unsupported PostgREST syntax
returns a clear JSON 400 response.

## Auth, TOTP MFA and passkeys

Email/password authentication supports signup, confirmation, login, rotating
refresh tokens, logout, password recovery, user updates, and service-key user
administration. M6a adds the TOTP factor flow used by
the JavaScript client: enroll, list, challenge, verify, and unenroll.

Each project's **Authentication** page in the dashboard sets how app users sign
up. **Confirm email** (on by default) makes a new user click a confirmation link
before signing in; turn it off and sign-up signs the user in at once. Turn it
off when the server has no email service (`PIBASE_SMTP_*`), or new users can
never sign in. **Site URL** and **Allowed redirect URLs** are the app pages that
links in confirmation and password-reset emails send people back to, already
signed in (the session arrives in the URL fragment, which the JavaScript client
reads). The app picks one with `emailRedirectTo` / `redirectTo`; an address not
on the list falls back to the site URL. Email links name the project, so they
work when opened in a browser. With no site URL, the links answer with JSON as
before.

TOTP secrets are random 160-bit values encrypted at rest with the instance
master key. Challenges expire after five minutes, codes are rate-limited and
single-use per 30-second counter, and successful verification rotates the
session to a JWT carrying `aal2` plus a TOTP authentication-method claim.
Removing the last verified factor makes the next refresh return `aal1`.
Phone factors and recovery codes are not supported.

### Passkeys (WebAuthn) as a second factor

A passkey (fingerprint, face or device PIN) is a second factor next to TOTP,
using the same endpoints and the same `aal1` to `aal2` session upgrade, with
`"method":"webauthn"` in the JWT:

1. `POST /auth/v1/factors` `{"factor_type":"webauthn","friendly_name":"..."}`
   returns `id`, `challenge_id` and `webauthn.credential_creation_options`
   (pass them to `navigator.credentials.create`, for example through
   `@simplewebauthn/browser` `startRegistration`).
2. `POST /auth/v1/factors/{id}/verify` `{"challenge_id","credential"}` finishes
   registration and returns an `aal2` session.
3. To step up later: `POST /auth/v1/factors/{id}/challenge` returns
   `webauthn.credential_request_options`; answer with
   `POST /auth/v1/factors/{id}/verify` `{"challenge_id","credential"}`.

The relying party is the web app, not the gateway. The browser's `Origin` header
must be the gateway's own origin or be listed in `PIBASE_WEBAUTHN_ORIGINS`
(comma-separated exact origins, `https` only in production); other origins get
403, and a request without an `Origin` gets 400. User verification is always
required. Attestation is not requested. The credential is encrypted at rest with
the instance master key (like TOTP secrets) and is re-encrypted when a project is
exported and imported on another server. A signature counter that goes backwards
is refused as a possible cloned authenticator, challenges expire after five
minutes and are single-use, and the existing authentication rate limit applies.
Removing a verified passkey needs an `aal2` session. Once a user has any
verified factor, adding another factor (or finishing one started earlier) needs
an `aal2` session too, for TOTP and passkeys alike, so a password alone cannot
register a new factor; enrolments left unfinished for a day are removed.
Existing projects are
upgraded to schema version 16 on the next `bootstrap`; the upgrade only widens
the factor type and adds one nullable column, and can be repeated safely.
Passkey sign-in without a password is not implemented.

## Migrations and owner SQL

Migration and arbitrary SQL commands execute through the constrained
`authenticator` database URL, then assume only the selected project's admin
role inside that project's database. A superuser database URL is deliberately
rejected so submitted SQL cannot recover superuser privileges. SQL is read from
standard input so it does not appear in process arguments.

```sh
docker compose run --rm -T \
  gateway migration-apply PROJECT_ID 0001_create_todos < migration.sql

printf 'select current_user, now()' | docker compose run --rm -T \
  gateway sql PROJECT_ID
```

Migration names are idempotent and checksum-protected. Owner SQL works like
a hosted SQL editor: a script may hold many statements and runs as one
transaction (if one fails, nothing changes); `GRANT`/`REVOKE` on tables,
sequences and functions, `ALTER DEFAULT PRIVILEGES` and `DO $$ ... $$` blocks
are allowed; and `anon`, `authenticated` and `service_role` in a `GRANT` or
`REVOKE` also apply to the project's own API roles, so `revoke delete on t
from anon` takes effect. A token-based guard still refuses role changes, role
membership grants, transaction control (`COMMIT`, `BEGIN`, ...) and dynamic
`EXECUTE` in DO or routine bodies. SQL-standard `BEGIN ATOMIC` routine bodies
must be applied as migrations because their `END` can also end the SQL tab's
transaction. The guard is not a security boundary—the
constrained authenticator connection and PostgreSQL roles are. Owner SQL has a
30-second statement timeout and is not exposed through the public HTTP API.

## Verify

```sh
./scripts/test.sh
./scripts/measure-m0.sh
./scripts/test-supabase-js.sh
```

The main test script runs static checks, unit tests, real-PostgreSQL security and
data tests, builds the production image, and cross-compiles for Linux ARM64.
The client acceptance script creates a temporary isolated project, exercises
M1 through the real JavaScript client (`@supabase/supabase-js`), and deletes that project.
The M0 measurement harness remains available for reproducing Pi memory data.

## Using it from websites

`docs/COMPATIBILITY.md` covers connecting a website to pibase: what is
supported, SQL helpers, role names, the storage upload hook, sign-out, concurrent
editors, the browser sign-in client and limits. `docs/SERVER-SIDE-CODE.md` shows
how to run server-side work (email, webhooks, scheduled jobs) in the site's own
Next.js routes and call it through `/functions/v1`. The
[Inventory compatibility checklist](docs/INVENTORY-COMPATIBILITY.md) maps the
12 migration gaps to their new pibase features.

## Operations (M4)

`/healthz` is the readiness check, `/metrics` exposes compact Prometheus text
metrics, and the admin listener (port 18081) serves a static, no-Node web UI. `/` is a landing page
with log in, sign up and forgot password; signing up asks for an organization name and the password
twice. The main login (`omnia@local.com` by default) is made with `./scripts/create-account.sh`, which
asks for its password; `--reset <email>` gives an account a new one. Forgot password emails a
one-hour, single-use link when `PIBASE_SMTP_*` and `PIBASE_DASHBOARD_URL` are set, and the operator
view can set any account's password. After logging in, `/app` shows only that account's projects as cards, with an icon menu that expands on tap.
Projects, tables, users, backups, migrations and settings are cards; adding and changing things
happens in pop-up windows, and deleting asks you to type the name first. The dashboard also has
a per-project overview (database size, requests, success rate, warnings and errors by service, and daily
requests), API keys with a ready `.env` block (`PIBASE_URL`, `NEXT_PUBLIC_*`, `VITE_*`) and connection code, tables, users
(add, set a password, app role in `app_metadata.role`, user metadata, ban, confirm, delete; email or
username), the SQL editor with templates, migrations, backups and settings.
Changing app metadata ends the user's existing sessions, and dashboard user
changes are limited to 20 per minute per account or operator credential.
Every page explains what it does. `/app#operator` is the operator view of all projects and needs
`PIBASE_OPERATOR_TOKEN`; owner SQL executes through
the M1 authenticator boundary, with a 30-second timeout and 1,000-row cap.

A project owner can move a project to another PIBASE server: **Settings, Move to another server**
downloads one passphrase-encrypted file (data, users, files, settings and keys), and **Projects,
Import a project** on the other server loads it under the same keys, so apps only change the URL.
`scripts/export-project.sh` and `scripts/import-project.sh` do the same from the command line; see
[docs/PI-OPERATIONS.md](docs/PI-OPERATIONS.md).

The binary also provides encrypted per-project `backup` and guarded `restore`
commands plus `project-branch`. Branches receive fresh roles and keys and copy
only the source `public` schema/data—not users, sessions, or private files.
Branches preserve operator-enabled PostGIS and pgvector. A legacy project with
any other installed extension is rejected with a clear error instead of
silently producing an incomplete branch.
See [docs/PI-OPERATIONS.md](docs/PI-OPERATIONS.md) for Pi setup, backup-key
handling, restore drills, monitoring, and branching semantics.

## Realtime and delivery (M5a)

`/realtime/v1/websocket` supports the `postgres_changes` channel used by
the JavaScript client for unfiltered, explicit `INSERT` and `UPDATE` changes on `public`
tables. Wildcard and `DELETE` subscriptions are rejected clearly.
An owner enables a table explicitly through the SQL tool:

```sql
SELECT realtime.enable_table('public.todos'::regclass);
```

The gateway receives only a table, operation, and row id from PostgreSQL, then
fetches the current row in every subscriber's RLS-scoped transaction before it
sends anything. `DELETE` changes are explicitly unsupported: after commit the
row cannot be rechecked without retaining an unsafe stale copy. The connection
cap is 32 per project by default (set `PIBASE_REALTIME_MAX_CONNECTIONS` to an
integer from 1 through 512); idle clients time out after five minutes.

Each project has `cron.jobs` and `cron.webhook_outbox`. M5a accepts
`* * * * *` and `*/N * * * *` schedules (N is 1–1440) for either SQL or an
HTTP webhook. Webhooks are retried with bounded exponential backoff and cannot
target loopback, private, link-local, multicast, or unspecified addresses;
redirects are refused. An owner can enqueue durable event-driven webhooks with
an `AFTER` row trigger, for example

```sql
CREATE TRIGGER todo_webhook AFTER INSERT OR UPDATE OR DELETE ON public.todos
FOR EACH ROW EXECUTE FUNCTION cron.enqueue_webhook('https://hooks.example/todos', 'POST');
```

The trigger stores the event and row JSON in the outbox as part of the same
database transaction; the gateway performs the network delivery later. The
outbox permits at most 256 pending items per project (about 256 MiB at the
1 MiB body maximum), applying backpressure to scheduled, trigger, and direct
owner inserts alike. The
operator can enable pgvector only with:

```sh
docker compose run --rm ops pgvector-enable PROJECT_ID
```

The host PostgreSQL image must have the `vector` extension installed first.
Extension create/alter/drop commands are also blocked by a PostgreSQL event
trigger for all non-superuser sessions; SQL text validation supplies only the
friendlier early error.

M5b also supports ephemeral `broadcast` and `presence` events on public
Realtime channels. Routing is isolated by project and topic; `self`/`ack`,
presence state, track/untrack, and disconnect cleanup are supported. These
messages live only in one gateway process and disappear on restart. Private
channels, replay, cross-node fanout, HTTP broadcast, and arbitrary binary
payloads are not supported. Presence keys and payloads are client-supplied
metadata, not authenticated identity. Any browser origin may connect because
the socket uses the public project key plus JWT/RLS boundaries; applications
must apply their own trust rules to public broadcast and presence content.

## Stop

```sh
docker compose down
```

To also delete local PostgreSQL data, run the explicit destructive command:

```sh
docker compose down --volumes
```
