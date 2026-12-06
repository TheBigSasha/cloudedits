# Authentication and access providers

`cloudedits` decides who may use a library in two layers, both owned by one
`auth.Gate`:

1. **Peer identity** (`auth.PeerIdentity`): who is on the other end of the
   connection. A verified Tailscale peer belonging to the owner (`WhoIs`), a
   direct local-machine connection (loopback, never DNS-rebound or proxied), or
   the operator's static bearer token (`CLOUDEDITS_TOKEN`). `--require-token`
   turns the first two off.
2. **Access provider** (`auth.Provider`): what that identity must additionally
   prove before it can open the library.

| Provider | Peer identity alone opens the API | `POST /auth/session` asks for | Default |
|---|---|---|---|
| `none` | yes | nothing | yes |
| `pin` | no | `{"pin": "<4-6 digits>"}` | |
| `oidc` | — | reserved, not compiled in (see below) | |

The static bearer token is a full credential: it satisfies every provider.

## One enforcement point

Every HTTP route is declared in the `RouteSpec` table with an `AuthPolicy`, and
`wrapRoute` is the only code that acts on it:

- `AuthAuthenticated` routes call `Gate.Authenticate` (live session token,
  static token, or, when the provider allows it, ambient peer identity), then
  the `Authorizer` checks the route's `Permission`.
- `AuthSessionExchange` is `POST /auth/session` and nothing else.
  `wrapRoute` runs `Gate.Exchange`; the handler only serializes the session.
- `AuthPublic` routes (`/`, `/open`, `/h/{id}`, `/capabilities`) are pinned in
  `route_audit_test.go`.

Handlers never authenticate. `TestEveryMuxRouteIsGovernedByRouteSpec`
enumerates the live router under every compiled-in provider and fails if a
route is registered outside the table, if a public route is added without being
pinned, or if a non-`none` provider lets ambient identity reach an
authenticated route.

## Provider interface

```go
type Provider interface {
	Mode() Mode                                         // "none", "pin", ...
	AmbientAccess() bool                                // peer identity alone may call the API
	Unlock(r *http.Request, who *Principal) (*Principal, error) // POST /auth/session; error may be *Challenge
	Describe(d *Descriptor)                             // provider part of GET /capabilities "auth"
}
```

- Providers register no routes. A multi-step flow (an OIDC authorization code
  exchange, a WebAuthn challenge then assertion) is a sequence of
  `POST /auth/session` calls: `Unlock` answers each incomplete step with a
  `*Challenge` (`{"error": code, "message", "authMethod", "retryAfterSec"}`).
- `Unlock` is only called for a caller with a verified peer identity or a live
  session. A provider is therefore a second factor on top of the tailnet,
  never a replacement for it.
- `Gate.SetProvider` swaps the provider at runtime and revokes every session.
  `serve` calls it from the config reload loop, so a PIN set, changed or
  cleared with `cloudedits pin` or the setup wizard applies within seconds.
  A config naming an unusable provider keeps the current one.
- `auth.NewProvider` is the registry. It fails closed: an unknown mode, a
  reserved mode, or missing settings is a startup error, never a fallback to
  `none`.

## Configuration

`config.json`:

```json
{
  "authProvider": "pin",
  "pinHash": "pinv1$<salt hex>$<PBKDF2-HMAC-SHA256 hex>"
}
```

`authProvider` may be omitted: it is `pin` when `pinHash` is set, otherwise
`none`. Use `cloudedits pin set` (reads the PIN from stdin, without echo on a
terminal), `cloudedits pin clear`, or the setup wizard; never write the hash by
hand.

## Capabilities

`GET /capabilities` carries `auth`:

```json
{
  "mode": "pin",
  "bearerRequired": true,
  "session": "/auth/session",
  "pin": { "minDigits": 4, "maxDigits": 6 },
  "methods": ["pin"],
  "pinRequired": true
}
```

- `bearerRequired` is true whenever a request without a bearer is refused
  (any provider other than `none`, or `--require-token`). Clients must then
  fetch every protected URL, thumbnails included, with the session bearer.
- `methods` and `pinRequired` are the pre-provider shape, kept for older
  clients.
- A client must treat an unknown `mode` as unsupported and stop; it must never
  fall back to the `none` flow.

## Reserved: `oidc`

The slot for OpenID Connect sign-in (Keycloak, WorkOS AuthKit, generic SSO,
identity providers that offer passkeys) is defined but not implemented.
Selecting it validates this shape and then refuses to start:

```json
{
  "authProvider": "oidc",
  "oidc": {
    "issuer": "https://id.example.com/realms/home",
    "clientId": "hdrtoys-editor",
    "scopes": ["email"],
    "allowedSubjects": ["me@example.com"]
  }
}
```

An implementation is expected to:

- advertise `{"mode": "oidc", "bearerRequired": true, "oidc": {"issuer", "clientId", "scopes"}}`;
- have the editor run the authorization code flow with PKCE against `issuer`
  and send `{"code", "codeVerifier", "redirectUri"}` to `POST /auth/session`;
- verify the ID token (issuer, audience, signature from the issuer's JWKS,
  expiry, nonce) and map its subject or verified email to a principal only when
  it is in `allowedSubjects`.

Passkeys arrive through the identity provider. A server-side WebAuthn provider
would use the same two-step `POST /auth/session` exchange. SAML-only identity
providers need an OIDC bridge such as Keycloak or WorkOS, because a provider
cannot register an assertion consumer route.

## PIN limits

- Each attempt is counted before the PIN is checked, in one critical section,
  so concurrent guesses cannot outrun the limiter. Only a correct PIN refunds
  the attempt and clears the client's history.
