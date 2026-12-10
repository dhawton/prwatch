# prwatch

A small web page that lists every open pull request you authored on GitHub,
colored by what it needs. Leave it open on a tablet or a spare screen.

- Fuchsia: in the merge queue, or in tide's merge pool on Prow repos
- Green: you can merge it now (you have write access and GitHub says it can merge)
- Red: a check failed, or the branch has a merge conflict
- Orange: someone commented and is waiting on your reply
- Yellow: waiting on review or CI
- Gray: still a draft
- Blue: merged in the last 8 hours

A PR needs a reply when someone else commented after your last comment or
push, or has the last word in a review thread that is still open. Bots don't
count. Red PRs and drafts keep their color and get a "reply needed" line.
Press the ✓ next to it when the comment isn't for you. It stays hidden until
someone comments on that PR again.

The server polls GitHub's GraphQL API and pushes each result to open pages over
Server-Sent Events, so the page never reloads. It polls every 30 seconds and
slows down on its own if your rate limit gets low. Extra screens cost no extra
API calls.

## Run it

```
go install github.com/dhawton/prwatch@latest
prwatch
```

It uses `GITHUB_TOKEN` or `GH_TOKEN` if set, otherwise `gh auth token`.

It listens on `localhost:8787`. To open it from a tablet or another machine,
listen on your LAN address instead, for example `prwatch -addr 192.168.1.20:8787`.

Flags:

- `-addr` listen address (default `localhost:8787`)
- `-interval` shortest time between polls (default `30s`)
- `-merged-window` how long merged PRs stay (default `8h`)
- `-review-context` status contexts that mean approval rather than CI, such as
  Prow's `tide` or `policy-bot` (default `tide,policy-bot`)
- `-work-orgs` comma-separated GitHub orgs. Adds an All / Work / Personal switch:
  Work shows only PRs in those orgs, Personal the rest. Each screen remembers
  its own choice.
- `-tide-repos` owner/name patterns where Prow's tide merges (default `istio/*`
  plus Solo's istio, ztunnel, proxy, test-infra, istio-tools and
  release-builder). A PR that tide has in its merge pool shows as queued.
- `-bots` logins that are bots but look like people, so their comments never
  need a reply (default `istio-testing`). Logins ending in `-bot` or `[bot]`
  are always skipped.
- `-reply-every` how often to check comments (default `5m`). This query costs
  more, so it runs less often than the rest.
- `-ack-file` where the ✓ presses are kept (default
  `~/.local/state/prwatch/acks.json`). Empty keeps them in memory only.
- `-once` print the list as JSON and exit

There is no login, so anyone who can reach the address sees your PR titles,
private repos included, and can press ✓. Only listen on a network you trust.

## License

Apache 2.0, see [LICENSE](LICENSE).
