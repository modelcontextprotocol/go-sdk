# MCP Server Cards

%toc

!!! warning "Experimental API"

    The
    [`extensions/servercard`](https://pkg.go.dev/github.com/modelcontextprotocol/go-sdk/extensions/servercard)
    package implements the
    [Server Card extension](https://github.com/modelcontextprotocol/ext-server-card)
    from [SEP-2127](https://github.com/modelcontextprotocol/modelcontextprotocol/pull/2127).
    It may change or be removed without deprecation as the extension evolves.

An MCP Server Card is a static JSON document that describes a remote server's
identity and connection endpoints before a client connects. It does not list
tools, resources, or prompts, and its claims are advisory: clients must treat
the live connection, including `server/discover`, as authoritative.

Clients find cards through an
[AI Catalog](https://github.com/Agent-Card/ai-catalog), which a domain may
publish at `/.well-known/ai-catalog.json`. The recommended location for a card
is `<streamable-http-url>/server-card`. The Go SDK serves cards and catalogs;
client-side discovery is not yet provided.

## Serve a card and an AI Catalog

%include ../../extensions/servercard/example_test.go serve -

`BuildServerCard` copies the name, title, description, version, website URL,
and icons from `mcp.Implementation`. `WithName` and `WithDescription` override
them, because a card name must be a reverse-DNS `namespace/name` identifier and
its description at most 100 characters. Other options add remotes, repository
information, and `_meta`. The result is validated before it is returned; call
`ServerCard.Validate` after changing a card directly.

`NewHandler` takes the full public URL of the MCP endpoint. It never derives the
URL from the request's `Host` header, which a client controls. If the card has
no remotes, the served card lists the endpoint as its only Streamable HTTP
remote. An invalid card or endpoint is an error, so it fails at startup rather
than on each request. The card is encoded once; later changes are not served.

`Handler.Entry` returns the card's catalog entry. Its identifier is
`urn:air:<reversed namespace>:mcp:<name>`, so `com.example/dice-roller` becomes
`urn:air:example.com:mcp:dice-roller`. Its URL is the endpoint URL without its
query or fragment, followed by `/server-card`; mount the card handler there.

`NewCatalogHandler` serves `specVersion` `"1.0"`. Other entries may carry a
card inline in `data` or point at other artifact types. It rejects an entry
with neither or both of `url` and `data`, an invalid inline card, a relative URL
or one with credentials, and duplicate identifiers.

Both handlers answer `GET` and `HEAD` with the document's media type,
`Cache-Control: public, max-age=3600`, and a content-derived `ETag`, and return
`304 Not Modified` when `If-None-Match` matches. They allow cross-origin reads,
expose `ETag`, and answer `OPTIONS` preflight requests with `204 No Content`.

## Security

Cards and public catalogs are read before authentication, so they must not
contain credentials, secret input values, internal hostnames, or private
network topology.

A remote's `extensionsInfo` holds data defined by each extension, such as
webhook verification keys. A client may rely on it for a security decision only
when it fetched the card over HTTPS from the same origin as that remote's URL,
without a cross-origin redirect, and never from an inline catalog entry.
`Validate` requires its keys to be prefixed `_meta`-style identifiers and its
values to be JSON objects.
