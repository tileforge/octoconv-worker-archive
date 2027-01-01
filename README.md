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

[Quick start](#quick-start) · [Operations](#archive-operations) · [Limits](#limits) ·
[Worker setup](docs/worker.md) · [Manifest](schema/manifest-archive-zip.json)

## Quick start

From the root of a fresh [OctoConv Standalone](https://github.com/tileforge/octoconv/blob/main/deploy/standalone/README.md) checkout, run

```sh
./octoconv install
```

Standalone starts Archive by default. Existing installations can keep
their current profiles.

**Pack two files.** In an empty directory, create two small text files.

```bash
printf 'First\n' > a.txt
printf 'Second\n' > b.txt
```

From the input directory, use Bash, curl and a
[client key](https://github.com/tileforge/octoconv/blob/main/deploy/standalone/README.md#client-access).

```bash
# Use curl 7.76 or later for --fail-with-body.
# Use a trusted host. Before entering a key, check that Core owns the
# loopback port with docker compose ps core in deploy/standalone.
# Set API_PORT to the published port if it differs from 8090.
API="http://127.0.0.1:${API_PORT:-8090}"
read -rs -p 'OctoConv API key ' OCTOCONV_API_KEY
printf 'Authorization: ApiKey %s\n' "$OCTOCONV_API_KEY" |
  curl -q --noproxy 127.0.0.1 -sS --fail-with-body "$API/v1/jobs" -H @- \
  -F operation=archive -F target=zip \
  -F file=@a.txt -F file=@b.txt
```

Enter the `job_id` from the response to [check the job](https://github.com/tileforge/octoconv/blob/main/docs/API.md).

```bash
read -r -p 'Job ID ' JOB_ID
printf 'Authorization: ApiKey %s\n' "$OCTOCONV_API_KEY" |
  curl -q --noproxy 127.0.0.1 -sS --fail-with-body "$API/v1/jobs/$JOB_ID" -H @-
```

Repeat the status request while the job is `queued` or `active`. If it
fails, check `error_code`. When the status is `done`, open `download_url`
to get `out.zip`. Both files retain their original names and contents.
Verify signed downloads with the [installation CA](https://github.com/tileforge/octoconv/blob/main/deploy/standalone/README.md#client-access). Send the API key only to Core.

On a disposable stack, run `bash smoke.sh` from `deploy/standalone` to
test the full flow. The script creates a temporary client, packs two text
files, downloads the ZIP, verifies both members and revokes the client key.
The client and job remain in history.

## Archive operations

The public `archive` operation only packs files. If you upload a ZIP to
this operation, the ZIP becomes a member of the new archive. Core handles
extraction internally for supported `convert`, `render`, `sanitize` and
`storyboard` jobs with a ZIP input and an explicit `source` format.

The total input limit is 100 MiB. If you omit `path`, Core stores each
file at the ZIP root using its original filename.

| Task | Behavior |
|---|---|
| Pack uploaded files | `POST /v1/jobs` with `operation=archive` and `target=zip` produces `out.zip` |
| Extract members (internal) | Core sends one ZIP and receives 1–32 primary outputs in the selected pair's source format |
| Download previous results | `POST /v1/jobs/archive` streams completed results directly from Core |

The packing path uses `zip.Store`. Progress tracks verified input bytes
up to 99%. Core sets 100% when it marks the job done. Extraction rejects
encrypted entries, symlinks and unsafe member paths.

The public catalog lists only `files → zip` for `octoconv.archive.zip`.
The [version 1 manifest](schema/manifest-archive-zip.json) covers two modes.
Pack assignments use `paths`, one path per source ordinal, and produce
one ZIP. Internal unpack assignments use `archive_extraction` with `phase`
set to `unpack` and produce 1–32 files. Core schedules a separate assignment
for each member and a final pack assignment for the results.

Including the manifest in this repository does not grant approval. Core
must approve the exact manifest bytes for each worker identity.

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

## License

This repository does not specify a project license.
