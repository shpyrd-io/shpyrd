# Shared cloud object storage

Configure the gateway once for the platform. Terraform creates one physical
bucket and its scoped provider credential; no bucket or IAM user is created
when a project enables backups. `ObjectBucket` remains the project API.

```sh
shpyrd cluster init --profile oci \
  --object-storage-credentials-file ./shpyrd-objects.env
```

For OCI, `contrib/oci/terraform/backups` produces the file. For AWS use
`contrib/aws/terraform/object-storage`. Apply these independent states before
installing the cluster, so replacing the cluster does not destroy the data.
The file contains `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`,
`SHPYRD_GATEWAY_BUCKET`, `SHPYRD_GATEWAY_REGION`, and optionally
`SHPYRD_GATEWAY_ENDPOINT` (required for OCI, omitted for AWS).
Keep the generated files and Terraform state private.

With `SHPYRD_GATEWAY_BUCKET` configured, the installer directs every managed
object consumer without a bucket of its own (see below) to
`http://object-storage.shpyrd-system.svc:3900`:

| Consumer | Logical bucket | Provider object prefix |
| --- | --- | --- |
| Registry, build cache, registry GC | `registry` | `buckets/registry/docker/` |
| Uploaded sources | `sources` | `buckets/sources/sources/` |
| Encrypted platform archives | `platform-backups` | `buckets/platform-backups/platform/` |
| ObjectBucket / Postgres backups | ObjectBucket's bucket name | `buckets/<logical-bucket>/` |

The registry uses its S3 driver without a data PVC or mount; redirects to
the private backend are disabled. Sources use temporary staging (`emptyDir`)
while hashing uploads, then store the archive through the gateway. Their
existing 512 MiB upload limit is independent of the S3 gateway's object size.
A signed URL authorizes reading one immutable source archive: the SHA alone
is insufficient. Treat the complete URL as a credential. Builds and exports
carry that capability; restore reuploads archives and assigns fresh URLs.

Only `object-gateway-backend` holds the provider credential. Registry,
source server and backup jobs have separate logical bucket credentials.
Project Secrets contain only their own bucket credentials. A project's logical
bucket name is `shpyrd-` plus the first 56 hex characters of SHA-256 over
`<namespace>/<ObjectBucket name>`, preventing ambiguous concatenations and
names longer than S3 permits. The separate
admin listener requires the platform bearer token and is restricted by
NetworkPolicy to the platform namespace. The gateway never grants consumers
provider bucket creation, IAM, public ACLs or cross-bucket copies.

## Service and limits

`shpyrd-server object-gateway` runs two stateless replicas (one on OCI, see
below); no PVC or database is required during bootstrap. VersityGW v1.8.0
handles S3 signatures, streaming and multipart; the shpyrd backend explicitly
maps supported object operations to isolated prefixes. Unsupported operations
return S3 errors.

Descriptors and random consumer secrets live under
`__shpyrd_gateway/buckets/`. Conditional writes prevent concurrent
provisioners from overwriting credentials. The backend must implement S3
`If-Match` and `If-None-Match` conditional PUT semantics. Installation and
gateway startup verify these conditions against a disposable probe object
and fail if the provider ignores them, with the one exception below. Keep
this metadata when migrating or recovering the physical bucket. Credential
reads are uncached, so revocation applies to the next authenticated request;
already in-flight requests may finish. This costs metadata reads per request
and must be included in provider latency and request-cost estimates.

OCI Object Storage's S3 compatibility honours `If-None-Match` but ignores
`If-Match`: creating a descriptor is atomic there, updating one is not. On
that provider the gateway runs in single-writer mode
(`SHPYRD_GATEWAY_SINGLE_WRITER=true`, set by the `oci` profile): the
preflight accepts the provider and the process logs that it did, and every
update of a descriptor runs under an in-process lock, which gives what the
conditional update would have. The consequence is one gateway pod on OCI
(`SHPYRD_GATEWAY_REPLICAS=1`; its disruption budget lets that pod move during
a drain, so the gateway is briefly unavailable while it comes back on another
node) until descriptors move to a store with conditional updates; the storage,
databases and durability plan tracks that follow-up. Without the setting the
preflight fails on such a provider and the message names the setting.

