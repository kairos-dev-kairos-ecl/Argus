# Security

What protects Argus, what an upgrade changes, and what is not solved yet. The settings are in [configuration.md](configuration.md), the design in [architecture.md](architecture.md#auth-stack).

## Who can do what

| Role | Can |
|---|---|
| viewer | See signals, traces, rules, alerts and incidents |
| analyst | The same, acknowledge alerts, acknowledge and resolve incidents, use the SQL page, and create API keys for apps |
| admin | Everything, also users, apps and the audit log |

Only admins can list the apps. An analyst needs to know the ID of an app to create a key for it.

Without a login, a server answers only `/health`, the dashboard files, the setup and login pages, and accepting an invite. Metrics are on another port that is closed to other computers by default.

API keys send or read the signals of one app: see [API keys](configuration.md#api-keys). The first key of an app belongs to the admin who created the app, and stops working when that admin is removed. So **rotate the keys of the apps before you remove an admin**.

## If somebody cannot log in

```bash
docker compose exec argus-server argus users reset-password user@example.com
docker compose exec argus-server argus users reset-mfa user@example.com
```

Both end all sessions of that user. API keys keep working after a new password: revoke those that somebody else may have.

## Upgrading from 1.0.0

- **All API keys and logins end.** Create new keys; each is for one app now.
- Reading signals needs a login, or a key with the scope `signals:read`.
- The `app_id` in signals must be that of the key. Leave it out, and the server fills it in.
- Compose needs a `.env`. The installer writes it. The PostgreSQL password of 1.0.0 was `argus`: put that into `.env` as `POSTGRES_PASSWORD` to keep the data, and change it afterwards.
- `/metrics` moved to a port of its own.
- The server does not start without PostgreSQL.
- Database migration 024 stops if two accounts have the same email address in different letter case. The error has the SQL to find them. Change one, then set the migration version back as the error says, and start again.

Back up the volumes before you upgrade: see [Docker Compose](configuration.md#docker-compose).

## Known gaps

- **Detection rules** cannot be created or shown in the dashboard of a new installation. The built-in rules work.
- Alerts can be acknowledged but not resolved.
- The audit log does not show the email address of who did something, and its filters have no effect.
- One app can fill the queue for signals, and so delay those of others.

## Reporting a problem

Email `security@argusxdr.io`. Please do not open a public issue.
