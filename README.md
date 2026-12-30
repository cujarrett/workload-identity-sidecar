<p align="center">
  <img src=".github/logo.png" alt="workload-identity-sidecar logo" width="400">
</p>

<h1 align="center">workload-identity-sidecar</h1>

A sidecar container that trades a pod's identity for short-lived cloud credentials. No password or long-lived key is involved. The [Api](https://github.com/cujarrett/homelab/tree/main/platform/api) composition adds it to pods that need AWS, Entra or a secret.

## How it works

SPIRE gives every pod a short-lived signed token, called a JWT-SVID. It proves which pod is running. Each cloud trusts SPIRE's signing keys, so the sidecar can trade that token for real credentials.

The sidecar is one Go binary. It gets tokens from the local SPIRE agent over the Workload API socket.

The sidecar runs up to four loops. Each env var below turns one on. A pod can use any mix of them.

| Loop | Turned on by | What the app gets |
|---|---|---|
| AWS | `AWS_BINDINGS` or `KEY_BINDINGS` | An AWS credentials file |
| Entra | `ENTRA_FEDERATED_TOKEN_FILE` | A token file the Azure SDK trades itself |
| Secrets | `SECRET_BINDINGS` | A secret's value, one file per property |
| Postgres | `POSTGRES_BINDING` | An AWS database on `127.0.0.1:5432`, already signed in |

## AWS

The sidecar writes temporary AWS credentials to a shared file.

- **Token:** it asks the local SPIRE agent for a token with the audience `sts.amazonaws.com`. Nothing leaves the cluster yet.
- **Trade:** it sends the token to AWS STS (`AssumeRoleWithWebIdentity`), once per binding.
- **Write:** it writes the credentials to `CREDS_FILE`, one named profile per binding.
- **Refresh:** every 50 minutes. The credentials last 1 hour.
- **Failure:** it keeps the old file and retries in 30 seconds. Before the first file exists, it retries every 2 seconds.

The STS call needs no signing, because the token is the proof.

### In-cluster services

Some services in the cluster speak an AWS API and issue their own keys, such as an S3 server. `KEY_BINDINGS` puts their keys in the same credentials file, so app code stays the same.

- **Read:** it reads `access-key-id`, `secret-access-key` and `endpoint` from each folder.
- **Write:** it adds a profile to `CREDS_FILE`. The endpoint goes in a file named `config` in the same folder, which the app finds through `AWS_CONFIG_FILE`.

## Entra

The sidecar keeps a fresh SPIRE token in a file. The app's Azure SDK trades it with Entra itself, the same way Azure Kubernetes Service works.

- **Token:** it asks SPIRE for a token with the audience `api://AzureADTokenExchange`.
- **Write:** it writes the token as-is to `ENTRA_FEDERATED_TOKEN_FILE`.
- **Refresh:** every 240 seconds. SPIRE tokens last 5 minutes.

The app's SDK reads `AZURE_CLIENT_ID`, `AZURE_TENANT_ID` and `AZURE_FEDERATED_TOKEN_FILE`. The Api composition sets all three. The sidecar never sees the access token.

## Secrets

The sidecar fetches a secret's value and writes it as files.

- **Read:** it reads `role-arn`, `secret-id` and `region` from each binding directory.
- **Trade:** it trades its own SPIRE token for AWS credentials, one role per binding.
- **Write:** it calls `GetSecretValue` and writes each property as its own file. It writes a `ready` file last.
- **Refresh:** every 15 minutes, so a rotated value arrives without a restart.
- **Failure:** it keeps the old files and retries in 30 seconds.

A secret with no value yet has nothing to write, so the fetcher waits. It writes every property the value has. The app checks that the ones it needs are there.

The pod's startup probe runs `workload-identity-sidecar ready <file>...`. It passes once every named `ready` file exists, so the app never starts against an empty `/secrets` directory.

## Postgres