The S3 listener caps simultaneous requests at 128 per replica. Streaming
avoids buffering a complete object; aggregate resource usage still depends
on concurrent transfers. Retention scans run hourly with bounded memory,
without one provider lifecycle rule per project. Logical versioning is
explicitly rejected. Configure provider lifecycle to abort incomplete
multipart uploads after seven days (included in the AWS Terraform module).
Do not expire registry or source objects based on age: active deployments
can refer to old data. Registry GC handles registry objects.

Usage is measured by paginated object listings. The registry caches its
measurement for ten minutes; per-project reconciliation only lists that
project's prefix. The global Storage view lists all consumer data, which
can take longer on very large installations. Object count and request
volume remain separate scale tests from a large-file throughput test.

## Existing installations

Activation is explicit; old `SHPYRD_REGISTRY_*` settings alone do not switch
the platform to the gateway. The installer neither moves data nor deletes
old claims or buckets. Before activating the gateway:

1. Pause new deploys and backup jobs for the migration window.
2. Copy registry objects into `buckets/registry/`, sources into
   `buckets/sources/sources/`, and each Garage bucket's contents into
   `buckets/<logical-bucket>/` using the namespace/name hash defined above. Preserve object keys. Copy existing platform
   archives into `buckets/platform-backups/platform/`.
3. Verify counts and SHA-256 checksums by reading back the copied files.
   Keep the original buckets and volumes until restore has been checked.
4. Install with the gateway credential file. ObjectBucket reconciliation
   replaces Garage credentials with gateway-scoped credentials. The first upgrade signs existing App source URLs before starting the
   new server. New platform restores automatically assign fresh source URLs.
5. Verify image pull/push and GC, an application build, a database backup
   and restore, and a platform backup/export. Resume writes.
6. Remove orphan `registry-data`, `shpyrd-data` and `object-storage-data`
   claims only after confirming no workload references them and the migrated
   data is complete. Existing deployments are never deleted automatically.

Local profiles without a gateway keep filesystem sources/registry and
Garage. The legacy direct-S3 registry/source settings remain available for
staged migration, including `SHPYRD_SOURCES_BUCKET=` to keep sources on disk.

The registry and the platform backups may stay direct while the gateway is
on. When `--registry-credentials-file` (or explicit `SHPYRD_REGISTRY_BUCKET`,
`SHPYRD_REGISTRY_ENDPOINT` and `SHPYRD_REGISTRY_REGION`) names a provider
bucket, the installer leaves those settings as given: the registry keeps
writing to that bucket with its own credential, so image pulls and pushes
never depend on the gateway, and no `registry` logical bucket is created.
Likewise an explicit `--backup-target` (`SHPYRD_BACKUP_TARGET`, with
`--backup-credentials-file`) keeps the platform archives on their own bucket.
Sources and every `ObjectBucket` always move to the gateway. To route the
registry or the backups through the gateway on a later run, copy their data
as described above and install without the explicit settings.

## Disaster recovery without the gateway

Platform backups hold project definitions, configuration, sources, accounts
and teams. Database contents and volume files require their own backups.
The gateway is storage infrastructure shared by these independent flows.

If the cluster is gone, use the provider endpoint/region and the operator's
provider credential to read the encrypted archives directly:
`s3://<physical-bucket>/buckets/platform-backups/platform`. Keep the platform
backup passphrase outside the cluster. Reinstall with the same physical
bucket to recover logical credentials, then run `shpyrd cluster restore`.
Project database backups remain under their logical prefix and can likewise
be reached by the operator during recovery. Do not give this provider
credential to a project.

## Reproducible large-file test

See `pkg/objectgateway/integration_test.go`. Against an isolated local S3
server with the test-only credentials named there:

```sh
go build -o /tmp/shpyrd-gateway-test-server ./cmd/shpyrd-server
SHPYRD_GATEWAY_TEST_ENDPOINT=http://127.0.0.1:19300 \
SHPYRD_GATEWAY_TEST_BINARY=/tmp/shpyrd-gateway-test-server \
SHPYRD_GATEWAY_TEST_LARGE=1 \
go test ./pkg/objectgateway -run TestGatewayIntegration -count=1 -v -timeout=20m
```

