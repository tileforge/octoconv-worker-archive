# OctoConv archive worker

Pack uploaded files into one ZIP, or unpack one ZIP into its member files.
This process speaks Worker Protocol v2 and does not convert file bytes.

<p align="center">
  <picture>
    <source media="(max-width: 600px)" srcset="assets/readme/hero-mobile.svg">
    <img src="assets/readme/hero.svg" width="100%"
         alt="Archive worker copies invoice.yml, notes.xml, and photo.png into archive.zip without changing the bytes.">
  </picture>
</p>

[![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go)](go.mod)

[OctoConv](https://github.com/tileforge/octoconv) ·
[Worker Protocol](https://github.com/tileforge/octoconv/blob/main/docs/WORKER-PROTOCOL.md) ·
[Manifest](schema/manifest-archive-zip.json)

## What it does

| Assignment | Result |
|---|---|
| Pack | 1–32 uploaded files become one ZIP. Member bytes are stored as uploaded. |
| Unpack | One ZIP becomes 1–32 member files. Encrypted, symlink, and hostile names are refused. |

A client job uses `operation=archive` and `target=zip`. The stored result name is `out.zip`.
`POST /v1/jobs/archive` is a different core route: it streams finished job results and does not start this worker.

Capability `octoconv.archive.zip` version 1 lives in [`schema/manifest-archive-zip.json`](schema/manifest-archive-zip.json).
The published manifest is not approved. This process does not insert a `worker_identities` row and does not add a Helm object.

## How a pack runs

1. The worker dials the core over TLS 1.3 with a client certificate.
2. It downloads each source, checks the member path, and posts input-byte progress.
3. It writes one ZIP with `zip.Store` and uploads `out.zip`.

While the job is active, `progress_pct` is the share of verified source bytes, capped at 99.
The core sets 100 when the job is done. There is no file-count or ETA field.

## Run

You need **Go 1.27.3+** and an OctoConv core that already holds the approved manifest.

```bash
go build -o archive-worker ./cmd/archive-worker
```

Set all six protocol variables. `ARCHIVE_PROTOCOL_CORE_URL` must be an absolute `https` URL.
The certificate, key, CA, and manifest paths must be regular files.

```bash
export ARCHIVE_PROTOCOL_CORE_URL='https://workers.example:8443'
export ARCHIVE_PROTOCOL_CLIENT_CERT=/path/to/worker.crt
export ARCHIVE_PROTOCOL_CLIENT_KEY=/path/to/worker.key
export ARCHIVE_PROTOCOL_CLIENT_CA=/path/to/ca.crt
export ARCHIVE_PROTOCOL_WORKER_ID='<worker-uuid>'
export ARCHIVE_PROTOCOL_MANIFEST_PATH=schema/manifest-archive-zip.json
./archive-worker
```

The process refuses to start when `DATABASE_URL` or `REDIS_ADDR` is set.
`ARCHIVE_WORKER_CONCURRENCY` must be unset or `1`. Hello and pull advertise one slot, and one assignment runs at a time.

Docker:

```bash
docker build -t octoconv-worker-archive .
```

The image runs as `nobody` and starts `/usr/local/bin/archive-worker`.

## Limits

| Limit | Value |
|---|---|
| Members | 1–32 |
| Protocol file ceiling | 100 MiB |
| Scratch budget | 201 MiB |
| ZIP method on pack | `zip.Store` |

Member paths must be relative, unique, and free of `..`, backslashes, and drive prefixes.

## Development

```bash
go test ./...
```
