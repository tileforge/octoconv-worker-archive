# Run the Archive worker

[Overview](../README.md) · [Standalone](https://github.com/tileforge/octoconv/blob/main/deploy/standalone/README.md) · [Remote enrollment](https://github.com/tileforge/octoconv/blob/main/deploy/standalone/REMOTE.md)

Standalone provisions `octoconv.archive.zip` version 1 automatically.
For a separate instance, enable the remote role `archive` on the Core
host. Follow the [enrollment guide](https://github.com/tileforge/octoconv/blob/main/deploy/standalone/REMOTE.md)
with `octoconv worker token create --type archive` on the issuer. Use
a separate invitation for each replica and verify the CA fingerprint.
For the remote launcher use `remote ARCHIVE /usr/local/bin/archive-worker`.

## Pack two files

Use local copies named `invoice.yml` and `notes.xml`.

From the input directory, submit the job with Bash and curl. Use a client
key from [Standalone](https://github.com/tileforge/octoconv/blob/main/deploy/standalone/README.md#client-access).

```bash
API=http://127.0.0.1:8090
read -rs -p 'OctoConv API key ' OCTOCONV_API_KEY
printf 'Authorization: ApiKey %s\n' "$OCTOCONV_API_KEY" |
  curl -q --noproxy 127.0.0.1 -fsS "$API/v1/jobs" -H @- \
  -F operation=archive -F target=zip \
  -F file=@invoice.yml -F file=@notes.xml
```

Use the returned `job_id` to [check the job](https://github.com/tileforge/octoconv/blob/main/docs/API.md) with the same key.


## Build a container

Run the build from the root of the `octoconv-worker-archive` checkout.

```bash
docker build -t octoconv-worker-archive .
```

The image runs as `nobody` and starts `/usr/local/bin/archive-worker`.

## Manual configuration

Run the commands below from the `octoconv-worker-archive` root with Go 1.27.3 or later.
Use one approved worker UUID and one matching manifest per process.
Mount credentials read-only. The certificate's worker UUID must match
the approved identity, and the manifest must match the approved bytes.

```bash
go build -o ./bin/archive-worker ./cmd/archive-worker
export ARCHIVE_PROTOCOL_CORE_URL='https://workers.example.org:8443'
export ARCHIVE_PROTOCOL_CLIENT_CERT=/identity/public.crt
export ARCHIVE_PROTOCOL_CLIENT_KEY=/identity/private.key
export ARCHIVE_PROTOCOL_CLIENT_CA=/identity/ca.crt
export ARCHIVE_PROTOCOL_WORKER_ID="$(cat /identity/worker.id)"
export ARCHIVE_PROTOCOL_MANIFEST_PATH=schema/manifest-archive-zip.json
./bin/archive-worker
```

Replace the example Core hostname with your installation's DNS name.
Leave `ARCHIVE_WORKER_CONCURRENCY` unset or set it to `1`.
The worker refuses to start with `DATABASE_URL` or `REDIS_ADDR` set.
It pulls one job at a time over [Worker Protocol v2](https://github.com/tileforge/octoconv/blob/main/docs/WORKER-PROTOCOL.md).
The route prefix remains `/worker/v1/`.
