---
title: Deploy
weight: 30
---

# Deploy

```sh
export TSPAGES_SERVER=https://pages.<tailnet>.ts.net   # optional, see below

tspages deploy ./examples/hello              # site name defaults to dir name
tspages deploy -site docs ./dist
tspages list
tspages delete docs                          # also removes the docs node from the tailnet
tspages deployments docs                     # retained deployments, newest first; * marks the live one
tspages rollback docs                        # make the deployment before the live one live again
tspages rollback docs 20250102-150405.000-abc123   # or a specific retained deployment
tspages publish docs                         # serve docs on the public internet too (Funnel)
tspages unpublish docs                       # back to tailnet-only
```

`-server` (or `TSPAGES_SERVER`) defaults to `https://pages`. The control
plane's certificate only names its full MagicDNS name, so the CLI completes a
bare hostname like `pages` with the tailnet name of the Tailscale running on
your machine (`https://pages.<tailnet>.ts.net`). Set the full URL yourself
when that machine isn't on the same tailnet, when Tailscale isn't running
locally (as in CI).

The server keeps the last `-keep` deployments of each site (default 3).
Rollback only moves the live pointer: it neither prunes nor creates a
deployment, and the next deploy prunes by age as usual.

An upload is at most `-max-upload-mb` MiB compressed (default 512). Once
extracted, one deployment may hold at most `-max-files` entries, files plus
directories (default 100,000), and 1 GiB of file contents. A deploy past
either limit is rejected and nothing goes live.

Two limits protect the whole server, whoever deploys (branch sync included):

- **`-max-sites`** (default 100, `0` for no limit) caps how many sites exist.
  Every site is a tailnet device and a Tailscale client in the server's
  memory, so a glob grant could otherwise use up both. A deploy that would
  create one more site is refused with `409 Conflict`. Existing sites can
  always be deployed, even when there are already more than the limit. Delete
  sites you no longer need, such as previews whose cleanup job never ran, or
  raise the limit.
- **At most 4 deploys run at once.** Further ones wait for their turn before
  the server reads the upload (or, for branch sync, downloads it). The CLI
  gives up after 10 minutes, waiting included. The GitHub Action has no
  limit of its own: it waits until the step's or job's `timeout-minutes`.

Once a deploy has its turn, its upload has 15 minutes to finish. An upload
that sends nothing for 60 seconds fails sooner with `upload stalled`, so a CI
runner that vanished doesn't hold up other deploys. Nothing goes live; run
the deploy again.

The same 60-second limit covers [branch sync](branch-deploys.md): a download
that GitHub doesn't start to answer, or that stops arriving, fails with
`download stalled` in the server's log, and the next poll tries again. The
whole download has 10 minutes.

When run inside GitHub Actions, the CLI automatically records the commit,
ref and run URL with the deployment.
