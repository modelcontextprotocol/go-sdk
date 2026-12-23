# MCP Server Cards

%toc

!!! warning "Experimental API"

    Server Cards and the Go APIs in
    [`extensions/servercard`](https://pkg.go.dev/github.com/modelcontextprotocol/go-sdk/extensions/servercard)
    are experimental. They may change or be removed without deprecation as
    the [Server Card extension](https://github.com/modelcontextprotocol/ext-server-card)
    from [SEP-2127](https://github.com/modelcontextprotocol/modelcontextprotocol/pull/2127)
    evolves. Pin the SDK version if you depend on them in a deployed system.

An MCP Server Card is a static JSON document that describes a remote server's
identity and connection details before a client connects. The format is being
developed in the
[Server Card extension](https://github.com/modelcontextprotocol/ext-server-card).

A Server Card describes connectivity, not capability. It does not list tools,
resources, or prompts. Its claims are advisory: after connecting, clients must
use the live connection, including `server/discover`, as the authoritative
source for server metadata, capabilities, and access.

## Discovery

A typical discovery flow is:

1. A client obtains a Server Card URL from trusted configuration or an AI
   Catalog.
2. The client fetches the URL with an `Accept:
   application/mcp-server-card+json` header.
3. The client validates the card and selects one of its advertised remote
   endpoints.
4. The client connects and uses `server/discover` and the live runtime APIs
   for server metadata and capabilities.

A card may be served from any unreserved URI. For a Streamable HTTP endpoint,
the recommended location is `<streamable-http-url>/server-card`. For example,
an endpoint at `https://dice.example.com/mcp` would normally publish its card
at `https://dice.example.com/mcp/server-card`.

The Go SDK builds, validates, and serves Server Cards and an AI Catalog that
lists them. It does not yet provide client-side discovery; that will follow
separately.

## Card fields

| JSON field | Required | Description |
| --- | --- | --- |
| `$schema` | Yes | The Server Card schema URL. [`BuildServerCard`](https://pkg.go.dev/github.com/modelcontextprotocol/go-sdk/extensions/servercard#BuildServerCard) uses the canonical v1 schema. |
| `name` | Yes | A stable reverse-DNS namespace/name identifier, such as `com.example/dice-roller`. |
| `description` | Yes | A user-facing description of at most 100 characters. |
| `version` | Yes | The exact server version. Ranges and wildcards are invalid. |
| `title` | No | A human-readable display name. |
| `websiteUrl` | No | The server's website. |
| `icons` | No | Icons suitable for display in a client. |
| `repository` | No | Source repository metadata. |
| `remotes` | No | Streamable HTTP or legacy SSE connection endpoints, with optional per-remote `extensionsInfo`. |
| `_meta` | No | Namespaced extension metadata. |

The canonical v1 schema identifier currently returns `404` while the extension
is pre-release. Until it is published, use the extension repository's generated
[`schema.json`](https://github.com/modelcontextprotocol/ext-server-card/blob/28db12c9b4a379489d46e49bf1bd4a991f05c9b7/schema.json)
as the validation payload. Its
[`schema.ts`](https://github.com/modelcontextprotocol/ext-server-card/blob/28db12c9b4a379489d46e49bf1bd4a991f05c9b7/schema.ts)
source is authoritative.

`BuildServerCard` copies `name`, `title`, `description`, `version`,
`websiteUrl`, and `icons` from
[`mcp.Implementation`](https://pkg.go.dev/github.com/modelcontextprotocol/go-sdk/mcp#Implementation).
`WithName` and `WithDescription` override the implementation values.
`Implementation.Name` is free-form, but a Server Card name must be a reverse-DNS
namespace/name identifier. A Server Card-enabled server should use the same
stable reverse-DNS identifier for both values so its pre-connection and runtime
identities do not contradict each other.

## Build a card

Use `BuildServerCard` with an exact implementation version, a reverse-DNS card
name, and a short description. Add remotes, repository information, and
namespaced metadata as needed.

%include ../../extensions/servercard/example_test.go build -

`BuildServerCard` validates the result before returning it. Call
[`ServerCard.Validate`](https://pkg.go.dev/github.com/modelcontextprotocol/go-sdk/extensions/servercard#ServerCard.Validate)
again after modifying a card directly.

## Serve a card and an AI Catalog

Serve the card on a public route that does not require MCP authentication.
`NewHandler` takes the card and the full public URL of the MCP endpoint, and
`NewCatalogHandler` lists the card in an AI Catalog:

%include ../../extensions/servercard/example_test.go serve -

The endpoint URL is required. The handlers never derive it from the request's
`Host` header, which a client controls. If the card lists no remotes, the
served card lists the endpoint as its only Streamable HTTP remote.
`NewHandler` returns an error for an invalid card or endpoint, so a bad card
fails at startup instead of on each request. The card is encoded once; later
changes to it are not served.

`Handler.Entry` returns the card's catalog entry. Its identifier is
`urn:air:<reversed namespace>:mcp:<name>`, so `com.example/dice-roller` becomes
`urn:air:example.com:mcp:dice-roller`. Its URL is the endpoint URL without its
query or fragment, followed by `/server-card`. Mount the card handler at that
path, such as `/mcp/server-card` for an endpoint at `/mcp`.

`NewCatalogHandler` declares `specVersion` `"1.0"` and accepts other entries,
for example an inline card in `data` or a different artifact type. It returns an
error if an entry has neither or both of `url` and `data`, an inline Server Card
is invalid, a URL is not absolute or contains credentials, or two entries share
an identifier. Mount it at `servercard.CatalogPath`
(`/.well-known/ai-catalog.json`) for domain-level discovery.

Both handlers:

- accept `GET` and `HEAD`;
- answer `OPTIONS` preflight requests with `204 No Content`, allowing `GET`
  with `Content-Type` and `If-None-Match` headers;
- return `application/mcp-server-card+json` or `application/ai-catalog+json`;
- enable cross-origin reads with `Access-Control-Allow-Origin: *`;
- send `Cache-Control: public, max-age=3600`;
- send a strong content-derived `ETag` and exposes it to browser clients; and
- return `304 Not Modified` when `If-None-Match` matches.

The current extension recommends `ETag` and `If-None-Match` support and requires
the CORS headers needed for browser clients to use them.

## Host static JSON

Server Cards are static metadata, so they can also be generated during a build
and hosted by a web server, object store, or CDN:

%include ../../extensions/servercard/example_test.go static -

The example uses a card returned by `BuildServerCard`, so it is already
validated. Configure the hosting layer to return `servercard.MediaType`, allow
cross-origin `GET` requests, and use appropriate cache validators.

## AI Catalog context

The extension's
[discovery document](https://github.com/modelcontextprotocol/ext-server-card/blob/28db12c9b4a379489d46e49bf1bd4a991f05c9b7/docs/discovery.md)
delegates catalog discovery to the
[AI Catalog specification](https://github.com/Agent-Card/ai-catalog/blob/28825483143ce9f3b344ed01dc2771d4adf02d01/specification/ai-catalog.md).
AI Catalog documents use `application/ai-catalog+json`, contain `specVersion`
and `entries`, and may be published at any URL. A domain may advertise one at
`/.well-known/ai-catalog.json`, which is the only well-known URI used for
Server Card discovery. Serve individual cards at ordinary URLs, not under
`.well-known`.

An MCP entry uses `type: "application/mcp-server-card+json"` and contains
exactly one of:

- `url`, which the client fetches with `Accept:
  application/mcp-server-card+json`; or
- `data`, which contains the inline Server Card.

Use the JSON member `type`, not the obsolete `mediaType`. Avoid duplicating the
card's display name, description, version, or repository data in the catalog
entry, where those values could drift. AI Catalog defines `urn:air:` entry
identifiers and uses the `mcp` namespace for MCP entries.

Do not publish an MCP-specific catalog at
`/.well-known/mcp/catalog.json`; the extension removed that format.

## Security and operations

Server Cards and public catalogs are normally available before authentication.
Do not include credentials, populated secret inputs, internal hostnames, or
private network topology in them.

Treat card and AI Catalog URLs as untrusted input. A client that fetches a
discovered URL should enforce its normal outbound network policy, including
HTTPS requirements in production and protections against server-side request
forgery. Deployments should also apply reasonable rate limits, caching, and
polling intervals.

Do not use card claims as authoritative security or access-control data. The
connected MCP server's live protocol responses take precedence.

A remote's `extensionsInfo` holds information defined by each extension, such
as webhook verification keys. An entry does not declare that the server
supports the extension. A client may rely on this information for a security
decision only when it fetched the card over HTTPS from the same origin as that
remote's URL, after variable substitution, without a redirect to another
origin. It must not rely on such information from a card hosted on another
origin or embedded inline in an AI Catalog entry. Keys must be prefixed
`_meta`-style identifiers, such as `io.modelcontextprotocol/events`, and values
must be JSON objects; `Validate` enforces both.
