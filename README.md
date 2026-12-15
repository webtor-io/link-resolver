# link-resolver

Reads the clip of a public post on a platform of a private list, for link
resources of kind `clip`. rest-api calls `Resolve` when a user inserts the
address of a post; link-seeder calls `Locate` on its own node to learn where
the clip's bytes are served right now. The engine is
[yt-dlp](https://github.com/yt-dlp/yt-dlp), run as one Python process per
call behind a filtering proxy of that call; the Go process around it answers
gRPC, guards the platforms and the pod, and checks every clip with the
torrent-store `links` package before it leaves.

No platform is named here, in the code or in the image. The list comes from
`LINK_PLATFORMS_FILE`; without it every `Resolve` answers `unsupported` and
every `Locate` answers `off`.

## Resolve and Locate

`proto/link-resolver.proto` (package `github.com/webtor-io/link-resolver/proto`):

- `Resolve(url, pick, key, item)` reads the post at `url` and answers a
  `Clip` (the fields of the store's clip descriptor), `ClipCandidates` (2 to
  20 entries of a set; `pick` "0".."19" chooses one), or a `Refusal`.
- `Locate(plat, page, key, item, fmt)` extracts the post page again and
  answers a `Locator`: an https URL, the allowed headers (`User-Agent`,
  `Referer`, `Origin`, `Accept`, `Accept-Language`, `Sec-Fetch-Mode`), the
  cookie for the URL's host and `thumb`, the post's thumbnail address (`""`
  when the post has none or it is not https to a public host on 443; it never
  turns the reply into a refusal), or a `Refusal`.

What the platform said is in the reply, never a gRPC error. A malformed
request is `INVALID_ARGUMENT`.

### Refusal classes

One vocabulary for both calls; `status` is the platform's HTTP status when
one caused the refusal, else 0.

| Class | When | RPC | Breaker |
|---|---|---|---|
| `unsupported` | nothing to extract: the host is in no enabled rule, no extractor of the rule fits, the engine gave nothing, a set of no entries or of 21 and more (a list, not a post), or the extractor says "no video" | both | no |
| `unavailable` | removed, private or missing: the platform's 404/410, the extractor says so, or the post's own page holds a `gone` marker of the rule and the call would be `unsupported` or `broken` | both | no |
| `login` | the post needs a sign-in | both | no |
| `geo` | closed to our addresses by geography | both | no |
| `no_format` | no single https file with video and sound of mp4, m4v, mov or webm; for `Locate`, format `fmt` is gone from the post | both | no |
| `norange` | the format answers `bytes=0-65535` without 206 and a full `Content-Range`, or has no validator (strong `ETag` or `Last-Modified`) | `Resolve` | no |
| `signed` | the path and query match a `secret` pattern of the rule; for `Resolve` also an address the store's `links.Normalize` calls signed | both | no |
| `local` | our address filter (the engine's proxy or the edge reads) refused the address or port | both | no |
| `rate_limited` | the platform's 429, or the extractor says "rate limit" | both | yes, at once |
| `refused` | the platform's 401/403 during extraction | both | yes, for 3 distinct pages within a minute; a page is the rule and the path, without scheme, host or query |
| `network` | DNS, connection, TLS, a dropped transfer, the platform's or the CDN's 5xx, over 5 redirects; for `Locate` also a locator that is not https to a public host on 443 (`localhost`, `*.localhost`, a trailing dot or a numeric IPv4 form counts as not public) | both | no |
| `timeout` | the engine's 30 s ceiling, a socket timeout or the 10 s of the edge reads | both | no |
| `off` | `plat` is not in the list, or its rule is off | `Locate` | no |
| `broken` | anything else: the extractor or the driver failed, the driver answered a class outside this table, an entry lacks a field of the key, or the clip failed `links.Verify` | both | no |

The breaker closes a platform on this pod for 15 minutes. It opens only on
what the engine got from the platform: a 403 or 429 of a CDN edge read never
opens it, and one post that answers 403 (private, removed, regional) does not
either.

### Errors of the resolver's own guards

`RESOURCE_EXHAUSTED` with `ErrorInfo{domain: "link-resolver"}`; the engine is
not started.

| `reason` | When | `metadata["retry_after"]` |
|---|---|---|
| `resolver_busy` | every `RESOLVER_SLOTS` slot of the pod is taken, or the platform used its 30 calls a minute on the pod (burst 30) | 30, or the seconds to the next token |
| `platform_breaker` | the platform's breaker is open | the seconds until it closes, at most 900 |

## Flags

| Flag | Env | Default | |
|---|---|---|---|
| `--host`, `--port` | `LISTEN_HOST`, `LISTEN_PORT` | `:50051` | gRPC; a connection is closed after 30 minutes, so clients spread over the pods again |
| `--link-platforms-file` | `LINK_PLATFORMS_FILE` | | the platform list, re-read every 30 s; clips are off without it |
| `--resolver-slots` | `RESOLVER_SLOTS` | 4 | engine runs at once on the pod |
| `--engine` | `RESOLVER_ENGINE` | `python3 -I /app/driver.py` | the engine command, split at spaces |
| `--use-probe`, `--probe-host`, `--probe-port` | `USE_PROBE`, `PROBE_HOST`, `PROBE_PORT` | 8081 | common-services probe |
| `--use-pprof`, `--pprof-host`, `--pprof-port` | `USE_PPROF`, `PPROF_HOST`, `PPROF_PORT` | 8082 | pprof |
| `--use-prom`, `--prom-host`, `--prom-port` | `USE_PROM`, `PROM_HOST`, `PROM_PORT` | 8083 | Prometheus metrics |

On SIGTERM the gRPC server stops gracefully: a `Resolve` in flight finishes
(at most 40 s), so the pod's grace period must be at least 60 s.

## Lines at start

- `link platforms: off, LINK_PLATFORMS_FILE is not set`, or
  `link platforms: <path>, re-read every 30s`;
- on the first read of the list and on every change:
  `clips: off, the platform list is empty` (no enabled rule, with `skipped`),
  or `link platforms loaded` with `enabled` and `skipped`.

A missing file is an empty list. A file that fails to read or parse keeps the
list read before, with a Warn every 30 s.

## Platform list

JSON, the key `platforms.json` of the ConfigMap `links`:

```json
{"platforms":[{"name":"example","hosts":["example.org"],"extractors":["examplevideo"],"key":"{id}","ua":"honest","secret":["^/c/"],"doors":[],"enabled":true,
  "rewrite":[{"path":"^/m/(.+)$","to":"/$1"}],"gone":[">Not found<"]}]}
```

| Field | Rule |
|---|---|
| `name` | `links.ValidPlat`, unique. It is part of the link ID: renaming a rule gives new IDs to new inserts |
| `hosts` | lowercase hosts without scheme or port; a host covers itself and its subdomains |
| `extractors` | the engine's extractor names, `^[a-z0-9][a-z0-9.:_-]*$`, no patterns; `generic`, `default`, `all` and `end` are refused |
| `key` | a template of `{id}`, `{display_id}`, `{channel_id}`, `{uploader_id}` and printable ASCII without spaces, at least one placeholder |
| `ua` | `honest` (the default, also `""`): `Webtor/1 (+https://webtor.io)`; `default`: the engine's own |
| `secret` | RE2 patterns over `path?query` of the normalized address; a match is `signed`. They hold for the address as pasted and as rewritten |
| `rewrite` | optional: `{path, to}` pairs; the first whose RE2 `path` matches the path of the normalized address replaces it with `to` (`$1` for a group, starts with `/`) before the engine reads it. Another form of a post's address is read as the plain one; the host never changes |
| `gone` | optional: non-empty strings. The post's own page holding one says the post is not there: a call the engine answers with no clip, `unsupported` or `broken` is `unavailable`. Every other class (`rate_limited`, `refused`, `network`, `timeout`, `geo`, `login`, `no_format`) stands, so the breaker still sees a throttle or a refusal. The post's page is one the engine read from the host and path of the address it was given (as rewritten), after redirects; scheme, port and query aside (an embed frame of the post is the post's page). A page it links to, a preview elsewhere or a redirect to another path does not count |
| `doors` | read by rest-api: empty is every media door, else only these claims domains |
| `enabled` | `false` by default: a rule without it is off |

A rule that fails these is skipped with a Warn naming its number and the
field, never the value; so is a second rule of the same `name`.

## Metrics

| Series | Labels |
|---|---|
| `resolver_extract_total` (counter) | `platform` (the rule's name, `none` without a rule), `rpc` (`resolve`, `locate`), `outcome` (`ok`, `candidates` or a refusal class). Every call that got a reply; 0 series for each enabled rule, and for `none` |
| `resolver_extract_seconds` (histogram) | `platform`, `rpc`; buckets .25 to 45 s |
| `resolver_breaker_trips_total` (counter) | `platform` |
| `resolver_rejected_total` (counter) | `platform`, `reason` (`resolver_busy`, `platform_breaker`) |
| `grpc_server_*` | the gRPC Prometheus middleware |

No label carries a host, key or address. A call logs one line with only
`platform`, `rpc`, `outcome`, `ms`, the link `id` when known, `exc` (the
type name of the engine's exception) when `broken`, and `reason` when
`unsupported`: which rule matched, never the engine's text.

| `reason` | The call is `unsupported` because |
|---|---|
| `no_rule` | the host is in no enabled rule |
| `no_extractor` | no extractor of the rule fits the address (a channel or list page under a rule of posts), or the engine says "unsupported url" |
| `no_result` | the extractor fits but gave nothing, as one does for a post without a video it can read on the post's page (the post's own page with a `gone` marker of the rule makes it `unavailable` instead) |
| `no_video` | the extractor says "no video", "no formats" or "not a video" |
| `set_size` | a set of no entries or of 21 and more |

## Security

- **A process per call.** `python3 -I /app/driver.py` takes the request on
  stdin, never in its arguments, and answers one JSON line. Its environment
  is only `PATH`, `HOME=/nonexistent`, `LANG` and `YTDLP_NO_PLUGINS=1`;
  its stderr is dropped, since the engine's messages carry the address. It
  runs in a process group of its own, killed whole after 30 s, and caps its
  own address space at 512 MiB, so a run that grows dies alone.
- **A proxy per run.** yt-dlp is configured to use only a proxy of its own
  run on `127.0.0.1`, which lets CONNECT and absolute-form requests through
  only to public addresses on ports 80 and 443. This is configuration, not
  a sandbox: the process shares the pod's network, so a socket the engine
  opened on its own would bypass the proxy. Isolating it is the
  deployment's (a NetworkPolicy, where the cluster enforces one); the
  smoke's proxy step guards each engine bump. The edges of a clip (two
  64 KiB ranges) are read by the Go process through the same address
  filter, and a cookie goes only over https to the format's host.
- **Only the rule's extractors.** The engine loads only the extractors of the
  matched rule; `generic`, which would read any page, is refused in the list.
  `geo_bypass` is off.
- **No disk, no token.** The image runs as uid 65534 with a read-only root
  file system; the engine keeps no cache. The pod needs no service account
  token.
- Addresses, pages, keys, locators and cookies never reach a log line, a
  metric label or a gRPC status text.

## Image

`python:3.13-slim` (pinned by digest) with the static Go server in
`/app/server`, the driver in `/app/driver.py`, and yt-dlp without extras,
pinned by hash in `engine/requirements.txt` and installed with `--no-deps
--require-hashes`.

`./server smoke` checks the engine without network, one line a step:

```bash
docker run --rm --read-only --network none -e SMOKE_EXTRACTORS=<names> <image> ./server smoke
```

1. the engine's version is the one of `/app/requirements.txt` (`--requirements`),
   and Python sees CA certificates;
2. every extractor of `SMOKE_EXTRACTORS` (comma-separated) is in the engine;
   a missing one is named by its number, since the list is private;
3. an https and an http address go through a stub proxy, which refuses them.

## Engine update

Dependabot opens a pull request a week for yt-dlp (`engine/`), for the Go
build stage, and for the python base by digest only: its version stays the
measured one. The `Smoke` workflow builds the image on amd64 and arm64 and runs
the smoke and the driver tests in it without network; the extractor list is
the repository secret `SMOKE_EXTRACTORS` (also a Dependabot secret). The
owner merges after a green smoke. A platform that the engine no longer reads
is fixed within 2 days: by the release that fixes it, else by a dev build.

A stale hash in the bot's pull request fails the build on `--require-hashes`.

### Dev build path

For a fix that is only on the engine's nightly branch, until it reaches a
stable release:

```bash
python3 -m pip download --pre --no-deps --only-binary=:all: -d /tmp/w "yt-dlp==<nightly>"
echo "yt-dlp==<nightly> --hash=sha256:$(shasum -a 256 /tmp/w/*.whl | cut -d' ' -f1)" > engine/requirements-dev.txt
docker build --build-arg YTDLP_REQUIREMENTS=engine/requirements-dev.txt -t link-resolver:dev .
```

Then run the smoke in `link-resolver:dev` with the default `RESOLVER_ENGINE`.
CI never publishes a dev image; it goes out only on the owner's word, tagged
`dev-<date>`.

## Tests

```bash
go test -race ./... && go vet ./...
python3 -m unittest discover -s engine -p '*_test.py'   # yt-dlp of engine/requirements.txt
```
