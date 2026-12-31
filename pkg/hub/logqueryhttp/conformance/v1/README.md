# Log query contract v1: conformance files

For authors of log query adapters, in any language. The contract is described
in [`.design/hosted/log-query-http-contract.md`](../../../../../.design/hosted/log-query-http-contract.md).

- `schema.json`: JSON Schema of every request and response body, under `$defs`.
- `cases.json`: example entries, requests, and the entries each request must
  return.

## Checking an adapter

1. Start from an empty backend or tenant. Write `entries` to it the way Scion's logs reach it, in the
   backend's own format. Add the same offset to every timestamp, and to
   `since` and `until`, if the backend refuses old entries. Skip an entry whose
   `logName` is missing or unknown if the backend cannot hold it.
2. **Query:** send each `request` in `cases` to `POST /v1/query`. The response
   validates against `queryResponse`, and its entries are `want`, in that
   order. An adapter may assign its own `insertId`s; compare the messages and
   labels then, and check that a second query returns the same IDs.
3. **Tail:** for each case without `since`, `until` or a `limit` below 100,
   send the request without `limit` to `POST /v1/tail`, then write the entries.
   The entries streamed are those in `want`, in any order.
4. **Refusals:** each `request` in `refused` gets status 400 and a body that
   validates against `errorResponse`.

A case that uses a filter the adapter does not list in its capabilities must
also get status 400.

The hub enforces the cases marked `hubEnforced` itself: it drops the other
entries even if the adapter returns them. The adapter must still get them
right, because dropped entries count toward the limit it applied.
