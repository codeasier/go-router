# Static Codex OAuth lanes

`codex` (`cx`) and `codex-backup` (`cx-new`) each bind one operator-authorized
Codex OAuth account. Transport and OAuth settings are from 9router commit
`dc5081566f5a68d9937690c179f09f211673030a`.

## Provisioning

Use a dedicated directory (mode `0700`, owned by the service user) on Linux
or macOS with a canonical absolute path without symlink components. The local
filesystem must honor `flock`, atomic rename, hard links, and file and directory
`fsync`.

Call `Login(ctx, directory, lane, showURL)` in the operator's local session.
`showURL` receives the authorization URL once and should display it or open it
in the browser and return promptly. The browser must run on the same machine;
the callback uses `http://localhost:1455/auth/callback` on IPv4 loopback.
Both lanes use the same public OAuth client and PKCE parameters. Login takes
account metadata from the token endpoint's ID token and writes exactly one
new lane file. It returns `ErrLaneExists` for an existing destination and
never overwrites it. Reopen the store to discover a newly provisioned lane.

You can also provision a regular file (mode `0600`, same owner) named
`codex.json` or `codex-backup.json` manually. Each is a flat JSON object:

```json
{
  "account_id": "operator-supplied-chatgpt-account-id",
  "refresh_token": "operator-supplied-codex-oauth-refresh-token",
  "access_token": "operator-supplied-codex-oauth-access-token",
  "expires_at": "2030-01-01T00:00:00Z",
  "last_refresh": "2029-12-31T23:00:00Z"
}
```

Use the actual authorized ChatGPT account/workspace ID and issuer expiry.
`account_id` and `refresh_token` are required. Omit both `access_token` and
`expires_at` for refresh on first use. `last_refresh` is optional; both
timestamps use RFC 3339. Use distinct OAuth grants for the two lanes; the same
ChatGPT account is allowed. These files are private plaintext credentials; use
grants dedicated to this directory. `Open` validates the configured files, and
a missing file leaves that lane unavailable.

The existing credential manager requests refresh within ten minutes of expiry
or at eight days since a known refresh. Both lanes follow the pinned effective
`refreshCodexToken` path: a JSON grant without `scope`. Browser login uses the
form-encoded authorization-code grant. The token
endpoint must return a bearer access token and `expires_in`. A returned refresh
token replaces the old one; omission retains the old token. The package
atomically persists the result and its runtime fields, `revision` and
`refresh_pending`. Omit those fields when provisioning manually.

An upstream 401 invalidates only the rejected access-token revision, so a
subsequent request can refresh it. The rejected inference is not repeated.

To replace or recover a lane, stop all users of the directory, remove the old
lane file and authorize a new grant. Clearing a pending marker or restoring an
old snapshot can replay a refresh token the issuer has already spent. An
interrupted login publication may leave a private `.codex-oauth-*` staging
file. With the service stopped, remove stale staging names (not the lane file)
before reopening; check for the lane file before retrying login.

## Integration

Select a lane from trusted router configuration and use the same durable
attempt journal for all bridges:

```go
store, err := codexauth.Open(directory)
// Check err.
lane, err := store.Lane(codexauth.Primary) // or codexauth.Backup
// Check err.
bridge, err := codexflight.New(lane.Key(), model, lane.Manager(), journal, lane.Send, timeout)
```

`Lane.Send` implements `codexflight.Send`. It sends the prepared native
Responses request to the fixed HTTPS endpoint, with the selected account,
scoped session and Lite flag. A successful send hands off an SSE body, or an
identity-encoded HTTP 200 JSON body from `/responses/compact` when the trusted
`codexwire.Request.Compact` flag is set. The bridge owns bounded body parsing,
and the caller's context governs the body lifetime. The sender does not use
redirects, retries, another account, or speculative SSE reads. Use the bridge
with stable local attempt IDs for duplicate suppression across calls and
restarts.

Non-200 statuses return `*UpstreamError`, with fixed status/code and an optional
`RetryAt`. A 429 uses the future `usage_limit_reached.resets_at` first, then
`resets_in_seconds`, then a valid `Retry-After`, capped at 30 minutes. The hint
is for scheduling future requests. The bridge preserves the safe classification
without treating it as authorization to dispatch the operation again.
