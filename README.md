# incus-redfish-proxy

A very simple proxy which allows to expose a Redfish API for a Incus instance.

```sh
incus-redfish-proxy [flags] <instance-name>
```

## Profiles

A profile describes how the proxy behaves towards a Redfish client. Real BMCs
(baseboard management controllers) differ in many details: how they apply BIOS
settings, whether secure boot keys
can be written, how virtual media is inserted, and how long the system refuses
writes after a power on. A profile reproduces such a behavior on top of an
Incus instance. Operations Center uses profiles in its end to end tests.

Select a profile with `--profile`:

```sh
incus-redfish-proxy --profile deferred-bios my-instance
incus-redfish-proxy --profile ./my-profile/profile.yaml my-instance
```

A value without a path separator and without the `.yaml` suffix names an
embedded profile. Anything else is the path of a profile file. Without
`--profile`, the proxy uses `generic`, which is the behavior of the proxy
before profiles existed.

`--list-profiles` prints the embedded profiles and exits.

`--timing-scale` multiplies every duration of the profile. `0.1` makes a
settle window of 20 seconds last 2 seconds. Tests use it to stay fast. If it is
not set, `timing.scale` of the profile applies.

The model of the system is `Incus (<profile name>)`, so a client can tell which
profile is active.

Embedded profiles:

| Profile                | Behavior                                                                                                |
|------------------------|---------------------------------------------------------------------------------------------------------|
| `generic`              | Every key holds its default. The behavior of the proxy before profiles existed.                         |
| `deferred-bios`        | BIOS settings stay pending until a reset. One attribute is only accepted once another one is in effect. |
| `dell-idrac9`          | Like Dell iDRAC 9. Pending BIOS settings, secure boot databases written over Redfish.                   |
| `hpe-ilo5`             | Like HPE iLO 5. Success inside an error object, keys reset on the next power on.                        |
| `lenovo-xcc`           | Like Lenovo XClarity Controller. Virtual media inserted by a PATCH, keys reset on the next power on.    |
| `metal3`               | For Metal3 with Ironic and sushy, best effort. One time boots and boots from the root disk.             |
| `no-secure-boot-write` | Secure boot databases are read only over Redfish. Keys can only be reset.                               |
| `oem-media`            | Virtual media is only inserted through an OEM action, answered with a task.                             |
| `stream-media`         | Virtual media is streamed with range requests while the server reads it.                                |

[profiles/README.md](profiles/README.md) describes every key of a profile and
how to draft a new profile from a BMC recording of Operations Center.

## HTTPS images

By default, the proxy verifies the certificate of an HTTPS image server. This
applies to every delivery mode. If the verification fails, the insert fails.

The certificate must be valid and match the host name or IP address in the image
URL. The host that runs the proxy must trust the CA (certificate authority) that
signed the certificate. For a private CA, add its certificate to the trust store
of that host. Then restart the proxy. This also makes other programs on the host
trust the CA.

If the proxy runs in a container, use the trust store of the container.

If you cannot use a trusted certificate, turn off the verification:

```sh
incus-redfish-proxy --image-insecure my-instance
```

The proxy then accepts every certificate, also an expired one or one for another
host name. An attacker who can change the network traffic can replace the boot
image. Use this option only on a trusted network. The proxy logs a warning when
it starts. The option applies only to image downloads, not to the connection to
Incus. A profile or a Redfish client cannot turn it on.

The proxy always reports `VerifyCertificate: false`, with and without
`--image-insecure`. In Redfish, this property refers to the `Certificates`
collection of the virtual media. The proxy does not have this collection. The
value does not show if the proxy verifies certificates. Clients cannot change
this property.

Programs that use the proxy as a library can set `redfishproxy.Config.HTTPClient`.
This client then decides how the proxy verifies certificates.

## Lazy virtual media

By default, the proxy downloads an inserted image into an Incus storage volume
before the insert completes. With `virtual_media.delivery` set to `stream` or
`prefetch`, the proxy instead mounts the image as a read only file through
FUSE (Filesystem in Userspace) and attaches that file to the instance.
`stream` turns every read into a range request. `prefetch` also downloads the
image in order into a local file while the instance reads it.

