# OpenResty data plane

OpenResty accepts public HTTP and HTTPS traffic on each proxy node. It keeps the live route maps in shared memory. The control daemon is the only supported map writer.

## Traffic paths

| Traffic | Route path | TLS certificate |
| --- | --- | --- |
| Site HTTP on port `80` | Send HTTP to the site VM on port `80`. | Not used. |
| Auto proxy HTTP or HTTPS | Compute the VM address from the host and send HTTP to port `80`. | Regional wildcard certificate for HTTPS. |
| Site HTTPS on port `443` | Terminate TLS and send HTTP to the site VM on port `80`. | Regional wildcard certificate. |
| Custom-domain HTTP on port `80` | Send HTTP to the site VM on port `80`. | Not used. |
| Custom-domain HTTPS on port `443` | Read SNI and send TLS to the site VM on port `443`. | Certificate on the site VM. |
| Regional or node control HTTPS | Terminate TLS and send HTTP to `127.0.0.1:9000`. | Regional wildcard certificate. |

SNI means Server Name Indication. OpenResty drops an HTTPS connection with no SNI. It uses the placeholder certificate and an error page for an unknown custom domain.

## Control names

The apply command writes the first labels from `control.domain` and `control.node_domain` to `/var/lib/nginx/control-subdomain`. OpenResty routes these labels to the daemon before it reads the site map. In a normal Atlas configuration, these labels are `proxy` and the local `proxy-NNN` name.

The control daemon rejects `proxy` and every `proxy-*` site key. This rule keeps regional and node control traffic separate from tenant site routes.

## Site traffic

`/var/lib/nginx/region` stores the wildcard zone without `*.`. A host exactly one label below this zone uses the site map. For example, `erp.par-1.example.com` reads the `erp` key.

The wildcard certificate covers site HTTPS traffic. An address of `-` returns `503` for that site.

An address that starts with `https://` or `http://` redirects every request for that site to this exact URL with `302`. The request path and query are not added. Use it for a site that moved, for example `{"address": "https://erp.example.com/app"}`. A custom domain cannot redirect, because OpenResty does not decrypt its HTTPS traffic.

## Auto proxy traffic

An auto-proxy name sends HTTP to a VM without a saved site-map entry. The hostname uses a configured prefix, such as `site-` or `*-vm-`, followed by a base-36 label. OpenResty sends the request to the decoded VM mesh address on port `80`.

The value holds the subnet ID, the 16-bit VM number, and the 32-bit tenant ID: `value = (subnet << 48) | (vm << 32) | tenant`. The VM number is the numeric suffix of its Atlas ID, so `vm-2-0011` uses `11`.

The label is this value in lowercase base 36, in at most 12 characters. The regional mesh prefix supplies `fdaa:<region>` when OpenResty decodes the label.

::: details Try the base-36 mapping in Python

This example creates a name and gets the three IDs and the mesh address back from its label:

```python
from ipaddress import IPv6Address

DIGITS = "0123456789abcdefghijklmnopqrstuvwxyz"

def base36(number):
    result = ""
    while number:
        number, digit = divmod(number, 36)
        result = DIGITS[digit] + result
    return result or "0"

region, tenant, subnet, vm = 1, 2, 0, 11
label = base36((subnet << 48) | (vm << 32) | tenant)
name = f"site-{label}.example.com"

decoded, decoded_tenant = divmod(int(label, 36), 1 << 32)
decoded_subnet, decoded_vm = divmod(decoded, 1 << 16)
mesh = IPv6Address(
    (0xFDAA << 112) | (region << 96) | (decoded_tenant << 64) | (decoded_subnet << 48) | decoded_vm
)
print(name, mesh)  # site-lpc8lqa.example.com fdaa:1:0:2::b
```

:::

The proxy accepts only configured host prefixes and a canonical lowercase label. The label has no leading zero. A subnet above 1023 and an unsupported prefix do not route.

A site-map entry for an auto-proxy name counts only when it is a redirect URL, so a stored route cannot send the name to another VM.

::: info Static route, live destination
The name encodes tenant, subnet and VM identity, not a host location. WG Mesh finds the VM's current Metal host after a move. An auto-proxy name alone does not grant access through tenant or guest firewall rules.
:::