The sidecar listens on `127.0.0.1:5432` and passes each connection to an AWS RDS database. The app uses the same code and binding keys as it does for the in-cluster database. RDS has no sign-in proxy of its own that works outside AWS, so this one is built in.

- **App side:** no password and no TLS. The traffic stays inside the pod.
- **Check:** it verifies the server's certificate against the roots in the binding before it sends anything.
- **Sign-in:** it trades the pod's SPIRE token for AWS credentials, then makes a 15-minute database token for each new connection.
- **After that:** it copies bytes. An open connection outlives its token.
- **Failure:** the app gets a normal Postgres error that holds the reason.

The database user needs the `rds_iam` role. RDS refuses a token without it.

## Environment variables

| Variable | Description |
|---|---|
| `AWS_BINDINGS` | Comma-separated `mountPath:profile` pairs, such as `/bindings/nosql:nosql`. Turns on the AWS loop. |
| `KEY_BINDINGS` | Comma-separated `mountPath:profile` pairs for in-cluster services, such as `/keys/files:files`. Turns on the AWS loop. |
| `CREDS_FILE` | Where the AWS credentials file goes, such as `/aws-credentials/credentials`. |
| `STS_AUDIENCE` | Token audience for AWS, default `sts.amazonaws.com`. It must match a client ID on the AWS identity provider. |
| `STS_ENDPOINT` | STS endpoint, default `https://sts.us-east-1.amazonaws.com`. The mesh only allows this regional host. |
| `ENTRA_FEDERATED_TOKEN_FILE` | Where the Entra token file goes, such as `/entra-identity/token`. Turns on the Entra loop. |
| `ENTRA_AUDIENCE` | Token audience for Entra, default `api://AzureADTokenExchange`. Microsoft sets this value. |
| `ENTRA_REFRESH_INTERVAL` | Seconds between Entra token refreshes, default `240`. |
| `SECRET_BINDINGS` | Comma-separated `bindingDir:outputDir` pairs, such as `/bindings/managed-secret-orders:/secrets/orders`. The binding is read-only, so the value needs a second, writable path. Turns on the Secrets loop. |
| `POSTGRES_BINDING` | Folder of the database binding, such as `/bindings/sql`. Turns on the Postgres loop. |
| `SPIFFE_SOCKET` | SPIRE socket path, default `/var/run/secrets/spiffe.io/api.sock`. |

## Volumes expected

| Mount | Contents |
|---|---|
| `/var/run/secrets/spiffe.io/` | The SPIRE socket, `api.sock`, from the SPIFFE CSI driver. |
| Each AWS binding `mountPath` | `role-arn`, from the binding Secret. |
| Each `KEY_BINDINGS` `mountPath` | `access-key-id`, `secret-access-key` and `endpoint`. |
| `POSTGRES_BINDING` folder | `role-arn`, `username`, `certificates` and `endpoint` (`host:port` of the real database). |
| Folder of `CREDS_FILE` | A writable emptyDir shared with the app. |
| Folder of `ENTRA_FEDERATED_TOKEN_FILE` | A writable emptyDir shared with the app. |
| Each `SECRET_BINDINGS` binding folder | `role-arn`, `secret-id` and `region`, from the binding Secret, read-only. |
| Each `SECRET_BINDINGS` output folder | A writable emptyDir shared with the app. Holds one file per property. |

## Credentials file format

```ini
[object-storage]
aws_access_key_id = REDACTED
aws_secret_access_key = REDACTED
aws_session_token = REDACTED

[nosql]
aws_access_key_id = REDACTED
aws_secret_access_key = REDACTED
aws_session_token = REDACTED
```

The app finds this file through `AWS_SHARED_CREDENTIALS_FILE`. It picks a profile with `AWS_PROFILE_<BINDING>`. The Api composition sets both.

## Image

```
ghcr.io/cujarrett/workload-identity-sidecar:main
```

CI builds it on every push to `main`. ARM64 only, for the Raspberry Pi 5 nodes.
