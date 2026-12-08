# Run with containers

WebFile publishes one production image. It runs as two Compose services, so the unprivileged broker and the root launcher stay as separate as they are in the [systemd installation](installation.md):

| Service | Runs as | Can reach | Purpose |
| --- | --- | --- | --- |
| `webfile` | `webfile` (UID/GID 900 in the image), no capabilities, read-only root filesystem | The network and its own state volumes. No user files. | HTTPS, sessions, preferences and the thumbnail cache. |
| `webfile-launcher` | root with only `SETUID`, `SETGID`, `CHOWN`, `FOWNER`, `DAC_OVERRIDE` and `KILL`, read-only root filesystem | No network. The mounted user files. | PAM sign-in and per-user workers that use each account's real UID, GID and groups. |

The services share sockets through a memory-backed `/run/webfile` volume. File operations still happen in a worker running as the signed-in Linux account, so Linux permissions remain the access boundary. The image contains a production build. It refuses to run without authentication, without TLS or with insecure cookies, and its entrypoint refuses to start the broker as root.

## Requirements

| Component | Requirement |
| --- | --- |
| Host | Linux on AMD64 or ARM64. |
| Container engine | Docker Engine with Compose 2.24 or later, or rootful Podman with Docker Compose. |
| Privileges | Rootful engine. Rootless Docker or Podman and user-namespace remapping are not supported, because the launcher must switch to the accounts' real UIDs. |
| TLS | A certificate and private key for WebFile's own HTTPS listener. |

## Get the deployment files

