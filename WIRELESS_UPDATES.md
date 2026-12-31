# June Local wireless updates

June Local can pull a signed update over outbound HTTPS. This does not require
inbound ADB, port forwarding, a shared private key, or a custom cloud. The oven
verifies the release manifest before downloading anything, then verifies the
size and SHA-256 of every file before staging it under `/data`.

A release can replace any of these, alone or together:

| id | what | where |
| --- | --- | --- |
| `june-local` | June Local itself, with `/local` and the updater | `/system/xbin/june-local` |
| `june-camerad` | the camera helper | `/system/xbin/june-camerad` |
| `chef` | the cooking app | `/system/priv-app/Chef` |
| `recipes` | presets and recipes, a folder or a ZIP with `catalog.json` at the top | `/data/june/upstream-content` |
| `jcm`, `remotes`, `mediacapturer` | the patched June apps, only on ovens that have them | `/system/etc/june/*_nopin.apk` |
| `june-dns`, `june-light` | the `.local` name helper and the light helper, only on ovens that have them | `/system/app` |

An oven downloads only the parts that differ from what it has.

These still need the USB stick: the boot image, the system image, the kernel,
`june_reaper.sh` (it installs updates and undoes bad ones, so it must not
change underneath them), the certificates and the signing key.

## Security model

- `manifest.json` is signed as exact bytes by an offline Ed25519 release key.
- `manifest.sig` is the base64 signature of those exact bytes.
- The public key is baked into `/system/etc/june/updater.json` by the installer.
- `min_sequence` records the signed release baseline baked into both installer
  system slots, preventing replay below that release after a factory reset.
- The manifest names a monotonic release sequence, channel, target, artifact
  size, SHA-256, Android package and version code.
- The updater accepts only `june-oven-android5` and the parts listed above. Each
  part has to be the kind of file it should be: an APK, a static 32-bit ARM
  program, or a recipes ZIP.
- Artifact paths are relative and cannot escape the signed repository path.
- Downloads are written to a temporary file, fsynced, hash-checked, type-checked,
  and written into an isolated `/data/june/updates/transactions/txn-*` directory.
- The files, metadata and SHA-256 list are fsynced inside that directory before
  one atomic `/data/june/updates/ready` marker commits the transaction.
- Update check/stage requests require HTTPS and a random per-install control
  token. The token and common credential headers are redacted from request logs.
- The release private key never ships in the ISO, oven image, installer assets,
  web page, or updater client.

The per-install token is authorization, not a release signing key. If one oven's
token leaks, it can only attempt to stage a valid signed release on that oven.

## Repository build

The publisher and client use only the Go standard library.

```sh
cd golocal
make test
make tools
make client-windows
make client-linux
../scripts/package-wireless-client.sh
```

`make tools` creates:

```text
golocal/bin/june-update-publisher
golocal/bin/june-wireless-update
golocal/bin/june-wireless-update-windows-amd64.exe
golocal/bin/june-wireless-update-linux-amd64
```

The project release key is intentionally excluded from Git:

```text
.secrets/update-signing/release-2026.private.pem
.secrets/update-signing/release-2026.public.txt
```

Back up the private key offline and keep file mode `0600`. Losing it means future
ovens need a new public key installed by the USB installer. Publishing the
private key permits anyone to sign updates for every installed oven.

Generate a new key pair only when rotating release trust:

```sh
golocal/bin/june-update-publisher keygen \
  -private .secrets/update-signing/release-2027.private.pem \
  -public .secrets/update-signing/release-2027.public.txt
```

## Publish a release

Use the same filename in the command below as the artifact the boot applier
expects. The publisher copies it into `dist/oven-updates/stable/artifacts/` and
creates a signed manifest beside it.

```sh
golocal/bin/june-update-publisher publish \
  -private-key .secrets/update-signing/release-2026.private.pem \
  -out dist/oven-updates/stable \
  -channel stable \
  -release 2026.10.24-chef-foodack \
  -sequence 2026102401 \
  -notes-file dist/notes-2026.10.24.txt \
  -artifact chef=Chef_cookmodes_foodack_signed.apk
```

Repeat `-artifact` for more parts. `-artifact` takes the ids from the table at
the top, and a folder for `recipes`:

```sh
  -artifact june-local=golocal/bin/june-local-linux-armv7 \
  -artifact june-camerad=golocal/bin/june-camerad-linux-armv7 \
  -artifact recipes=capture/upstream-content
```

Ovens below 0.9.2 can't read a release with anything but `chef`. They can't
reach the server either, so they need the USB stick first.

The resulting layout is:

```text
dist/oven-updates/stable/
  manifest.json
  manifest.sig
  artifacts/Chef_cookmodes_foodack_signed.apk
```

Upload the whole `stable/` directory to:

```text
https://downloads.project-july.org/oven-updates/stable/
```

Every published release sequence must be greater than the previous release.
Ovens reject an equal or older sequence and never downgrade from a newer signed
release.

When an installer ISO bakes a newly published Chef APK into its payload, bump
`min_sequence` in `onoven/updater.json` to that release's sequence before
building the ISO.

## Installer integration

`onoven/updater.json` contains the public key, stable channel, signed repository
URLs and target. Both the normal and factory-fallback system partitions receive
that file at `/system/etc/june/updater.json`.

During installation, `deploy_onoven.sh` creates a random per-install token at:

```text
/data/june/updates/control-token
```