The test creates and cleans its own bucket, runs the gateway in a separate
process, checks cross-consumer denial, pagination, copy, multipart and key
revocation, then uploads/downloads 1.125 GiB via direct S3, gateway single PUT
and gateway multipart, followed by two simultaneous multipart transfers of
the same size. It verifies every byte with SHA-256 and samples the gateway
process's RSS independently of the client and storage backend. See the
[measured local results](object-gateway-benchmark.md) and their limitations.

## Buckets for apps (storage plan step 5)

The gateway serves two listeners from one process. Port 3900 is the
platform's own consumers' (registry, sources, platform backups, a
database's backups), signing with `garage` as before. Port 3901 is the
projects' buckets' (`ObjectBucket` resources with the project label and
without `shpyrd.io/postgres`): it signs with `us-east-1`, limits each
logical bucket to `SHPYRD_GATEWAY_BUCKET_RATE` requests a second (1000
unless set, a backstop against a runaway client; `SlowDown` with
`Retry-After` past it), and is the one the public door reaches.
The bucket controller hands a project's bucket the 3901 endpoint and the
`us-east-1` region, and `AWS_PUBLIC_ENDPOINT_URL` when the cluster has a
door.

**The door** is the `object-gateway-door` component, rendered when
`SHPYRD_BUCKETS_HOST` is set (`buckets.<SHPYRD_DOMAIN>` by default on a
cluster with the gateway; name another host in the vars file to choose,
outside the domain it gets the cluster issuer): a Certificate and an
Ingress on the platform's front door to port 3901, bodies streamed
unbuffered up to 5 GB. Presigned addresses are signed against that host;
a public bucket (`spec.public`) answers a bucket policy allowing
`GetObject` to anyone and nothing else; CORS is the consumer's own
(`PutBucketCors`), kept on the descriptor. Bucket policies, ACL writes,
website hosting, object lock and versioning stay refused.

**The cap and the counter.** `spec.maxBytes` (the plan's cap per bucket
when the API fills it in) lands on the descriptor as `MaxBytes`. The
descriptor also counts: every data operation adds its bytes and objects
to the replica's pending delta, a flush a minute applies the deltas as
increments onto the re-read record (two replicas' flushes add up; on OCI
the single writer serialises them), and the hourly sweep lists each
bucket, makes the listing the counter (`MeasuredAt`), applies retention
and aborts multipart uploads older than seven days. `PutObject`,
`UploadPart`, `CopyObject` and `UploadPartCopy` refuse what would pass
the cap before a byte reaches the provider, with the sentence the SDK
shows; a delete counts its object out at once; an overwrite counts as new
bytes until the sweep measures. The admin route `GET /v1/usage?bucket=`
answers from the counter once a bucket is measured (a new bucket is; an
older descriptor or an alias after its first sweep). An alias
(`spec.alias`, set by a project restore into another namespace, never by
hand) serves another logical bucket's prefix: only one of a project of
the same workspace (shpyrd-spec-009), which the API checks before the
restore and the controller before the gateway is asked. Deleting an
aliased bucket takes only its key.

**Metrics** are on the admin port at `/metrics` (a ServiceMonitor
scrapes them; the NetworkPolicy lets the monitoring namespace in):
`shpyrd_gateway_requests_total{listener,method,status}`,
`shpyrd_gateway_request_duration_seconds`,
`shpyrd_gateway_provider_request_duration_seconds{operation}`,
`shpyrd_gateway_provider_errors_total`, `shpyrd_gateway_cap_refusals_total`,
`shpyrd_gateway_slowdowns_total`, `shpyrd_gateway_stale_uploads_aborted_total`.
Three alerts read them (`ObjectGatewayDown`, `ObjectGatewayErrors`,
`ObjectGatewayProviderSlow`). Nothing is labelled by bucket.

**Soft delete** comes from the provider, not the gateway: versioning on
the provider bucket with a seven-day lifecycle for noncurrent versions
(the Terraform of `contrib/oci/terraform/backups`), so an overwrite or a
delete through the gateway has a week of undo at the cost of a week of
deleted bytes.
