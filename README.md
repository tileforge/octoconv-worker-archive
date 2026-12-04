# octoconv-worker-archive

Archive worker for OctoConv. One process serves one unapproved manifest over Worker Protocol v2.

The process reads `ARCHIVE_PROTOCOL_CORE_URL`, `ARCHIVE_PROTOCOL_CLIENT_CERT`, `ARCHIVE_PROTOCOL_CLIENT_KEY`, `ARCHIVE_PROTOCOL_CLIENT_CA`, `ARCHIVE_PROTOCOL_WORKER_ID`, and `ARCHIVE_PROTOCOL_MANIFEST_PATH`. It refuses to start when `DATABASE_URL` or `REDIS_ADDR` is set. `ARCHIVE_WORKER_CONCURRENCY` must be unset or `1`. Hello and pull advertise one slot, and one pack runs at a time.

`schema/manifest-archive-zip.json` is capability `octoconv.archive.zip`. The manifest is not approved. This process does not insert it into `worker_identities` and does not add a Helm object.

A packaging assignment copies uploaded bytes into one ZIP. It does not convert those bytes, and it does not unpack an uploaded archive. An extraction assignment unpacks the ZIP, asks the core for one pair claim per entry, and packs those results into one ZIP.
