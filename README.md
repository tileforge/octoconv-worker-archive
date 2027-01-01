# 🐙 OctoConv Archive Worker

Pack up to 32 files into a ZIP archive. The worker stores the original
bytes of each member and reports progress as the job runs.

<p align="center">
  <picture>
    <source media="(max-width: 600px)" srcset="assets/readme/hero-mobile.svg">
    <img src="assets/readme/hero.svg" width="100%"
         alt="Archive worker copies invoice.yml, notes.xml, and photo.png into archive.zip without changing the bytes.">
  </picture>
</p>

[Quick start](#quick-start) · [Limits](#limits) · [Worker setup](docs/worker.md) · [Manifest](schema/manifest-archive-zip.json)

## Quick start

The [Standalone installation](https://github.com/tileforge/octoconv/blob/main/deploy/standalone/README.md) starts the archive worker by
default. From the OctoConv Core checkout, run this on a disposable stack.

```bash
cd deploy/standalone
docker compose up -d
bash smoke.sh
```

The script creates a temporary client, packs two text files, verifies
both ZIP members and revokes the client key. The test job remains in history.

## Archive operations

| Task | Behavior |
|---|---|
| Pack uploaded files | `POST /v1/jobs` with `operation=archive` and `target=zip` produces `out.zip` |
| Extract members (internal) | Core sends one ZIP and receives 1–32 primary outputs in the selected pair's source format |
| Download previous results | `POST /v1/jobs/archive` streams completed results directly from Core |

The packing path uses `zip.Store`. Progress tracks verified input bytes
up to 99%. Core sets 100% when it marks the job done. Extraction rejects
encrypted entries, symlinks and unsafe member paths.

The public catalog lists only `files → zip` for `octoconv.archive.zip`.
Pack assignments use only `paths`, one path per source ordinal, and produce
exactly one ZIP. Internal unpack assignments use `archive_extraction` with
`phase` set to `unpack`. Core schedules a separate assignment for each
member and a final pack assignment for the results.

The proposed [manifest](schema/manifest-archive-zip.json) covers both
modes with a single 1–32 output range. It remains unapproved.

## Limits

| Limit | Value |
|---|---|
| Members | 1–32 |
| Protocol file ceiling | 100 MiB |
| Scratch budget | 201 MiB |
| ZIP method on pack | `zip.Store` |

Member paths must be relative, unique, and free of `..`, backslashes, and drive prefixes.

## Run a worker

See [setup and manual configuration](docs/worker.md) for the standalone
binary and [remote enrollment](https://github.com/tileforge/octoconv/blob/main/deploy/standalone/REMOTE.md) for another host. The remote
role is `archive`. The worker speaks [Worker Protocol v2](https://github.com/tileforge/octoconv/blob/main/docs/WORKER-PROTOCOL.md).

<details>
<summary>Manual configuration outside Standalone</summary>

A manifest is not approved merely by placing it on the worker. Register
its exact bytes in Core. Standalone handles this step during setup.

| Setting | Value |
|---|---|
| `ARCHIVE_PROTOCOL_CORE_URL` | Core's HTTPS worker endpoint |
| `ARCHIVE_PROTOCOL_WORKER_ID` | Registered worker UUID |
| `ARCHIVE_PROTOCOL_CLIENT_CERT` | Client certificate file |
| `ARCHIVE_PROTOCOL_CLIENT_KEY` | Private key file |
| `ARCHIVE_PROTOCOL_CLIENT_CA` | Installation CA certificate file |
| `ARCHIVE_PROTOCOL_MANIFEST_PATH` | Approved ZIP manifest file |

Leave `ARCHIVE_WORKER_CONCURRENCY` unset or set it to `1`. The process
refuses to start if `DATABASE_URL` or `REDIS_ADDR` is set.

</details>

## Optional resource metrics

Set `OCTOCONV_WORKER_METRICS=1` inside a dedicated container with a private
cgroup v2 namespace to report CPU usage, memory and process uptime to Core.
100% CPU represents one logical CPU. Set `OCTOCONV_WORKER_VERSION` to an
optional build identifier. Unsupported counters are omitted. By default
the worker sends the original protocol v2 heartbeat.

## Development

From the repository root with [mise](https://mise.jdx.dev/), run

```sh
mise install
mise run build
mise run lint
mise run test
```

The worker binary goes into `bin/`. The tasks use Go's existing build,
vet and test commands.

Without mise, use Go 1.27.3 or later.

```bash
go build ./...
go vet ./...
go test ./...
```
