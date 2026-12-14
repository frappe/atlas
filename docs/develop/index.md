# Set up development

Use this guide to choose the smallest environment for your change. Atlas app work needs a Frappe site. Metal and WG Mesh work needs Linux host features.

::: warning Local setup is a work in progress
The local setup guides are not fully verified. Steps can be incomplete or change. Ask the team if a step does not work.
:::

If this is your first change, read [how a VM request works](../start/how-a-vm-request-works.md). Then use the [code map](code-map.md) to find the owner and its tests. Choose a setup below for that owner.

## Follow a change through the system

1. Read the topic's handbook page to learn the request path, saved state, and failure path. The [architecture](../start/architecture.md) shows which component owns each part.
2. Use the [code map](code-map.md) to find the owner, its nearby `SPEC.md`, and the first test to read.
3. Follow the input from its API or job to the saved record and the worker that applies it. For example, the [firewall guide](../networking/host-networking.md#how-metal-applies-a-firewall-change) follows a network request to the host rule update.
4. Change the owning component and run its focused tests. Use host tests when Linux, ZFS, KVM, or packet behavior matters. Update the authoritative handbook page when behavior changes.

## Choose an environment

| Work | Start here | Needs |
| --- | --- | --- |
| Atlas app, DocTypes, and placement | [Atlas development](atlas-app.md) | Frappe, MariaDB, Redis, and a site |
| Metal code and VM runtime | [Metal development](metal.md) | Go and Linux host tools |
| Metal integration tests | [Metal testing](metal-testing.md) | Linux, root, KVM, ZFS, systemd, and iptables |
| HTTP proxy | [Proxy development](http-proxy.md) | Python 3.14 and OpenResty test tools |
| WG Mesh | [WG Mesh development](wg-mesh.md) | Linux, Go, Clang, libbpf, and a test host for packet checks |
| IPv6 router | [Router design](../networking/ipv6-router.md) and [specification](../../services/ipv6-router/SPEC.md) | Clang and a gateway VM for live checks |

## Run documentation locally

Install the Node dependencies, then start the VitePress server:

```sh
npm install
npm run docs:dev
```

Build the site before you open a pull request:

```sh
npm run docs:build
```

VitePress reads Markdown from the repository. Do not edit `.vitepress/dist` by hand.

## Write documentation

Explain behavior, reasons, and recovery once in the matching handbook section under `docs/`. Keep code contracts in a nearby `SPEC.md` and link to the handbook. A short `README.md` can link to both.

Put a new page in reading order in `.vitepress/sidebar.mts`. Keep source-code links in a `details` block at the end of the page. The `docs-build/internal/` files are background research and are excluded from the site.

## Choose a target branch

Atlas has 3 long-lived branches:

| Branch | Gets | Releases |
| --- | --- | --- |
| `develop` | All pull requests | Nothing |
| `hotfix` | Only backports of commits that are on `develop` | A patch version, such as `v1.2.1` |
| `master` | Only the weekly release pull request | A minor version, such as `v1.2.0` |

1. Raise the pull request on `develop`. Merge it with **Squash and merge**. `develop` requires a linear history, so it takes one commit for each pull request, and its title is the pull request title.
2. To release the change before the next weekly release, add the `backport hotfix` label. After the merge, Mergify opens the backport pull request and assigns it to you.
3. Mergify queues the backport pull request and merges it after the required checks pass. Backports merge in the order that their source pull requests merged on `develop`. Resolve conflicts if Mergify reports them.

Each change merges into `develop` first. The **Backported from develop** check fails a pull request to `hotfix` when one of its commits is not a cherry-pick of a commit on `develop`. Mergify closes other pull requests to `hotfix`. For a manual backport, run `git cherry-pick -x` on the `develop` commit, add the `manual-backport-pr` label and reopen the pull request. Mergify closes each pull request to `master` that the Release workflow did not open.

Mergify merges the base branch into an open pull request that is behind it. It skips drafts and pull requests with conflicts. To update a branch yourself, run `git rebase origin/develop` and push with `git push --force-with-lease`.

Mergify closes a pull request that is open for more than 30 days. To keep it open, add the `keep-open` label.

Mergify labels each pull request. The labels change when you push or edit the title.

| Label | Shows | Example |
| --- | --- | --- |
| `area:` | The changed service or feature | `area: wg-mesh`, `area: placement` |
| `domain:` | The handbook section that the change affects | `domain: networking` |
| `kind:` | The type in the Conventional Commit title | `kind: fix`, `kind: breaking` |
| `risk:` | A change that needs careful review | `risk: migration`, `risk: ebpf` |

The rules are in `.mergify.yml`.

After the tests finish, a bot comment shows the changed lines per module and the Atlas and Metal test coverage. The comment changes after each push.

## Release

The **Release** workflow makes 2 kinds of release:

| Release | Starts when | Version |
| --- | --- | --- |
| Minor | A person merges the weekly release pull request into `master` | `v1.1.2` to `v1.2.0` |
| Patch | Mergify merges a backport into `hotfix` | `v1.2.0` to `v1.2.1` |

Each Wednesday at 09:00 IST, the workflow opens the release pull request `chore(release): v1.N.0` from `release/v1.N.0` to `master`. The branch has one commit with the files of `develop` and the release version in `atlas/__init__.py`. The commit has `hotfix` and `develop` as parents. To open it at another time, run the **Release** workflow on `develop` from the GitHub Actions tab.

Check the release pull request and merge it with **Create a merge commit**. Do not squash it. The workflow then tags `master`, publishes the release and fast-forwards `hotfix` to `master`. So the next patch starts from the new release.

When a backport merges into `hotfix`, the workflow adds the commit `chore(release): Set the version to v1.N.x` to `hotfix`, tags it and publishes a patch release. Frappe shows an update only when this version increases. If a release pull request is open, the workflow also merges `hotfix` into its branch, so the next minor release has the patch. When that merge has a conflict, the workflow comments on the pull request, and a person resolves the conflict.

After each release, the workflow opens or updates a pull request in [`frappe/marketplace`](https://github.com/frappe/marketplace) that advertises the release commit on `hotfix`. Pilot installs Atlas from that commit after the marketplace check passes and the pull request merges. The `MARKETPLACE_PR_TOKEN` secret must be able to push a branch and open a pull request in `frappe/marketplace`.

The notes list the merged pull requests. Mergify opens each backport, so the workflow credits the author of the original pull request. Branch pushes use the `RELEASE_DEPLOY_KEY` deploy key, because `GITHUB_TOKEN` cannot push a change to a workflow file. Immutable releases are on, so a published release and its tag cannot change. Fix a bad release with a new release.

The workflow also builds `metald` and the WG Mesh CLI in the `ghcr.io/frappe/atlas-builder` image. It attaches the 2 binaries and `host-binaries.json` to the release. The manifest gives each binary its version, source digest, SHA-256 and download URL. The release becomes public only after every file is uploaded.

Each binary has its own version. A release increases the version of a binary only when the source of its module changes. A minor release increases the minor version of the binary, and a patch release increases its patch version. A release that changes only Python does not start a Metald Update. The source digest leaves out build output, Markdown files, `metal/formal/` and symbolic links, so a documentation change keeps the version. `atlas/atlas/core/host_binary_release.py` holds this rule.

## Before you submit a change

- Read the nearest component `SPEC.md` before a structural change.
- Run the formatter and focused tests for the component.
- Run `npm run docs:build` when you change documentation or the VitePress configuration.
- Keep each page focused on one reader task.