- Per client address: 5 wrong PINs within a minute lock that address out for
  1 minute. Each further lockout doubles, up to 1 hour.
- Per client address, as well: 30 wrong PINs per 15 minutes. That is at most
  2,880 guesses a day from one address, so a 4-digit PIN lasts about 1.7 days
  on average against a determined attacker who is already on the owner's
  tailnet. A 6-digit PIN lasts about half a year. Addresses do not share a
  budget: one peer's failures never lock another out.
- "Client address" is the TCP peer the server accepted: the tailnet peer's own
  IP under `--tsnet`, the socket peer under `--listen`. It is never read from
  `X-Forwarded-For` or any other header. A request carrying forwarding headers
  is not a trusted caller and cannot reach the PIN prompt. Behind a local
  reverse proxy every caller shares the proxy's address, so they share one
  budget (fails closed).
- The PIN is read only from the JSON body. It is never accepted in a URL or a
  header, never logged, and stored only as a salted PBKDF2-HMAC-SHA256 digest
  (100,000 rounds). A 4-6 digit PIN can be recovered from its digest offline in
  seconds, so `config.json` (mode 0600) is what protects it at rest.

## Not in this change

These fit the provider interface above without new routes or handler
branches, and are left for follow-up changes:

- Roles: a principal carries a role (viewer, editor, admin) that the
  authorizer maps to permissions, and `GET /capabilities` returns the
  caller's permissions instead of the owner set.
- A structured error envelope for `POST /auth/session` failures
  (`{"error": {"code", "message"}}`), keeping the flat `error` string for
  older clients during the migration.
- Short-lived, blob-scoped URL tokens for `GET /assets/{id}/blob` and
  `/file`, so browsers can load protected thumbnails with plain `<img>`
  requests and their HTTP cache.
- `DELETE /auth/session` to end a session early.

## Security review (December 2026)

Findings from a review of every route, CORS, path handling, the PIN gate,
sessions and request limits:

| # | Severity | Finding | Status |
|---|---|---|---|
| 1 | High | PIN rate limiter checked and recorded failures in separate critical sections: a burst of concurrent wrong PINs was never limited, and each guess cost 100,000 PBKDF2 rounds | Fixed: attempts are reserved before verification (`TestPINBurstIsCounted`) |
| 2 | High | A PIN set or cleared in the wizard or with `cloudedits pin` never reached a running `serve` (only an installed service was restarted), so the library stayed open | Fixed: config reload swaps the provider and revokes sessions (`TestGateReloaderAppliesPINChanges`, `TestProviderSwapRevokesSessions`) |
| 3 | Medium | `--allow-origin '*'` disabled origin enforcement while tailnet or loopback identity alone authenticated, so any web page the owner visited could use the library | Fixed: `*` needs `--require-token`; refused at startup and ignored at request time otherwise (`TestWildcardOriginNeedsBearerOnlyAccess`) |
| 4 | Medium | No escalation or global budget for PIN guesses: 5 per minute per address forever | Fixed: doubling lockouts and a global budget (`TestPINLimiterEscalatesAndBoundsGlobally`) |
| 5 | Low | `cloudedits pin set <pin>` and `setup --pin` put the PIN in the process list and shell history | Fixed: `pin set` reads stdin; the setup flags are removed |
| 6 | Low | Originals and thumbnails were opened by absolute path after indexing, so a photo replaced by a symbolic link was followed outside the library folder | Fixed: sources open through `os.Root` as regular files (`TestSwappedSourceSymlinkIsNotFollowed`); thumbnails keep a small check-then-open window |
| 7 | Low | Some 500 responses include `err.Error()`, which can contain absolute filesystem paths, to authenticated callers | Open |
| 8 | Info | Under `none`, a page on another site can embed `<img src>` pointing at a library thumbnail URL (no `Origin` header), and the owner's tailnet identity authenticates it. The page cannot read the pixels but can learn whether an asset ID exists and its dimensions | Accepted for `none`; any other provider closes it (`bearerRequired`) |
| 9 | Info | Auth logic was split across handlers: `/auth/session` authenticated inside its handler, `/capabilities` type-asserted the authenticator, and two copies of the identity resolution existed | Fixed: one `Gate`, one middleware |

Reviewed with no change needed:

- **Authorization.** Every non-public route declares a permission, enforced by
  `DefaultAuthorizer`. Dev routes compile only under `dev_apis` and are
  loopback-only.
- **CORS.** The origin allowlist is exact. A foreign `Origin` gets `403` before
  routing, including preflights. `Access-Control-Allow-Credentials` is never
  sent, and `Vary: Origin` is set.
- **Sessions.**
  - Tokens are 192-bit random values, sent only in the `Authorization`
    header and held only in memory.
  - They live for 30 minutes, at most 4,096 can be live at once, and all of
    them are revoked when the provider changes.
  - Renewal: a successful unlock also returns `refreshToken` (192+ bit,
    `rtk_` prefix, 90-day sliding lifetime). `POST /auth/session` with
    `{"refreshToken": "..."}` returns a new session and a new refresh token
    with no PIN and no peer identity; the old refresh token is consumed. Setting,
    changing or clearing the PIN revokes refresh tokens with the sessions.
    Both live in server memory, so a server restart asks for the PIN again.
  - Query-string credentials are rejected.
- **Paths.** Traversal (`..`, `%5c`, NUL) is refused before routing. Sidecars
  are written through `os.Root`.
- **Tailscale identity.** Only the owner's user ID counts. Tagged nodes and
  other users are refused.
- **Request bodies.** Every write route is bounded with `MaxBytesReader`, and
  `ReadHeaderTimeout` is set.