It also writes the token to `/run/june-installer/update-token` and, when the
Ventoy boot partition is mounted, to:

```text
/june-logs/update-token.txt
```

An existing token is preserved during reinstall. The installer log prints it
once when generated.

## Update an oven

Open the signed status page over HTTPS:

```text
https://<name>.local/local
```

Use the oven's `.local` name (for example `https://june2.local`), not the raw
IP. The basic install's certificate has no IP SAN, so `https://<oven-ip>/local`
fails hostname verification; the oven page's QR uses the `.local` name.

If the per-home CA is not trusted by the browser, install the CA from
`/local/ca.crt` first. HTTP status remains readable, but check/stage controls
are disabled there so the control token never crosses the LAN in plaintext.

The page calls the control token the **update password**. On the **Updates** tab,
enter it, choose **Check now**, then **Download and get ready**. Once it is ready,
power-cycle the oven normally.

The installer's last screen shows an **Update password** QR code, and the same
code is saved on the stick as `/june-logs/update-password-qr.svg`. It opens
`https://<name>.local/local#updates&pw=<token>`: the token sits in the URL fragment,
which browsers never send, so it stays out of the network and the oven's
request log. The page keeps it for that browser tab and removes it from the
address bar.

### From the oven screen

With the patched Chef, the **Project July** tile on Chef's home screen opens
`http://127.0.0.1/local/oven` in a WebView. Those `/local/oven` routes answer
only requests from the oven itself (loopback), so Check, Install and Go back
there need no password: being at the oven is the authorization.

The same screen shows a QR code and an 8-character one-time code. The QR opens
`https://<name>.local/local#updates&code=<code>`; `/local` trades the code for the
update password once (`POST /local/update/signin`, HTTPS and same-origin). A
code expires after ten minutes, works once, and five wrong tries burn it.
Typing the code into the password field on `/local` works too.

### Install from a file

For an oven without internet access, zip a published repository and upload it
from **Updates → Install from a file**:

```sh
golocal/bin/june-update-publisher bundle -repo dist/oven-updates-0.9.2/stable -out june-chef-2026.10.26.zip
```

The bundle is `manifest.json`, `manifest.sig` and the artifacts the manifest
names, optionally inside one folder. The oven checks it exactly like a
download (signature, channel, target, expiry, size, SHA-256, file type, and
a sequence newer than the installed one) and stages it through the same
transaction. `POST /local/update/upload` takes the ZIP as the request body.

### Go back to the previous version

The boot applier keeps everything the last update replaced. **Updates → Go back
to the previous version** (`POST /local/update/restore`, same HTTPS and password
checks) asks for it to be put back at the next start. The restore record keeps
the current release sequence, so going back never re-opens older signed
releases: the next update must be newer than the one that was undone. The kept
copies are used up by a restore, so the page does not offer another one.

The command-line client is an alternative:

```sh
golocal/bin/june-wireless-update \
  -oven https://june2.local \
  -ca june-local-ca.crt \
  -token-file update-token.txt status

golocal/bin/june-wireless-update \
  -oven https://june2.local \
  -ca june-local-ca.crt \
  -token-file update-token.txt check

golocal/bin/june-wireless-update \
  -oven https://june2.local \
  -ca june-local-ca.crt \
  -token-file update-token.txt stage
```

For scripted staging, add `-yes`. `JUNE_UPDATE_TOKEN_FILE` and
`JUNE_UPDATE_TOKEN` are also accepted by the client.

## Boot apply and rollback

`june_reaper.sh` installs a staged release before Android starts:

1. it checks every file against the SHA-256 list, and refuses the whole release
   when one is damaged;
2. it copies what it is about to replace to `/system/etc/june/update/previous`
   (Chef goes to `/data/june/chef_stock_backup.apk`, recipes are moved to
   `/data/june/upstream-content.previous`);
3. it writes `/system/etc/june/update/trial`, which counts the starts with the
   new version;
4. it replaces the files one by one with an atomic rename, then Chef once the
   encrypted collector is mounted;
5. it records the release in `/data/june/updates/applied.json` and
   `/system/etc/june/chef_update.json`, and clears the ready marker.

A power cut at any point is picked up at the next start.

The new version is then on trial. June Local writes
`/data/june/updates/confirmed` once all of this has been true for three minutes:
its own page answers over TLS, the updater is on, and Chef (and the camera
helper, when it was replaced) isn't restarting over and over. If that doesn't
happen, the oven undoes the release by itself:

- **June Local doesn't come up, but Android does:** about eight minutes after
  Android is up, the old June Local and camera helper are put back without a
  restart. The next start puts the rest back.
- **Android doesn't come up:** the third start puts everything back. For the
  owner that means turning the oven off and on twice.

`/local` and the oven's Project July tile then name the release that failed.
It can be tried again. No other update is accepted while one is on trial.

Not detected: an app that runs but misbehaves. **Go back to the previous
version** is for that.

Logs are written to:

```text
/data/june/logs/chef_patch.log
/data/june/logs/updater.log
```

If the update download is interrupted, no ready marker is written. A record
damaged by a power cut is ignored instead of turning the updater off, because an
oven that can't update has to be opened. `min_sequence` still blocks anything
older than the installer.

A factory reset restores the installer's `/system` from the SAP fallback slot,
so wireless updates are not retained across it. Check for updates again after a
factory reset. If only `/data` was wiped, the installed release is offered again
to bring the recipes back.
