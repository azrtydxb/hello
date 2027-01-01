# One small instance

For a home or a small office, Hello runs as six containers that share one
network namespace (a pod), with no Kamailio, no replicas and no Sentinel. This
is how the app catalogue of Kuvryn Guard installs it. For high availability,
see [kubernetes.md](kubernetes.md) and [ha.md](ha.md).

| Container       | Image                                                | Listens on                                                 |
| --------------- | ---------------------------------------------------- | ---------------------------------------------------------- |
| `hello-ui`      | `ghcr.io/azrtydxb/hello-ui`                          | TCP 8080, the console                                      |
| `hello-control` | `ghcr.io/azrtydxb/hello-control`                     | TCP 8081, behind the console                               |
| `hello-sip`     | `ghcr.io/azrtydxb/hello-sip`                         | UDP 5060 for phones, the RTP range, TCP 8082 for readiness |
| PostgreSQL 18   | `docker.io/library/postgres`                         | 127.0.0.1:5432                                             |
| Valkey 9        | `docker.io/valkey/valkey`                            | 127.0.0.1:6379                                             |
| Object store    | any with the S3 protocol, such as SeaweedFS or MinIO | 127.0.0.1                                                  |

Phones need UDP 5060 and the RTP range, browsers TCP 8080. Publish nothing else.

## Settings that differ

- `HELLO_MIGRATE_ON_START=true` on `hello-control`: there is no separate
  migration step, so `serve` waits for the database and applies what is
  pending. An update is a newer image with the same data. Going back to an
  older image does not undo migrations, so make a backup first
  ([backup.md](backup.md)).
- `HELLO_SIP_ADVERTISED_ADDR` and `HELLO_MEDIA_ANCHOR_HOST` are the address
  phones use, also when a firewall forwards the ports to the container. The
  first has the port too, such as `192.168.1.5:5060`.
- `HELLO_SIP_REGISTER_MAX_EXPIRES=90s` behind a firewall that forwards the
  ports: a phone then registers often enough to keep its UDP connection open, so
  calls reach it although the container may not open connections to phones.
- `HELLO_RTP_PORT_MIN` and `HELLO_RTP_PORT_MAX` set the forwarded range. A call
  takes two ports.
- `HELLO_CONTROL_UPSTREAM=http://127.0.0.1:8081` on `hello-ui`.

## What this does not have

Without Kamailio, phones register over UDP only: no SIP over TLS or TCP, and no
softphone in the browser. Automatic provisioning needs an https address, see
[provisioning.md](provisioning.md).

## Released images

Pushing a tag such as `v1.2.3` runs `.github/workflows/release.yml`. It builds
`hello-control`, `hello-sip` and `hello-ui` for amd64 and arm64 and publishes them to
`ghcr.io/azrtydxb/<image>:1.2.3`. All three always have the same version, and a tag is
never moved. They need no account to pull. The images of every commit on `main` stay on
Kuvryn Ant, for kw.
