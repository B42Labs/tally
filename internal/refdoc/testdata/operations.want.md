### `GET /healthz`

Liveness probe

Reports whether the process should keep running.

No credential.

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The service is alive. | `text/plain` | none |
| `500` | The request failed. The body says how. | `application/problem+json` | none |

### `GET /api/v1/items/{cloud}`

List the items of one cloud

Returns the items of the cloud, narrowed by whichever filters the request carries.

One call answers one page. `next_cursor` is what the next call passes as `cursor`.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `path` | yes | string | The installation the items live in. |
| `kind` | `query` | no | `draft`, `final` | Serve only the items of this kind. |
| `since` | `query` | no | string, `date-time` | Serve only the items at or after this instant, the inclusive bound of the window. |
| `limit` | `query` | no | integer, 1 to 1000, default `100` | How many items one page carries at most. |
| `cursor` | `query` | no | string | The `next_cursor` of the page before this one. It is opaque: a client passes it back as it received it. |

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | One page of items. | [ItemList](/reference/api/reporting-api-schemas#itemlist) | none |
| `400` | The request failed. The body says how. | `application/problem+json` | none |

### `POST /api/v1/items/{cloud}`

Ingest items

Stores a batch of items. The body is either one item or an array of them.

Security: `ingestToken`, or `apiToken` and `internalToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `path` | yes | string | The installation the items live in. |

The request body is `application/json`, an [Item](/reference/api/reporting-api-schemas#item) or an array of [Item](/reference/api/reporting-api-schemas#item).

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `200` | The batch was processed. | [ItemList](/reference/api/reporting-api-schemas#itemlist) | none |
| `202` | The batch was queued, and the body is what it holds. | [Item](/reference/api/reporting-api-schemas#item) or [ItemList](/reference/api/reporting-api-schemas#itemlist) | none |
| `413` | The batch carried more items than one call takes. | `application/problem+json` | none |

### `PUT /api/v1/items/{cloud}`

Replace the items of one cloud

Stores the items of the cloud, replacing whatever stood there. It declares no credential of its own and takes the document's.

Security: `apiToken`

| Name | In | Required | Type | Description |
| --- | --- | --- | --- | --- |
| `cloud` | `path` | yes | string | The installation the items live in. |

The request body is `application/json`, an [Item](/reference/api/reporting-api-schemas#item).

| Status | Description | Body | Headers |
| --- | --- | --- | --- |
| `201` | The items as they now stand. | [ItemList](/reference/api/reporting-api-schemas#itemlist) | `Location` |
| `400` | The request failed. The body says how. | `application/problem+json` | none |