`/var/lib/nginx/auto-proxy` holds the address prefix and the configured host prefixes. An empty file disables static routing.

## Custom-domain traffic

OpenResty does not decrypt custom-domain TLS traffic. It connects to the site VM on port `443` and sends a PROXY protocol v2 header before the TLS data. The site VM must accept PROXY protocol v2 and hold the certificate for the requested domain.

OpenResty sends an HTTP-01 challenge for a custom domain to the site VM on port `80` with the requested host. A challenge for a name in the wildcard zone stays local and reads `/var/lib/nginx/acme`.

`http://<any host>/.well-known/frappe-pre-authorize/` returns the wildcard zone as plain text with `Cache-Control: no-store`. Central reads it before it routes a custom domain: the zone proves that the domain points at this region, also through a CDN such as Cloudflare. OpenResty answers it for every host, routed or not, and never forwards it. Without a zone, it returns `503`.

The HTTP and stream workers use separate maps. A custom-domain change passes through the private SNI bridge so both workers receive the same state.

## Waking VMs

OpenResty waits 3 seconds to connect to a site VM. A [sleepy VM](../../compute/sleepy-vms.md) wakes during this wait. A VM that does not exist fails quickly and does not hold a connection.

When OpenResty cannot connect to a site VM, it treats the VM as waking up. It returns `503` with `Retry-After: 3`, `Cache-Control: no-store` and `X-Atlas-Waking: 1`. A browser `GET` or `HEAD` request that accepts `text/html` gets a "Your machine is waking up" page. The page checks the site every 3 seconds. It reloads when a response comes without `X-Atlas-Waking`. Other requests get a plain-text body with the same message.

A VM that accepts the connection and then fails or times out keeps the normal `502` or `504` from OpenResty. The same applies to the control daemon on `127.0.0.1:9000`. Custom-domain HTTPS has no waking page because OpenResty does not decrypt that traffic.

OpenResty keeps connections to site VMs open and uses them again for the next requests. Without this, a busy site uses up the local ports of the proxy node. OpenResty closes a connection after 10 seconds without a request, before the guest nginx closes it. The close counts as a request for a sleepy VM, so it wakes a VM with an idle timeout of less than 10 seconds.

A VM can stop without closing its connections, for example after a host crash. Its open connections then stay in the pool for up to 10 seconds. A request on one of them gets no waking page and waits up to `proxy_read_timeout`.

| Timeout | Value | Applies to |
| --- | --- | --- |
| `proxy_connect_timeout` | `3s` | HTTP connections to a site VM. |
| `proxy_connect_timeout` | `5s` | Stream connections for custom-domain HTTPS. |
| `keepalive_timeout` | `10s` | An unused connection to a site VM. |
| `preread_timeout` | `5s` | The TLS ClientHello on port `443`. |
| `client_header_timeout` | `10s` | The request headers from a client. |
| `proxy_read_timeout` | `600s` | The response from a VM, `3600s` for `/socket.io`. |

## Abuse protection

OpenResty counts abuse events for each client, and the control daemon decides which clients to block or throttle. A blocked client gets `403` with `Blocked. Contact support.` for every host, until an operator removes the block. The block stays after a restart.

A throttled client goes through a leaky bucket of 20 requests a second with a burst of 40. OpenResty delays a request inside the burst and sends `429` with `Retry-After: 1` for a request past it. The throttle ends after 10 minutes. A restart removes all throttles.

A client is one IPv4 address or one IPv6 `/64` prefix. The daemon acts on a client when its events of one kind pass the limit of that kind in any 60 seconds:

| Kind | Event | Limit | Action |
| --- | --- | --- | --- |
| `bot_scan` | A `4xx` response for a path that contains `/admin`, `/.env`, `/.git/`, `/.svn/`, `/.hg/`, `/.aws/`, `/.ssh/`, `/.docker/`, `/.vscode/sftp.json`, `/vendor/phpunit/`, `/phpinfo.php`, `/cgi-bin/` or `/xmlrpc.php`. A site that serves the path does not count. A browser request that a page sent does not count, because any page can make a browser request these paths. | 30 | Block |
| `4xx` | A response with a `4xx` status. The `429` of the throttle does not count. A request that the client closes before the response, which nginx logs as `499`, does not count. A browser closes all its pending requests when the user reloads or leaves a page. | 600 | Block |
| `5xx` | A `5xx` response that the site VM sent. A gateway error, a timeout of the VM and the waking page of the proxy do not count. | 1200 | Block |
| `2xx` | A response with a `2xx` status. | 6000 | Throttle |

