# Serve consoles in public

A region can keep Atlas behind a VPN and still let customers open a [VM console](console.md). The console is at `atlas-console.<wildcard domain>`.

## How it works

nginx in the Atlas VM has one server for `atlas-console.<wildcard domain>`, with the region wildcard certificate. Two programs run behind it, each as its own user:

- **`atlas-console`** serves the page and passes messages. It has no network and holds no key.
- **`atlas-console-bridge`** checks tokens and opens consoles with the Atlas client certificate. It listens on a Unix socket that only `atlas-console` can open.

```mermaid
flowchart LR
    Browser -->|HTTPS| nginx
    nginx -->|Unix socket| Console[atlas-console]
    Console -->|Unix socket| Bridge[atlas-console-bridge]
    Bridge -->|use up token| Redis
    Bridge -->|mutual-TLS WebSocket| Metal
```

Atlas adds `console_url` to the console token response. The URL holds the token in its fragment, so the token is in no request URL. The page sends it in the first WebSocket message. Desk opens this URL too.

The token, the [modes](console.md#choose-a-mode), and the reconnection after a `metald` restart are the same as in the Atlas page.

## Set it up

`sudo atlas-vm setup` installs both programs and the nginx server. It creates the DNS name as a CNAME to the Atlas site, so the name follows the Atlas VM after a [failover](../region/atlas-vm-cluster.md#how-clients-find-the-active-host). Atlas copies the wildcard certificate to nginx when it issues or renews it.

To keep Atlas private, open the Atlas site and Pilot only on the VPN in Pilot. This rule does not apply to `atlas-console`, which stays public.

## Limits

| Limit | Value |
| --- | --- |
| Time to send the token | 5 seconds |
| WebSockets without an open console | 20 for each address, 1,000 in total |
| Open consoles | 8 for each VM, 1,000 in total |
| Time that a slow browser can block output | 10 seconds |
| Time until a lost browser frees its place | About 1 minute |
| Session length | 6 hours |
| Each program | 512 MiB of memory, 1 CPU, 64 tasks |

These limits do not stop a flood that fills the network link of the host. Only the network provider can stop such a flood.

## What a break-in gives

An attacker who controls `atlas-console` controls the open consoles, and each console that a user opens until the attacker is out. The attacker gets no key, not even the wildcard key that nginx uses, and cannot open the console of another VM.

- `atlas-console` runs without a network. It cannot reach Redis, the mesh, the private network, or the internet. Only nginx and the bridge share a Unix socket with it.
- systemd gives both programs a read-only system without home directories and without extra rights.
- The bridge accepts only a token, input, and a resize, each with a size limit.

The Linux kernel is shared, so an attacker who also breaks the kernel gets the Atlas VM. After a break-in, treat the VMs of all open consoles as compromised.

## If the page does not open

Run these commands in the Atlas VM (`sudo atlas-vm ssh`):

```sh
systemctl status atlas-console atlas-console-bridge
journalctl -u atlas-console -u atlas-console-bridge
nginx -t
```

| Problem | Check |
| --- | --- |
| Certificate warning | Setup did not finish, so nginx still has its test certificate. Run `sudo atlas-vm setup` again. |
| `502 Bad Gateway` | `atlas-console` runs. |
| "Could not reach the virtual machine console." | The bridge runs, and the Metal host is reachable. In a new region, the bridge starts when Atlas first calls a host, because Atlas writes the client certificate then. |

A renewed Atlas client certificate restarts the bridge, which closes the open consoles. Atlas renews this certificate about every 2 years.

::: details Source code and tests

- [atlas-console specification](../../services/atlas-console/SPEC.md) owns the code contract.
- [Installer](../../scripts/install-atlas-console.py) owns the users, systemd units, and nginx server.
- [End-to-end tests](../../services/atlas-console/internal/public/console_test.go) cover tokens, limits, and reconnection.

:::
