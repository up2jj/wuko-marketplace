# Wuko WebDAV plugin

`webdav.serve` shares a directory from the host running Wuko. A workflow can use the server
from subsequent steps, or keep it running until Ctrl+C. The plugin supports Wuko v0.18.0 or
newer. The checked-in examples use Wuko v0.23.0 workflow declarations, and the optional
certificate generator uses its built-in `tls` step.

## Install and run

From a checkout containing the marketplace release, run the example on Wuko v0.23.0:

```sh
wuko run --file plugin-src/webdav/examples/local.yaml
```

With Wuko v0.18.0, install the plugin using `wuko plugin install ./plugins/webdav/plugin.json`
and use an example without its `plugins:` block. On v0.23.0 and newer, the workflow declares the
plugin source and uses the accompanying lockfile.

The [local example](examples/local.yaml) serves a read-only directory on a free loopback port and
reads one file. The step reports `ready` and a `url` ending in `/` after opening the directory,
loading any configured TLS files, and binding the port. Wuko shuts the server down when the
owning workflow scope ends, including on failure or cancellation.

| Field | Behavior |
| --- | --- |
| `directory` | Required existing directory. Relative paths resolve from the step's run directory. |
| `listen` | IP address and numeric port. Defaults to `127.0.0.1:0`. Use a specific interface IP to accept connections over the network. |
| `writable` | Defaults to `false`. Enables file creation, replacement, copying, renaming, deletion and WebDAV locks. |
| `keep_alive` | Defaults to `false`. If enabled, Wuko keeps the server running after the foreground steps finish. |
| `tls.cert_file`, `tls.key_file` | PEM certificate chain and its key. Relative paths resolve from the step's run directory. |
| `auth.username`, `auth.password` | One HTTP Basic account over TLS. Use `{{ secret "op://…" }}` or a Bitwarden secret reference for the password. |

The directory, TLS paths and password accept Wuko templates. A non-loopback listener requires
both TLS and credentials. Use the certificate's IP address or DNS name in the client URL and
keep the key outside the shared directory.

## HTTPS and KeePassXC

Use [the LAN workflow](examples/lan.yaml) with your own bind address, certificate paths, and
password reference. Set `directory` to a directory dedicated to the database. Seed it with a
`.kdbx` before the first sync. Keep any KeePassXC key file and a versioned backup outside the
WebDAV share.

For temporary HTTPS, add a built-in `tls` step before `webdav.serve`. List the IP address or
name the client will use in `hosts`:

```yaml
- id: dav_tls
  type: tls
  with: {hosts: [192.168.1.20]}
- id: dav
  type: webdav.serve
  with:
    directory: ./shared
    listen: 192.168.1.20:8443
    keep_alive: true
    writable: true
    tls:
      cert_file: '{{ .steps.dav_tls.cert_file }}'
      key_file: '{{ .steps.dav_tls.key_file }}'
    auth:
      username: dav
      password: '{{ secret "op://Local/WebDAV/password" }}'
```

Trust the public CA at `steps.dav_tls.ca_file` on clients. It changes each workflow run and the
certificate is valid for 24 hours. An owned certificate with an established CA keeps the
client trust configuration stable across restarts.

In KeePassXC, open **Database → Database Settings → Remote** and configure these commands with
your database URL. Create a private client netrc file containing the WebDAV host, login and
password. Use `--cacert` with a private CA or rely on the system trust store for a public CA.

Download:

```sh
curl --fail --show-error --netrc-file "/path/to/webdav.netrc" --cacert "/path/to/ca.pem" --output "{TEMP_DATABASE}" https://192.168.1.20:8443/vault.kdbx
```

Upload:

```sh
curl --fail --show-error --netrc-file "/path/to/webdav.netrc" --cacert "/path/to/ca.pem" --upload-file "{TEMP_DATABASE}" https://192.168.1.20:8443/vault.kdbx
```

Sync from one device at a time. KeePassXC edits and merges the database locally. If a
connection closes before the response, download the database again to check which complete
version the server has. Use curl for the database sync. Rclone with the WebDAV backend and
`vendor = other` can list, download, and exercise the server with disposable files.

## File operations

- File uploads and copies are written to a private temporary file beside the destination.
  The server flushes the file and replaces the destination only after a complete transfer.
  Readers can continue to open the previous version while the transfer is in progress.
- File moves use a filesystem rename, including when replacing another regular file.
  A directory can be created, moved to a new name, or deleted when empty. Recursive directory
  copies and overwrites of existing directories are rejected.
- The server serializes changes within each running instance and restricts file access to the
  shared directory. Symbolic links, special files and in-progress uploads are omitted from
  listings and cannot be opened, including as a directory in a longer path. On startup the
  server deletes in-progress uploads left behind for more than an hour by an interrupted run.
- WebDAV locks are kept in memory. Each lock lasts at most 10 minutes, including one requested
  as `Infinite`, and a client refreshes it to keep it longer. At most 64 locks exist at once.
  On a case-insensitive volume, a lock also covers other spellings of the locked name.

## Limits and browser safety

- Request bodies other than uploads are limited to 64 KiB. A request that sends no body data
  for 30 seconds is closed. A slow upload never delays changes from other clients.
- `PROPFIND` accepts `Depth: 0` or `Depth: 1` only, as allowed by RFC 4918.
- Without `auth`, the server answers only requests addressed to its listen address,
  `localhost`, `127.0.0.1` or `[::1]` with the listen port. This stops a web page from reaching
  the share through DNS rebinding. Any local user or process can still use a share without
  `auth`, so do not make one `writable` on a shared computer.
- Downloads are sent as attachments with `nosniff` and a sandboxing content security policy,
  so a browser never runs a shared HTML file as a page of the server.

See [KeePassXC remote database sync](https://keepassxc.org/docs/KeePassXC_UserGuide#_sync_with_remote_database).
