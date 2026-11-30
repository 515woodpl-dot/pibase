# Passkeys (WebAuthn) MFA factor — author report

**Branch:** `claude/webauthn-mfa-factor`
**Environment:** DigitalOcean droplet, Linux x86_64, Go 1.24.13 (Ubuntu package,
`go 1.23.0` directive kept), PostgreSQL 16 in Docker (`pibase-postgres:16`,
throwaway container). Production image built with the repo Dockerfile
(`golang:1.23-bookworm`).
**Status:** written by the author, not an independent review (the review
playbook expects a separate auditor).

## Built

- `factor_type: "webauthn"` in the existing MFA endpoints. Registration and
  sign-in checks both end in the same `aal2` session upgrade as TOTP, with
  `"method":"webauthn"` in the JWT.
- Relying party = the web app origin from the `Origin` header, allowed only when
  it is the gateway's own origin or listed in `PIBASE_WEBAUTHN_ORIGINS`
  (`https` only in production). User verification required; no attestation.
- Credential encrypted with the master key in `secret_encrypted`; project
  export/import re-encrypts it without code changes.
- Challenges stored in `auth.mfa_challenges.webauthn_session`, single-use
  (`verified_at`, row lock) and five minutes long, so a replay is refused even
  for authenticators that always report a signature counter of 0 (synced
  passkeys).
- Schema version 16 (additive: wider factor-type check, one nullable column).

## Audit fixes (same branch)

- **High, pre-existing for TOTP:** a password-only (`aal1`) session could enrol a
  new factor and verify it while a verified factor already existed, reaching
  `aal2` without the real second factor. Enrolling, and finishing an enrolment,
  now need an `aal2` session once the user has any verified factor
  (`stepUpForNewFactor`, both factor types).
- **Low:** enrolments left unverified for more than a day are deleted on the
  next enrolment, so abandoned attempts do not fill the 10-factor limit.

## Evidence (VERIFIED, run against a throwaway PostgreSQL 16)

```
go test -p 1 -count=1 -run 'TestWebAuthnPasskeyFactor|TestPasskeyFactorSurvivesProjectMove|TestM6TOTPFlowAndAAL' -v ./internal/gateway
go test -p 1 -count=1 -run 'TestBootstrapUpgradeAddsPasskeyFactorsKeepingTOTP' -v ./internal/control
go test -p 1 -count=1 ./internal/control ./internal/gateway ./internal/backup
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" ./cmd/pibase   # static ARM64, +0.72 MB
```

Passkey cases covered with a software authenticator (real CBOR/COSE/ECDSA):
registration, sign-in, replay from another session, signature from another
key, missing user verification (sign-in and registration), wrong origin,
backwards counter, wrong challenge, duplicate authenticator, origin allow-list
(403 / missing Origin 400), TOTP/passkey mix-ups, aal2 needed to remove a
passkey, aal2 needed to add or finish a factor (both types), stale enrolment
clean-up, survival across export/import with a new master key, upgrade of a
version-15 project keeping its TOTP factor (run twice).

Known failures that also fail on `main` without this change (environment):
`TestM5bBroadcastPresenceIsolation` (needs the `@supabase/supabase-js` Node
package in `tests/`) and `TestRestorePreM6cBackupReappliesManagedOwnership`
(`rls=false`).

## Not done / UNVERIFIED

- Not tried on a real phone or in Safari (UNVERIFIED); browser behaviour was
  checked only with Chromium's virtual authenticator in the 515 app work.
- No passkey-only (passwordless) sign-in, no recovery codes.
- No independent review under `reviews/`.
