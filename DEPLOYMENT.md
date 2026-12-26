# Deployment

## Docker Compose

The installers do all of it: see [README.md](README.md#install). Memory, backups, changing passwords and putting a proxy with https in front are in [docs/configuration.md](docs/configuration.md#docker-compose).

## Kubernetes

The chart in `deployments/helm` starts Argus, but no databases. PostgreSQL 16, ClickHouse 24.8 and Redis 7 must be there.

```bash
helm install argus deployments/helm --values my-values.yaml
```

```yaml
# my-values.yaml
publicUrl: https://argus.example.com
trustedProxies: ["10.0.0.5"]        # the addresses of your ingress
storage:
  existingSecret: argus-storage     # deployments/helm/values.yaml lists the keys it needs
  redis:
    addr: redis:6379
```

- For the SQL page, give ClickHouse the files `deployments/clickhouse/users.d/argus.xml` and `config.d/argus.xml`, the variables that `docker-compose.yml` sets for it, and no way out to the network.
- Include the volume of the api in backups. It has the keys: without them users with MFA cannot log in.
- The metrics need no login. Allow only Prometheus to reach their ports, 9091 (api) and 9092 (ingest).

The chart has been checked with `helm lint` and `helm template`, not on a cluster.

## systemd and launchd

`deployments/systemd/argus.service` and `deployments/launchd/dev.argus.xdr.plist` run `argus api`. The settings go into `/etc/argus/argus.env` (systemd) or `/etc/argus/argus.yaml`; at least PostgreSQL is required. Only the user of the service should be able to read them.

## Before others use it

- https in front, and `ARGUS_PUBLIC_URL` set: [Opening Argus to a network](docs/configuration.md#opening-argus-to-a-network)
- MFA for the admins, and more than one admin
- Backups of the volumes and of `.env`, and one restore that you have tried
- The [known gaps](docs/security.md#known-gaps)