Requirements:

- The proxy runs on the Incus host. incusd opens the file directly, so the
  mount must be visible on the host.
- `/dev/fuse` and the `fuse3` package (`fusermount3`) are available.
- If the proxy does not run as root, `/etc/fuse.conf` contains
  `user_allow_other`. QEMU runs as an unprivileged user and needs this
  option to read the mount. Root may use it without the setting.
- The image server answers range requests.

`--media-dir` sets the directory for the mounts and the prefetch files. The
default is `/var/lib/incus-redfish-proxy/media`. Every instance gets its own
directory below it, named `<project>_<instance>`. On start, the proxy removes
stale mounts and files of an earlier run and mounts a streamed image again, if
the instance still has one attached. This only helps a stopped instance. A
running instance keeps the file of the old mount open. Its reads fail until a
client ejects the media and inserts it again.

If the image server does not support range requests,
`virtual_media.stream.fallback` decides: `full-fetch` downloads the image into
a storage volume as before, `error` refuses the insert. On other platforms than
Linux, FUSE is not supported and the fallback always applies. Other errors
always fail the insert.

### USB stick images

A profile can offer the media type `USBStick` in
`virtual_media.media_types`. The instance sees such an image as a read only
disk, not as an optical drive, and boots from it with the target `Usb`. The
proxy takes the `MediaType` of the insert request. Without it, the extension of
the image decides: `.img`, `.raw` and `.bin` are USB stick images. Incus only
imports an image as a storage volume for an optical drive. So the full fetch
downloads a USB stick image into a file below `--media-dir` and attaches the
file. The eject removes it.

## Shutdown

On SIGINT or SIGTERM, the proxy stops in this order:

1. It stops accepting connections. It ends the requests that the unreachable
   window of the profile holds.
2. It waits up to 30 seconds for the open requests. Then it closes the
   connections that are still open.
3. It waits up to 30 seconds for the background work, for example a reset.
   Then it cancels the background work and waits until it stops.
4. It ejects streamed media: it removes the device from the instance, also if
   the instance runs, and removes the mount and the prefetch files in
   `--media-dir`. Media in a storage volume or a downloaded file stays
   inserted.

The 30 seconds of step 3 do not limit the whole shutdown. A canceled Incus
operation and the eject can take longer. A request or a reset that arrives
during the shutdown fails with 503 Service Unavailable. A power cycle after a
secure boot change waits for the next power on.