Copy the [`deploy/container`](https://github.com/ahjephson/webfile/tree/main/deploy/container) directory to the server, then create the environment file:

```bash
cd deploy/container
cp .env.example .env
```

Edit `.env`. Set `WEBFILE_IMAGE` to an exact release such as `ghcr.io/ahjephson/webfile:1.14.0`, and set `WEBFILE_PUBLIC_URL` to the address people will use. `COMPOSE_FILE` selects one accounts overlay and, optionally, Caddy.

Review `webfile.json`. It uses the container paths and enables PAM, secure cookies and TLS. Every configured root must be mounted into `webfile-launcher` at the same path. `{home}` resolves to the account's home directory inside the launcher.

## Install the TLS certificate

Place the certificate and key in `tls/`, or point `WEBFILE_TLS_CERT` and `WEBFILE_TLS_KEY` elsewhere. Compose mounts them as secrets. The broker reads the key through its group, so grant that group read access and nothing more:

```bash
sudo chown root:900 tls/webfile.key   # managed accounts: the image's webfile group
sudo chown root:webfile tls/webfile.key   # host accounts: the host's webfile group
sudo chmod 0640 tls/webfile.key
```

## Choose where accounts come from

### Host accounts

Use `compose.host-accounts.yaml` when the people using WebFile already have accounts on the Docker host. They sign in with their host passwords and work on host files with their host UID, GID and groups.

The launcher reads the host's `/etc/passwd`, `/etc/group` and `/etc/shadow`, read-only. The broker gets `/etc/passwd` and `/etc/group` only, so it never sees password hashes. Prepare the host the way the native installer does:

```bash
getent group webfile || sudo groupadd --system webfile
id webfile || sudo useradd --system --gid webfile --home-dir /var/lib/webfile --no-create-home --shell /usr/sbin/nologin webfile
sudo install -d -m 0755 /var/cache/webfile
sudo install -d -o webfile -g webfile -m 0750 /var/lib/webfile /var/cache/webfile/thumbnails
```

The overlay mounts `/home`. Add every other root to `webfile-launcher` at the same path, for example `- /srv/media:/srv/media`. If home directories are separate mounts, such as per-user datasets, use bind propagation `rslave` so the launcher sees them.

Set `WEBFILE_HOST_UID` and `WEBFILE_HOST_GID` in `.env` to the output of `id -u webfile` and `id -g webfile`. Docker starts the broker with the image's `webfile` IDs (900) unless you give the host's numeric IDs.

The account files are single-file bind mounts. Tools such as `passwd` and `useradd` replace those files, so the containers keep reading the old versions. After changing host accounts, groups or passwords, run:

```bash
docker compose restart webfile-launcher webfile
```

On SELinux-enforcing hosts, the container policy blocks reading `/etc/shadow` and home directories. Never relabel `/etc` or `/home` with `:z` or `:Z`. Use a site policy for the launcher or run it with `security_opt: ["label=disable"]` after reviewing that trade-off.

### Container-managed accounts

Use `compose.managed-accounts.yaml` for a self-contained deployment, such as a NAS or appliance. Accounts exist only in the `accounts/` directory and are resolved through `libnss-extrausers`. Their homes are under `homes/`.

```bash
mkdir -p accounts homes
docker compose up -d
docker compose exec webfile-launcher webfile-accounts add alice --uid 1001
docker compose exec webfile-launcher webfile-accounts --help
```

The helper prompts for a password and stores a yescrypt hash. It can also add groups, change supplementary groups, change passwords, lock or delete accounts and list them. `del` never removes the home directory. New sign-ins see changes immediately, because the directory is mounted rather than individual files. Running state does not:

- Locking an account or changing its password does not end existing sessions.
- A running worker keeps its old groups. After `set-groups` or `del`, run `docker compose restart webfile-launcher`.
- Sessions are tied to the username. Do not give a deleted account's name to someone else until its sessions expire (`auth.session_ttl`, 12 hours by default).

Choose UIDs and GIDs that match any data you mount. WebFile refuses accounts below `runtime.min_user_uid` (1000 by default). The password database is root-only (mode `0600`), so the read-only mount in the broker cannot read it.

### Directory services

Neither overlay covers LDAP, Active Directory or FreeIPA. With SSSD on the host, build a derived image that adds `libnss-sss` and `libpam-sss`, mount `/var/lib/sss/pipes` into both services, and add `sss` to `/etc/nsswitch.conf` and the PAM policy. The launcher has no network, so PAM modules must use a local daemon such as SSSD.

## Start WebFile

```bash
docker compose pull
docker compose up -d
docker compose ps
```

Both services report `healthy` once the launcher socket exists and the broker answers `/api/health` with its configured certificate. Open `WEBFILE_PUBLIC_URL` and sign in. If sign-in fails, read `docker compose logs webfile-launcher webfile` and check [troubleshooting](troubleshooting.md).

## Publish with Caddy

`compose.caddy.yaml` adds [Caddy](https://caddyserver.com/) for public HTTPS with automatic certificates. WebFile keeps its own TLS: Caddy re-encrypts to `https://webfile:8443` and verifies WebFile's certificate, as the [nginx example](reverse-proxy.md) does. Only Caddy publishes ports.

1. Point DNS for your hostname at the server and allow ports 80 and 443.
2. Append `:compose.caddy.yaml` to `COMPOSE_FILE`, set `WEBFILE_HOSTNAME`, and set `WEBFILE_PUBLIC_URL=https://<hostname>`.
3. Give WebFile a certificate valid for the name `webfile`, or set `WEBFILE_BACKEND_TLS_NAME`. Set `WEBFILE_BACKEND_CA` to its issuing CA. A private self-signed certificate is enough because only Caddy connects to it:

```bash
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 825 \
  -subj '/CN=webfile' -addext 'subjectAltName=DNS:webfile' \
  -keyout tls/webfile.key -out tls/webfile.crt
```

Then apply the key ownership from [Install the TLS certificate](#install-the-tls-certificate) and run `docker compose up -d`.

## Use proxy authentication

To sign in through an SSO gateway, follow the [reverse proxy guide](reverse-proxy.md#let-a-proxy-handle-authentication) with these container differences:

- Keep WebFile's TLS. Proxy mode allows plain HTTP only on a loopback listener, which another container cannot reach.
- Give the Compose network a fixed subnet and list the authenticating proxy's address or subnet in `auth.trusted_proxies`.
- Mount the proxy credential into the broker, for example as a secret, owned by `root:900` (or the host's `webfile` group) with mode `0640`.

Accounts must still exist through one of the account options above, so that workers can run as those users.

## Update or roll back

Images are published to `ghcr.io/ahjephson/webfile` for AMD64 and ARM64, tagged with the version (`1.14.0`), minor version (`1.14`), major version (`1`) and `latest`. Each release tag points at the exact image validated in CI for that commit, which also carries signed build provenance and SBOM attestations. The minor, major and `latest` tags only move forward; a patch for an older line does not take them back:

```bash
gh attestation verify oci://ghcr.io/ahjephson/webfile:1.14.0 --repo ahjephson/webfile
```

To update, change `WEBFILE_IMAGE` in `.env`, then run `docker compose pull && docker compose up -d`. To roll back, set the previous version and run the same commands. Sessions, preferences and the thumbnail cache are kept in volumes. Review the release notes for configuration changes first.

## Back up

| Data | Location |
| --- | --- |
| Configuration, TLS files and `.env` | The deployment directory. |
| Sessions and preferences | The `webfile-data` volume, or `/var/lib/webfile` with host accounts. |
| Thumbnail cache | The `webfile-thumbnails` volume, or `/var/cache/webfile/thumbnails`. It can be rebuilt. |
| Container-managed accounts | `accounts/`. It contains password hashes; protect the backup. |
| User files and task history | The mounted roots and home directories. Task history is stored in each home. |

## Operate safely

- Keep the provided `cap_drop`, `read_only`, `no-new-privileges` and `network_mode: none` settings. Do not run the broker as root or give it user data.
- Temporary elevation, when enabled through `auth.elevation_groups`, starts a root worker in the launcher container. It is limited to the launcher's capabilities and mounts.
- Live folder updates use inotify. Large trees may need a higher `fs.inotify.max_user_watches` on the host. Network filesystems fall back to polling.
- Configure log rotation in your container engine, for example with the `json-file` driver's `max-size` option.
- After renewing WebFile's certificate, restart the `webfile` service. The health check reports unhealthy while the listener still serves the old certificate.

## Build the image

Build from a source checkout:

```bash
docker build --build-arg VERSION="$(cat releases/RELEASE_VERSION)" \
  --build-arg COMMIT="$(git rev-parse HEAD)" -t webfile:local .
docker build --target test .
```

The second command runs the production-tag Go tests inside the build image. Set `WEBFILE_IMAGE=webfile:local` in `.env` to deploy your build. `scripts/validate-container.sh` repeats the CI container checks against an image.