WordPress paths are not scanner paths because a VM can run WordPress. The error limits are high so that an office behind one address is not blocked. A `5xx` is often a fault of the site, so its limit is the highest.

The `2xx` limit is 100 requests a second for a complete minute. A throttled client gets at most 1200 requests a minute, which is below the limit, so the throttle always ends after 10 minutes. If the client passes the limit again, the daemon throttles it again in the next 2 minutes.

The counts move through these steps:

1. OpenResty adds 1 to the count of the client for each event.
2. Every 10 seconds, one worker moves the counts of the tick before the last one into a bucket for that 10 second tick. No worker counts into that tick any more. A bucket expires after 2 minutes.
3. Every 65 seconds, the control daemon reads the buckets from `GET /v1/abuse/buckets?since=<tick>` on the admin socket. OpenResty sends only the ticks after `since`, the last tick that the daemon checked. The first read has no `since` and gets all buckets. The daemon keeps the last 12 ticks and adds each window of 6 consecutive ticks that it did not check before. The first read checks only its newest window.
4. For each client above a block limit in a window, the daemon sends a block to every node of the cluster. For a client above the throttle limit, it calls `PUT /v1/throttles/<client>` on its local OpenResty.

Every node holds the same blocks. Each node keeps its own throttles. [Control daemon abuse protection](control-daemon.md#abuse-protection) explains how a block reaches every node and how to remove it.

When the `abuse_blocked` dictionary is full, a new block removes the least recently used block and OpenResty logs a warning. A cluster snapshot with more blocks than the dictionary holds installs the same way.

The `abuse_counts` and `abuse_buckets` dictionaries have 64 MB each, enough for about 170,000 clients with one kind of event in each tick. When one of them is full, OpenResty removes the least recently used entries and logs a warning. The removed events are lost, so the daemon can miss a client above a limit.

To find and remove a throttle on a node:

```sh
sudo curl --unix-socket /run/nginx/admin.sock http://localhost/v1/throttles
sudo curl --unix-socket /run/nginx/admin.sock -X DELETE http://localhost/v1/throttles/203.0.113.7
```

`GET /v1/throttles` returns the time at which each throttle ends.

## Route state

The control daemon writes the maps below `/var/lib/nginx` at most once each second after a change. OpenResty loads them once at start, so a restart does not wait for the control daemon. OpenResty does not write these files itself, because a read of a large map from shared memory stops traffic in that worker.

| File | Data |
| --- | --- |
| `map.json` | Site map. |
| `domains-http-map.json` | Custom-domain HTTP map. |
| `sni-map.json` | Custom-domain TLS map. |
| `auto-proxy` | Address and host prefixes for static routes. The control daemon writes it. |
| `blocked.json` | Blocked abuse clients. |

The control daemon also stores the complete cluster snapshot in `/var/lib/nginx/cluster-state.json`. This snapshot contains both maps, the blocks and their generation. At daemon startup, the control daemon installs its saved snapshot into OpenResty. It then replaces it with a newer peer snapshot when one is available.

Do not edit these files while the services run.

## Certificates

The setup script creates `/var/lib/nginx/certs/_placeholder`. This certificate lets OpenResty start before Atlas sends the regional certificate.

The apply command validates and installs the active wildcard certificate below `/var/lib/nginx/certs/<region>`. It then updates `/var/lib/nginx/certs/fullchain.pem` and `/var/lib/nginx/certs/privkey.pem`.

## Private interfaces

| Path | Use |
| --- | --- |
| `/run/nginx/admin.sock` | Map API for the local control daemon, and the abuse counts, blocks and throttles. |
| `/run/nginx/sni-bridge.sock` | Map bridge between HTTP and stream workers. The owner is `root:nginx`. |
| `/var/lib/nginx/acme` | ACME challenge files for the wildcard certificate. |

Do not expose either socket outside the VM.

## Checks

```sh
sudo systemctl status openresty.service
sudo /usr/local/openresty/nginx/sbin/nginx -t -c /etc/nginx/nginx.conf
journalctl -u openresty.service -f
```