A second signal ends the proxy at once. A crash or SIGKILL skips the shutdown.
The next start then mounts the streamed media again, see
[Lazy virtual media](#lazy-virtual-media).

## System logs

The system has three log services below
`/redfish/v1/Systems/<instance>/LogServices`. All of them are read only.

| Log service     | Source                                    | Entries                                                                                                                                                                                                                                                 |
|-----------------|-------------------------------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `EventLog`      | Lifecycle events of Incus                 | One entry per recorded lifecycle event, for example start, stop, or snapshot. The `MessageId` is from the `IncusLifecycle.1.0.0` message registry below `/redfish/v1/Registries`.                                                                       |
| `HypervisorLog` | `qemu.qmp.log` of the instance            | One entry per QMP (QEMU Machine Protocol) event, for example `SHUTDOWN` or `GUEST_PANICKED`.                                                                                                                                                            |
| `Diagnostic`    | Console log, `qemu.log`, `qemu.early.log` | One entry per log. The message contains up to 4 KiB from the end of the log. Truncated messages omit the first partial line when possible and include a link to the full log. Invalid UTF-8 bytes are removed. `AdditionalDataURI` serves the full log. |

The event log and the hypervisor log list the newest entry first. The
collection of entries contains the full entries, so a client needs only one
request per log.

Limitations:

- Incus keeps no history of its events. The event log only holds the events
  since the start of the proxy. It keeps the latest 1000 events.
- The event log misses the events while the proxy reconnects to the Incus
  event stream. The entry Ids start again at 1 when the proxy restarts.
- Without an event source, the event log is disabled and stays empty.
- The event log names the Incus user that caused an event, but not the address
  of the Incus client.
- Incus creates `qemu.qmp.log`, `qemu.log`, and the console log again on each
  start of the instance. The hypervisor log and the diagnostic log cover the
  latest instance start, including later in-place guest resets. The
  hypervisor log shows the latest 1000 events.
- Hypervisor log entry Ids are line numbers in `qemu.qmp.log`. Incus recreates
  this file on each instance start, so an Id can refer to a different event
  after a restart.

## Known limitations

- BIOS attributes that need a stopped instance stay pending after a restart
  from within the guest. Only a reset through the proxy applies them.
- Enabling secure boot on a running instance applies only on a reset through
  the proxy.
- Incus copies new UEFI (Unified Extensible Firmware Interface) variables from
  the firmware template whenever `security.secureboot` changes.
  `SecureBootEnable` therefore drops the certificates and signatures added over
  Redfish. Enable secure boot first, then add the keys.
- `BootSourceOverrideEnabled: Once` sets the boot priority of the virtual media
  like `Continuous` and marks it as one time. The next power on drops both. A
  power on is a reset through the proxy, or an `instance-started` or
  `instance-restarted` event of Incus. The running instance keeps its boot
  order. Incus marks the instance with `volatile.vm.needs_reset`, so the next
  reboot from within the guest becomes a full restart. That restart no longer
  boots the virtual media.
- `BootSourceOverrideTarget: Hdd` boots from the root disk, if the profile
  offers it. The proxy never changes the root disk, because Incus removes a disk
  and adds it again to change its `boot.priority`. If another disk or network
  interface has the same or a higher priority, the request fails with 409 and
  the message names the device. The root disk has the priority 1 by default, all
  other devices have 0. To fix a conflict, stop the instance. Then lower the
  priority of the other device, or raise the priority of the root disk to at
  least 1 and above all other devices. The proxy checks the order only when a
  client sets the target. A later change of the Incus devices can change the
  boot order.
- `BootSourceOverrideTarget: Cd` and `Usb` give the virtual media the
  `boot.priority` 10. If another disk or network interface has the priority 10
  or higher, the media gets the highest priority of these devices plus 1. The
  proxy sets this priority only when a client sets the override. After a later
  change of the Incus devices, set the override again.
- Streamed media requires the proxy to run on the Incus host, see above.

## Library

The package `redfishproxy` embeds the proxy into another program, for example
the end to end tests of Operations Center. `redfishproxy.NewHandler` takes a
`redfishproxy.Config`. Besides the instance, remote and project, it holds:

- `Profile`: the name of an embedded profile or the path of a profile file.
  Empty means `generic`.
- `TimingScale`: replaces `timing.scale` of the profile, if not zero.
- `MediaDir`: the directory for streamed media. Empty means
  `redfishproxy.DefaultMediaDir`.
- `CloseTimeout`: the time `Close` waits for the background work. Then
  `Close` cancels it. Zero or less means `api.DefaultCloseTimeout`
  (30 seconds). Tests can set a shorter time.
- `Context`: its end aborts the proxy. The proxy unmounts the streamed media
  but keeps the device, like after a crash. A `Handler.Close` after the abort
  still removes the streamed media device.

`Handler.Close` stops the proxy in order, like the shutdown on a signal. Call
it after the HTTP server stopped serving requests. Register
`Handler.ReleaseHeld` with `http.Server.RegisterOnShutdown`, so the shutdown
of the HTTP server does not wait for the requests that the unreachable window
holds.

`redfishproxy.Profiles()` returns the names of the embedded profiles.

## Tools

- `cmd/redfish-profile-draft` drafts a profile from a BMC recording of
  Operations Center, see [profiles/README.md](profiles/README.md).
- `cmd/redfish-recording-compare` compares the recording of a profile with
  the recording of the real server, see [profiles/README.md](profiles/README.md).
- `cmd/redfish-scraper` downloads every resource of a Redfish service.

## OpenAPI schema

`go generate` creates the API code from
`internal/api/openapi.patched-paths.yaml`. DMTF publishes the Redfish schema
behind this file.

Run `make update-openapi` after a change to `cmd/redfish-openapi-filter`,
`cmd/redfish-openapi-apply-annotations` or `scripts/openapi`. It needs Linux
with Go, curl, Node.js and npm. The Node.js version is in
`.github/workflows/openapi.yml`. The command downloads a fixed DMTF release and
checks every schema file against `scripts/openapi/SHA256SUMS`. The workflow
fails if the result differs from the committed files.

If a new path needs more schema files, the update fails. Run
`make update-openapi-checksums` first. This command accepts the downloaded
files without a check. Review the changes in `SHA256SUMS`.

To use a new DMTF release:

1. Set `DMTF_COMMIT` in `scripts/openapi/update.sh` to the commit of the
   release tag in
   [DMTF/Redfish-Publications](https://github.com/DMTF/Redfish-Publications).
   Change the release in the comment too.
2. If necessary, change the version of the settings schema in
   `cmd/redfish-openapi-apply-annotations`.
3. Run `make update-openapi-checksums`. Clone the DMTF repository and check out
   the same commit. Run `sha256sum --check` with the new `SHA256SUMS` in its
   `openapi` directory.
4. Run `make update-openapi`. The names of the generated types contain the
   schema version. Change the Go code to use the new names.
5. Compare `internal/api/openapi.LICENSE` with `LICENSE.md` of the release.
   Update the file if they differ.
6. Review all changes and put them in one separate commit.

## End to end tests

The end to end tests in `e2e_tests` run the proxy in process against a real
Incus server. They create virtual machines, so they need KVM. The build tag
`e2e` keeps them out of `go test ./...`. Run them with:

```sh
make e2e-test
```

The tests check the preconditions first and list every missing one:

| Requirement                                                                        | Reason                                                                                  |
|------------------------------------------------------------------------------------|-----------------------------------------------------------------------------------------|
| Linux with `/dev/kvm`                                                              | Incus needs KVM for virtual machines.                                                   |
| A current stable Incus release, for example from the Zabbly packages               | The proxy needs the API extension `instance_nvram`. Incus 6.0 of Ubuntu 24.04 lacks it. |
| The user is in the group `incus-admin`, or `IRP_E2E_REMOTE` names a trusted remote | The tests create a project, virtual machines and volumes.                               |
| A storage pool named `default`                                                     | The full fetch of virtual media imports into it.                                        |
| `/dev/fuse` and the package `fuse3`                                                | Streamed media is a FUSE mount.                                                         |
| `user_allow_other` in `/etc/fuse.conf`, unless the tests run as root               | QEMU runs as an unprivileged user and reads the mount.                                  |
| Internet access                                                                    | The stream tests download a pinned Alpine Linux image once.                             |

The tests run in the project `irp-e2e-<random>` and delete it at the end.
Environment variables change the defaults:

| Variable                 | Default                            | Meaning                                                                                                                                       |
|--------------------------|------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------|
| `IRP_E2E_REMOTE`         | default remote of the Incus client | Incus remote to test against.                                                                                                                 |
| `IRP_E2E_POOL`           | `default`                          | Storage pool of the root disks.                                                                                                               |
| `IRP_E2E_MEDIA_DIR`      | `~/.cache/irp-e2e/media`           | Directory for streamed media. QEMU must be able to reach it, so a home directory with mode 0700 does not work. `/var/lib/irp-e2e/media` does. |
| `IRP_E2E_CACHE`          | `~/.cache/irp-e2e/images`          | Cache for the downloaded boot image.                                                                                                          |
| `IRP_E2E_LOG_DIR`        | `e2e_tests/logs`                   | Proxy log, and the config and logs of every instance of a failed test.                                                                        |
| `IRP_E2E_KEEP`           | empty                              | Any value keeps the project and its instances for debugging.                                                                                  |
| `IRP_E2E_TIMEOUT_FACTOR` | `1`                                | Multiplies every timeout, for slow machines.                                                                                                  |

The GitHub workflow `.github/workflows/e2e.yml` runs the tests on a hosted
runner. Its setup steps show a complete installation.
