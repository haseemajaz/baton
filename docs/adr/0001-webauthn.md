# ADR 0001: go-webauthn for passkey login

- Status: accepted
- Date: 2026-12-18
- Context: Baton stage 3 (the server role): login and sessions.

## Context

In the server role Baton runs on a cloud VM behind Cloudflare Access. Access is the first factor. The second factor is a Baton login:

- a passkey (WebAuthn) as the primary method, on the Mac (Touch ID) and the iPhone;
- TOTP and one-time recovery codes as the fallback.

Baton's rule is "standard library first; approved dependencies only". TOTP (RFC 6238), the session cookies and the Cloudflare Access JWT check (RS256 against a JWKS) are small, have test vectors, and are written with the standard library in `internal/auth`.

WebAuthn is different. A correct relying party has to:

- parse CBOR attestation objects and COSE keys;
- verify the authenticator data (RP ID hash; UP, UV, BE and BS flags; signature counter);
- check the client data (type, challenge, origin, cross-origin);
- support ES256 and RS256 (and EdDSA for some authenticators);
- handle attestation formats or deliberately ignore them;
- handle discoverable credentials and user handles.

Each of these has well-known pitfalls: origin matching, challenge reuse, flag checks and counter handling.

## Decision

Use `github.com/go-webauthn/webauthn` (v0.18), the maintained successor of duo-labs/webauthn.

- It is the de facto Go WebAuthn library, is tested against the specification's vectors, and has a security policy.
- We use only the relying-party API: `BeginRegistration`/`CreateCredential` and `BeginDiscoverableLogin`/`ValidatePasskeyLogin`.
- Configuration:
  - RP ID is `server.public_host`; the only origin is `https://<public_host>`;
  - user verification and a resident key are required;
  - no attestation (`none`), so no metadata service and no network calls.
- Ceremony state is kept in memory, keyed by the challenge, single use, 5 minutes. Credentials are stored as JSON in `auth_passkeys` (public keys only).

It is CGO-free and fits the `CGO_ENABLED=0` build. Its transitive dependencies are:

- `fxamacker/cbor`, `golang-jwt/jwt`, `google/go-tpm`, `tinylib/msgp`, `go-viper/mapstructure`, `golang.org/x/crypto` and `go-webauthn/x`;
- all pure Go and compiled only through the packages we import.

## Alternatives considered

1. **Hand-rolled WebAuthn on the standard library.** Possible for the narrow case: ES256 with "none" attestation only. It would still need a CBOR decoder, COSE key parsing and all the checks listed above. A subtle bug would silently weaken the main login factor, and we would own every future spec change (for example backup-state flags and related origins). Rejected: too much security-critical code for the dependency it saves.
2. **TOTP only (no passkeys).** No dependency, but:
   - codes can be phished in real time;
   - it is slower to use on the phone;
   - it does not meet the spec's "passkey primary" decision (the owner, 2026-12-18).

   TOTP remains as the fallback.
3. **Cloudflare Access alone.** It is a single factor, and Access is bypassed by anything that reaches the origin another way (tailnet, localhost). Rejected by the spec; Access stays as layer 1 and is checked on every request.

## Consequences

- One new direct dependency with a small set of pure-Go transitive ones; updates go through the normal `go get` and `make check` route.
- The passkey round trip is tested with an in-test virtual authenticator (ES256, "none" attestation). No real authenticator or browser is needed in CI.
