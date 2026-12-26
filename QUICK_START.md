# Quick start

1. Install and start Argus. This needs Docker Engine 28 or later:

   ```bash
   ./install.sh --local      # Windows: .\install.ps1 -Local
   ```

2. Get the setup code, and create the admin at `http://localhost:8080/setup`:

   ```bash
   docker compose logs argus-server | grep setup_code | tail -n 1
   ```

3. Send signals with the API key that setup shows: [docs/getting-started.md](docs/getting-started.md#step-3--send-a-signal).

To send test signals for all 10 layers and check that they arrive (needs `jq`):

```bash
bash argus-e2e-validate.sh --skip-llm
```

To send those of a real model, see [test_harness/QWEN_E2E_SETUP.md](test_harness/QWEN_E2E_SETUP.md).

| For | See |
|---|---|
| Settings, passwords, memory, opening Argus to a network | [docs/configuration.md](docs/configuration.md) |
| Roles, upgrading, known gaps | [docs/security.md](docs/security.md) |
| Running it without Compose | [DEPLOYMENT.md](DEPLOYMENT.md) |
| How it works | [docs/architecture.md](docs/architecture.md) |
