# CortexDB on Floo

[Floo](https://getfloo.com) runs web apps in production for agents, with
managed Postgres, secrets and environment variables, scheduled jobs, file
storage and logs, all managed through its MCP server and API. That makes it a
host for a shared CortexDB brain without a VM or a container host of your own:
your agent deploys `cortexdb-grpc`, Floo keeps it running, and other agents
reach the brain over HTTPS.

Two choices make this work, and both matter:

- **Serve the REST surface, not gRPC.** Floo exposes your app as a web app, so
  the public entry point is the HTTP listener (`CORTEXDB_HTTP_ADDR`): every
  tool is `POST /v1/tools/{name}`, `GET /v1/tools` lists them, and `/healthz`
  answers health checks. The gRPC listener stays on loopback inside the app.
  The trade-off is real: typed gRPC clients and MCP remote mode
  (`CORTEXDB_REMOTE`) cannot reach this deployment from outside, because they
  speak plaintext gRPC to a port that is not published. If your clients need
  those, use the [Docker](../docker/) or [systemd](../systemd/) deployment on
  a host you control instead.
- **Put the brain in Floo's managed Postgres, not a SQLite file.** A
  `postgres://` DSN in `CORTEXDB_PATH` moves the same brain to PostgreSQL +
  pgvector, so there is no SQLite file to keep on a persistent volume and
  nothing to lose when the app is redeployed. Exactly one `cortexdb-grpc`
  process should own the brain, as with every other deployment here.

## Deploy

Connect your agent to Floo's MCP server (Streamable HTTP; OAuth, or
`Authorization: Bearer` with your Floo API key):

```json
{
  "mcpServers": {
    "floo": {
      "type": "http",
      "url": "https://api.getfloo.com/mcp",
      "headers": { "Authorization": "Bearer ${FLOO_KEY}" }
    }
  }
}
```

Then ask the agent to create an app from this repository that:

1. builds the server binary, the same build the
   [Docker image](../docker/Dockerfile) uses:

   ```bash
   CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o cortexdb-grpc ./cmd/cortexdb-grpc
   ```

2. provisions a managed Postgres database for the app, and
3. starts the binary with the environment below, binding the HTTP listener
   to the port Floo assigns the app (`$PORT`):

   ```bash
   CORTEXDB_HTTP_ADDR="0.0.0.0:${PORT:-47823}" ./cortexdb-grpc
   ```

## Environment

Set these as Floo secrets / environment variables on the app. The token and
the database DSN are secrets; never commit either.

| Variable | Value | Notes |
| --- | --- | --- |
| `CORTEXDB_PATH` | the app's Floo Postgres DSN (`postgres://...`) | PostgreSQL + pgvector backend; no SQLite file, no volume |
| `CORTEXDB_GRPC_TOKEN` | `openssl rand -hex 32` | required: it is the entire access control, and this deployment is reachable over the internet |
| `CORTEXDB_GRPC_ADDR` | `127.0.0.1:47821` | loopback only; gRPC is plaintext and is not the public surface here |
| `CORTEXDB_HTTP_ADDR` | `0.0.0.0:$PORT` | REST + `/healthz`; set in the start command above so it follows the assigned port |

Optional, exactly as in the other deployments: `OPENAI_BASE_URL`,
`OPENAI_API_KEY`, `CORTEXDB_EMBED_MODEL` and `CORTEXDB_EMBED_DIM` turn on
vector search through an OpenAI-compatible embeddings endpoint. Without them
the brain runs in lexical mode, which is a supported path, not a broken one.

## Check it, then use it

```bash
curl -s https://<your-floo-app-hostname>/healthz
curl -s https://<your-floo-app-hostname>/v1/tools \
  -H "Authorization: Bearer $CORTEXDB_GRPC_TOKEN"

curl -s https://<your-floo-app-hostname>/v1/tools/knowledge_memory_recall \
  -H "Authorization: Bearer $CORTEXDB_GRPC_TOKEN" \
  -d '{"query": "how do I run the migration tests?", "user_id": "alice"}'
```

Use the hostname Floo assigns your app in place of `<your-floo-app-hostname>`.
A wrong or missing token is refused, as it should be: anyone holding the
token has full read and write access to the brain. For several agents, the
scoped key file (`CORTEXDB_KEY_FILE`, see
[`docs/INTEGRATION.md`](../../docs/INTEGRATION.md#keys-several-agents-on-one-brain))
works the same here, with each agent sending its own secret as the token.

## Backup and upgrade

The brain is in Postgres, so backups are `pg_dump` and whatever retention
Floo's managed Postgres provides; the `AdminService.Backup` RPC answers
`UNIMPLEMENTED` for a PostgreSQL backend, by design. Upgrading is redeploying
the app from a newer revision of this repository: the schema migrates forward
on open, and the brain survives because it was never in the app's filesystem.

Floo's own documentation is at <https://getfloo.com/docs/guides/mcp>.
