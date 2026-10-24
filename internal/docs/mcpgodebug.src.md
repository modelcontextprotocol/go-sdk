# Backwards compatibility and MCPGODEBUG

 According to our compatibility promise, we can't break backward compatibility
 of the SDK API. However, sometimes we need to change the behavior of the SDK
 in a backward-incompatible way in order to fix bugs or security issues.
 In those cases we introduce temporary compatibility parameters, that can be
 used to opt-out of the new behavior. They are usually maintained for two
 minor release cycles and then removed.

 The compatibility parameters are provided via the `MCPGODEBUG` environment
 variable. The value of the variable is a comma-separated list of parameter
 value assignments, e.g.:

 ```
 MCPGODEBUG=parameter1=value1,parameter2=value2
 ```

## `MCPGODEBUG` history

### 1.10.0

Options listed below were added and will be removed in the 1.12.0 version of the SDK.

- `plaintextversionrejection` added. If set to `1`, a stateless
  `StreamableHTTPHandler` whose server supports `2026-07-28` or later responds
  with a plain-text `http.Error` 400 body when a request's
  `MCP-Protocol-Version` header names an unsupported version below
  `2026-07-28`, restoring the previous behavior. The default behavior was
  changed so that the server responds with a JSON-RPC error of code
  `CodeUnsupportedProtocolVersion` (`-32022`) carrying an
  `UnsupportedProtocolVersionData` payload that lists the supported versions
  and the requested one.

### 1.9.0

Options listed below were added and will be removed in the 1.11.0 version of the SDK.

- `structuredcontentfloat64` added. If set to `1`, numbers in
  `CallToolResult.StructuredContent` are decoded as `float64`, restoring the
  previous behavior. The default behavior decodes numbers as `json.Number` so
  that large integers and other exact JSON values do not silently lose
  precision.

- `disablepromptargsvalidation` added. If set to `1`, `Server.getPrompt` will
  call the prompt handler even when a required argument of the prompt is
  missing from the request, restoring the previous behavior. The default
  behavior was changed to reject such requests with `-32602` (Invalid Params),
  as the specification asks.

- `allowmissingclientparams` added. If set to `1`, a `Client` accepts
  `elicitation/create`, `notifications/elicitation/complete` and
  `notifications/resources/updated` messages whose `params` member is missing
  or `null`, restoring the previous behavior (the handler then observes nil
  params, which crashed the built-in elicitation handlers). The default
  behavior was changed to reject such messages as invalid requests, as the
  specification lists `params` as required for all three.

