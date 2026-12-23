# Tenant API and identity

Tenants and Central use the tenant API to manage VMs, images, public IPs, and state webhooks in one region. Provider administration stays in Desk. A tenant can control the power of a host only when Atlas [assigns the host to it](#externally-managed-hosts).

This page covers tenant scope and response conventions. [Signing keys and tokens](signing-keys.md) explains the credential format and regional key set. **For each operation, its fields, and its errors, use the [Atlas API reference ↗](/api/atlas/).** A running site also serves it at `/api/atlas/docs`.

## Request authentication

Send service credentials as `Authorization: Bearer <token>`. A System Manager session can also use the API.

The authentication hook validates identity and allowed paths before route execution. Frappe permissions restrict record access. Guests can read only the API docs and public key set, and call `/api/method/ping` for uptime checks. Realtime consoles use their own token.

## Tenant scope

The signed `tenant` claim sets the boundary. Regional callers run as their tenant's Frappe user. `X-Tenant-ID` is an unsigned 32-bit integer.

| Caller | `X-Tenant-ID` rule |
| --- | --- |
| Regional token, such as `tenant=7` | Must match the signed tenant. A different value returns `400`. |
| Central token with `tenant=*` | Required on tenant routes. Missing or invalid values return `400`. |
| System Manager session | Required on tenant routes. |

Central-wide routes, such as `PUT /api/atlas/webhooks`, need no tenant header. Regional tokens receive `403` there. Another tenant's resource returns `404`. Tenant responses include `tenant_id`.

### System tenant

Only callers acting for **tenant `0`** can:

- Create a privileged VM or System image.
- Set snapshot `image_type=system`.
- Set snapshot `cache_image` or `memory_snapshot`.

Other tenants receive `400`. These image values cannot change after creation.

### Externally managed hosts

An operator can [assign a Metal host](../region/hosts-and-providers.md#externally-managed-hosts) to one tenant. The tenant can then:

| Operation | Route |
| --- | --- |
| List and read its hosts | `GET /api/atlas/hosts`, `GET /api/atlas/hosts/{id}` |
| Control the power | `POST /api/atlas/hosts/{id}/actions/power-on`, `power-off` or `reboot` |
| Change the tags | `PATCH /api/atlas/hosts/{id}/tags` |
| Give a process on the host [the network of a VM](../networking/virtual-interfaces.md) | `POST /api/atlas/virtual-interfaces` |

`power-off` and `reboot` ask the operating system first. Send `{"force": true}` for a host that hangs. A provider without a forced action does the normal one.

A power action returns `202` when the provider accepts it. Poll the host until `power_state` is `On` or `Off`. Atlas reads it live from the BMC, or from the API of AWS or Scaleway. It is null when a Generic host has no BMC, or when the read fails.

A `503` with the code `power_action_failed` means that the provider refused the action, and the Error Log has the reason. Each accepted action adds a comment with the tenant ID to the Metal Server.

A host that the tenant does not manage returns `404`, also for tenant `0`. Only the host list is different: tenant `0` gets every host, because it grants [people access to hosts](../region/host-access.md#people-access-through-warpgate).

## Conventions

| Area | Rule |
| --- | --- |
| Error body | `error.code`, `error.message`, `error.fields`. |
| Error status | `400` validation, `401` unauthenticated, `403` denied, `404` missing, `409` invalid state. |
| Host work | `202`. Poll the resource for completion. |
| Lists | `items`, `offset`, `limit`, `has_more`. Default limit 20. Maximum 100. |
| Tags | `tag=key:value,key:value`. Every pair must match. |
| Updates | `PATCH` changes sent fields and needs at least one. `PUT` replaces the value. |
| Time | Unix seconds for timestamps. Seconds for durations. |

A create or resize that cannot place the VM returns `503`:

| Code | Action |
| --- | --- |
| `out_of_capacity` | Retry later when capacity is available. |
| `capacity_unknown` | Retry after the response's `Retry-After` interval. A host sent no recent capacity sample, for example while Atlas updates. |
| `placement_busy` | Retry after the response's `Retry-After` interval. |
| `affinity_unsatisfied` | No host with room meets the affinity rules of the VM. Change the rules, or add a host that meets them. |

See [host selection](../compute/placement.md) for capacity rules.

## Limits and recovery

Host work returns `202` before it finishes. A timeout can leave accepted work in progress, so read the resource again before you retry with different values. [VM state updates](vm-state-updates.md) carry the latest host report, which can be older than the delivery time.

Service tokens have no route scopes. Read the [security model](security.md) before issuing one. To add an endpoint, see [Add a route](../develop/atlas-app.md#add-a-route).

::: details Source code and tests

- [API router](../../atlas/api/router.py) owns route registration and resource groups.
- [API framework](../../atlas/api/core/base.py) owns route handling, with request decoding in `binding.py`.
- [Request authentication](../../atlas/auth/request.py) and [identity handling](../../atlas/auth/identity.py) own caller and tenant rules.
- [Token validation](../../atlas/auth/token.py), [key-set handling](../../atlas/auth/jwks.py), and [regional issuer](../../atlas/auth/issuer.py) own service credentials.
- [Token tests](../../atlas/auth/test_token.py) and [identity tests](../../atlas/auth/test_identity.py) show access rules.

:::
