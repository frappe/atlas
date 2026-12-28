# atlas-console

The public page and WebSocket for VM consoles, so a region can keep Atlas behind a VPN. It has 2 programs: `atlas-console` serves the internet behind nginx and holds no key, and `atlas-console-bridge` opens the consoles on Metal.

- How it works: [public console](../../docs/compute/public-console.md)
- Code contract: [SPEC.md](SPEC.md)

Build with `make build`.

atlas-console uses the [AGPL-3.0 license](../../license.txt).
