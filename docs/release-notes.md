# Release Notes

## Unreleased

### Admin audit log changes

`Admin audit` log entries are metadata-only operational log lines, not an immutable or tamper-evident audit trail. This release changes them as follows. Responses, status codes, and configuration are unchanged.

- **The `caller` field is renamed `userID`** on every `Admin audit` entry. `caller` is a reserved key of the logging library, which writes it as `<value>` without escaping, so a user ID containing a newline could forge a second log line in the text format. Update log parsers, dashboards, and alerts that match `caller` or the `<user>` form. `userID`, `clientID`, `path`, and `justification` are now bounded and escape control characters as `\uXXXX`, so a value can no longer end a record or start another one.
- REST, memory-kind, and admin event-stream entries gain a `clientID` field (the authenticated client). On REST entries it follows `userID`. Parsers that match fields by position instead of by key must be updated.
- The gRPC admin inspection services (`AdminConversationsService`, `AdminEntriesService`, `AdminMemoriesService`) now write an `Admin audit` entry per call, including denied calls (`role=none`). Dashboards or alerts that count `Admin audit` lines will see more of them.
- gRPC `SubscribeEvents` with admin scope now writes an `event_stream_open` entry on every accepted subscription (previously only when a justification was supplied) and an `event_stream_close` entry with the final `status` when the stream ends. Rejected subscriptions write no entry.
- REST admin requests rejected with `400` because `--admin-require-justification` is set are now recorded.
- Admin requests whose handler panics are now recorded (status `500` on REST, `Internal` on gRPC). The response and the operation event are unchanged.

See the Admin APIs documentation page (`/docs/concepts/admin-apis/`) for the fields and coverage.

### Breaking processor authentication change

`process clickhouse` and `process turn-traces` no longer accept `--bearer-token` or read `MEMORY_SERVICE_BEARER_TOKEN`. Replace fixed tokens with OAuth2 client credentials or an API key. Set `--client-id`, one of `--oidc-issuer` and `--oidc-token-url`, and either `MEMORY_SERVICE_PROCESS_OIDC_CLIENT_SECRET` or `--oidc-client-secret-file`. One background worker renews tokens before expiry. Requests keep using a valid token during renewal. Expired or rejected tokens wait for the shared renewal with request cancellation and deadlines. Rejected tokens trigger one retry with a new grant. API keys and OIDC settings cannot be combined.

See [Processor authentication](processors.md#authentication) for all settings and an example.

### Clean-break datastore and compatibility reset

This release intentionally drops backward compatibility with pre-release datastore layouts,
encryption formats, deprecated response aliases, and unsafe authentication fallbacks. Reset all
Memory Service datastores and attachment stores before deploying it; rolling upgrades from an
older binary are not supported.

- Production deployments that still use `MEMORY_SERVICE_ENCRYPTION_KIND=plain` must either
  switch to `dek`, `kms`, or `vault`, or set the explicit unsafe opt-in
  `MEMORY_SERVICE_ENCRYPTION_ALLOW_PLAIN=true`.
- Encrypted database fields accept only MSEH v4. Encrypted attachment streams accept only
  MSEH v3. Headerless data is accepted only when `plain` is the primary provider.
- The one-time `migrate encryption-fields` and `migrate attachments` commands and all legacy
  encryption-read flags have been removed.
- OIDC issuers always require at least one configured accepted audience.
- API keys are accepted through `X-API-Key`, not `Authorization: Bearer`.
- Search cursors must use the current opaque typed token format.
- Error responses no longer duplicate `details.availableTypes`,
  `details.existingTransferId`, or `error` into deprecated top-level aliases.
- TCP listeners bind to `127.0.0.1` by default. Container, Kubernetes, and Fly deployments
  that expose the service must set `MEMORY_SERVICE_HOST=0.0.0.0`, and dedicated management
  probes must set `MEMORY_SERVICE_MANAGEMENT_HOST=0.0.0.0`.
- Existing omitted/unsafe attachment dispositions now download as
  `application/octet-stream`; active content such as HTML and SVG cannot be forced inline.
- PostgreSQL, SQLite, and MongoDB now use a fresh schema version 1 baseline.
- Fork lineage is stored in `conversation_ancestry` instead of direct fork fields on conversation rows/documents.
- Existing datastores from any earlier build must be reset before startup.
- Startup rejects older datastore layouts with an explicit reset-required error.
- Entry listing uses bounded ancestry/group queries for history, context, journal, all-channel, pagination, `fromSeq`, `upToEntryId`, and `forks=all` reads.
- Generated Agent/Admin wrappers are now the only HTTP route registration path; the legacy Gin route-mounting and episodic proxy-adapter layers have been removed.
- Episodic authorization policies now compile as Rego v1. Custom policy directories must use Rego v1 syntax.
- Quarkus clients must configure `memory-service.client.url`; the `quarkus.rest-client.memory-service-client.url` alias is no longer recognized.
- Parsed-but-unused configuration options were removed, including the SSE membership-cache TTL and Infinispan vector TLS booleans. Use an `https://` Infinispan URL to enable TLS.

See [Datastore Reset Notes](datastore-reset.md) for reset guidance.