- `demotesessionlifecyclelog` added. If set to `1`, the five routine session
  bookkeeping records ("server connecting", "server session connected",
  "server session disconnected", "session initialized", "client log level
  set") are emitted at debug level instead of info. On a stateless streamable
  HTTP server a session is minted per request, so these records fire on every
  request and bury the server's own logs. See issue #1204. Unlike the other
  options on this page this one is opt-in: the default keeps emitting the
  records at info, because demoting them changes log output existing users may
  rely on.
- `nopreinitinvalidrequest` added. If set to `1`, a legacy server session that
  has not been initialized refuses a request other than `initialize` or `ping`
  with JSON-RPC error code `0`, restoring the previous behavior. The default
  behavior was changed to refuse it with `-32600` (Invalid Request): `0`
  tells a client nothing and is indistinguishable from an unset code. See
  issue #1367.

- `nointernalerrorcode` added. If set to `1`, an error returned by a request
  handler that carries no JSON-RPC error code is sent with code `0`, restoring
  the previous behavior. The default behavior was changed to send it with
  `-32603` (Internal error): `0` tells the peer nothing and is
  indistinguishable from an unset code. The error's message is unchanged.
  See issue #1394.

- `fatalnewprotocolerrors` added. If set to `1`, a streamable HTTP client
  permanently fails its connection when an independent `2026-07-28` request
  fails, restoring the previous behavior. By default, the failure is returned
  only to the affected call.

- `followallredirects` added. If set to `1`, the requests of
  `StreamableClientTransport` and `SSEClientTransport`, and the OAuth token and
  dynamic client registration requests, follow redirects as before: to any
  origin, and changing the method as `net/http` does. The default behavior was
  changed so that, unless the `http.Client` in use sets `CheckRedirect`, a
  redirect is followed only if it stays within the origin of the request (an
  upgrade from `http` to `https` on the same host with default ports is
  allowed) and keeps the method.

- `immediateresponseretire` added. If set to `1`, the response to a call is
  retired as soon as it is read, restoring the previous behavior. The default
  behavior was changed to deliver the response after the notifications that
  precede it on the wire have been handled, so that a notification is observed
  before the call it precedes returns. The previous timing is incompatible
  with a notification handler that waits on the return of the call it notifies
  about, such as a progress handler sending on an unbuffered channel drained
  after `Call` returns.

Options below were removed, according to plan:

- `customresnotfounderrcode`. `ResourceNotFoundError` now always uses
  `-32602` (Invalid Params).

- `hintomitempty`. `ToolAnnotations` now always serializes `ReadOnlyHint` and
  `IdempotentHint`.

- `allowsessionsinstateless`. Stateless streamable HTTP servers now always
  ignore session IDs and reject `DELETE` with 405.

- `nomethodnotfoundcodeinerror`. A "method not found" error response now
  always carries code `-32601`.

- `noprotocolerrorbody`. The streamable HTTP client now always attempts to
  decode the JSON-RPC error body of a non-2xx response.

- `nowrapinvalidparams`. Params-decoding failures are now always reported with
  code `-32602`.

- `disablecompleteparamsvalidation`. `Server.complete` now always validates
  the required `ref` and `argument.name` fields.

### 1.8.0

Options listed below were added and will be removed in the 1.10.0 version of the SDK.

- `plaintextstatefulrejection` added. If set to `1`, a stateful
  `StreamableHTTPHandler` will respond with a plain-text `http.Error` 400 body
  when it receives a request carrying per-request metadata (i.e. an
  `io.modelcontextprotocol/protocolVersion` `_meta` field, or an
  `MCP-Protocol-Version` header >= `2026-07-28`), restoring the previous
  behavior. The default behavior was changed so that the server responds with a
  JSON-RPC error of code `CodeUnsupportedProtocolVersion` (`-32022`) carrying
  an `UnsupportedProtocolVersionData` payload that advertises the legacy
  versions the server supports. This lets the client's
  existing renegotiation logic recover and prevents the failure from tearing
  down the underlying connection.

- `blockingcancelnotify` added. If set to `1`, a cancelled call waits
  synchronously for the best-effort `notifications/cancelled` message to be
  delivered (up to `notifyCancellationTimeout`, currently 5 s) before
  returning to the caller, restoring the previous behavior. The delivery
  error is joined into the caller's returned error. The default behavior was
  changed so that the call is retired immediately and the notification is
  sent asynchronously off the caller's return path: the caller returns as
  soon as its context is cancelled and cannot be delayed by a slow or
  unresponsive peer. See issue #1150.

Options below were removed, according to plan:

- `seterroroverwrite`. `SetError` now always preserves existing `Content`.

- `enableoriginverification`. A nil
  `StreamableHTTPOptions.CrossOriginProtection` now always means no
  cross-origin protection. Wrap the handler with cross-origin protection
  middleware instead.

- `disablecontenttypecheck`. Content-Type validation on HTTP POST requests can
  no longer be disabled.

- `disablelocalhostprotection`, whose removal had been postponed to this
  release. Set the `DisableLocalhostProtection` field in
  `StreamableHTTPOptions` or `SSEOptions` to opt out of DNS rebinding
  protection.

### 1.7.0

Options listed below were added and will be removed in the 1.9.0 version of the SDK.

- `customresnotfounderrcode` added. If set to `1`, `ResourceNotFoundError` will
  use the custom error code `-32002` instead of the standard `-32602` (Invalid
  Params), restoring the previous behavior. The default behavior was changed to
  align with SEP-2164 and the JSON-RPC specification.

- `hintomitempty` added. If set to `1`, `ToolAnnotations` JSON marshaling
  will omit `ReadOnlyHint` and `IdempotentHint` when their value is `false`,
  restoring the previous behavior. The default behavior was changed to always
  serialize these fields, since their Go types are bare `bool` (not `*bool`)
  and omitting `false` made it indistinguishable from unset.
  
- `allowsessionsinstateless` added. If set to `1`, stateless streamable HTTP
  servers will read the `Mcp-Session-Id` request header (or generate one via
  `GetSessionID`), set it on response headers, and accept `DELETE` requests,
  restoring the previous behavior. The default behavior was changed so that
  stateless servers ignore session IDs entirely and reject `DELETE` with 405.

- `nomethodnotfoundcodeinerror` added. If set to `1`, the jsonrpc2 layer will not
  include the MethodNotFound Error (`-32601`) in the error response when the 
  requested method in STDIO transport is not found. The default behavior was
  changed to include the MethodNotFound Error in the error response when the
  requested method in STDIO transport is not found.

- `noprotocolerrorbody` added. If set to `1`, the streamable HTTP client will
  not attempt to decode the JSON-RPC error body of a non-2xx HTTP response,
  and any non-transient error will permanently fail the connection, restoring
  the previous behavior. The default behavior was changed so that the client
  attempts to decode the JSON-RPC error body of a non-2xx response, surfaces
  the underlying JSON-RPC error, and wraps it with `jsonrpc2.ErrRejected` so
  that per-call rejections do not tear down the session.

- `nowrapinvalidparams` added. If set to `1`, the server will not wrap
  params-decoding failures with `jsonrpc2.ErrInvalidParams`, so wire responses
  carry the zero-value error code `0` instead of `-32602` ("invalid params"),
  restoring the previous behavior. The default behavior was changed so that
  the server always reports params-decoding failures with the standard
  `-32602` code.

- `disablecompleteparamsvalidation` added. If set to `1`, `Server.complete`
  will not validate that the required `ref` and `argument.name` fields on
  `CompleteParams` are present, restoring the previous behavior of dispatching
  the request to the completion handler unconditionally. The default behavior
  was changed to reject malformed requests with `-32602` (Invalid Params).

### 1.6.1

Options listed below were added and will be removed in the 1.8.0 version of the SDK.

- `disablecontenttypecheck` added. If set to `1`, Content-Type validation on
  HTTP POST requests will be disabled, allowing requests with non-JSON or missing
  Content-Type headers. The default behavior is to validate that HTTP POST
  requests have Content-Type: application/json.

### 1.6.0

Options listed below were added and will be removed in the 1.8.0 version of the SDK.

- `seterroroverwrite` added. If set to `1`, `SetError` will always overwrite
  `Content` with the error text, restoring the previous behavior. The default
  behavior was changed to preserve existing `Content` if it has already been
  populated.

- `enableoriginverification` added. If set to `1`, default (zero-value)
  cross-origin protection will be applied when
  `StreamableHTTPOptions.CrossOriginProtection` is nil, restoring the
  behavior from v1.4.1-v1.5.0. The default behavior was changed to not
  enable cross-origin protection.

- `disablelocalhostprotection` removal was postponed until 1.8.0, as it is now
  also used in the SSE transport.

Options below were removed:

- `jsonescaping`, according to plan,

- `disablecrossoriginprotection`, it was replaced by
  `enableoriginverification` after the default was changed to not enable
  cross-origin protection.

### 1.4.1

Options listed below will be removed in the 1.6.0 version of the SDK.

- `disablecrossoriginprotection` added. If set to `1`, newly added cross-origin
  protection will be disabled. The default behavior was changed to enable
  cross-origin protection.

### 1.4.0

Options listed below will be removed in the 1.6.0 version of the SDK.

- `jsonescaping` added. If set to `1`, JSON marshaling will preserve the previous
  behavior of escaping HTML characters in JSON strings. The default behavior
  was changed to not escape HTML characters, to be consistent with other SDKs.

- `disablelocalhostprotection` added. If set to `1`, newly added DNS rebinding
  protection will be disabled. The default behavior was changed to enable DNS rebinding
  protection. The protection can also be disabled by setting the
  `DisableLocalhostProtection` field in the `StreamableHTTPOptions` or
  `SSEOptions` struct to `true`, which is the recommended way to disable
  the protection long term. **Removal of this option was postponed until 1.8.0.**
