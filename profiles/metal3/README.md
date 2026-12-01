# metal3

- Hardware: synthetic, not derived from hardware
- Recorded: no
- Recording: none
- Unverified values: none

This profile is for Metal3. Metal3 uses Ironic, and Ironic uses sushy as its
Redfish client. The profile offers one time boots and boots from the root disk.
Every other key holds its default.

## Support

Support is best effort. There is no guarantee that Metal3 or Red Hat Advanced
Cluster Management works with the proxy.

`internal/api/metal3_test.go` repeats write request bodies of Ironic and sushy.
It also checks some values that these clients read, and the advertised boot
override values. It does not run the clients. It cannot find changes in new
client versions.

### Manual check

Both checks are from 2026-12-01.

#### Metal3 with a real instance

- Versions: baremetal-operator v0.14.3, ironic-standalone-operator v0.12.0,
  the Ironic 39.0 container image (`release-39.0`), k3s v1.36.6 and Incus 7.6
- Method: Metal3 ran in one virtual machine. It controlled a second, empty
  virtual machine with UEFI through the proxy. Secure boot was off. All images
  used HTTP. A packet capture recorded the Redfish requests. The console showed
  the boot device of the live images, of the installed disks and of the agent
  boot in step 4. Other agent boots were checked by the result in Metal3.

These steps passed:

1. Registration and inspection: the host became `available` after an inspection
   with the Ironic agent. Ironic booted the agent from `Cd` with `Once`.
2. Live ISO image (a disk image for an optical drive): Ironic ejected the agent
   image, inserted the live image and set `Cd` with `Continuous`. The live image
   booted.
3. Disk install: the instance booted from the root disk, also after a hard
   reboot through Metal3.
4. Cleaning of metadata and live ISO image after the disk install: the agent
   booted from `Cd` while the disk still had a bootable system. After the
   cleaning, the live image booted.
5. Boot order conflict: the network interface and the root disk both had
   priority 1. The proxy refused `Hdd` with 409, for `Continuous` and for the
   second attempt of Ironic with `Once`. The error message of the BareMetalHost
   contained the reason. After the conflict was fixed, Metal3 cleaned and
   installed the host again without other changes. The firmware then started
   the boot loader from the root disk. The check did not wait for the login
   prompt.
6. Streaming with the profile from [Large images](#large-images): the agent
   image (412 MB) and a live ISO image booted. This step did not include a disk
   install.

At the end of a disk install, Ironic sent these requests in this order. The
instance was running and the agent image was inserted:

1. Set `Hdd` with `Continuous`.
2. Eject the ISO image.
3. Set the boot mode.
4. Set `Hdd` without `BootSourceOverrideEnabled`.
5. Power off with `ForceOff`, then power on.

Before step 5, Ironic logged that its soft power off timed out after 30 seconds.
The cause is not known. Both completed disk installs showed this.

Ironic also logged errors or warnings about the missing session login,
`Links/Chassis`, `EthernetInterfaces` and allowed reset values. They did not
stop the steps. The operator logged one reconcile error after the inspection.
Its cause is not known, but the host still became `available`.

Metal3 read the BIOS attributes. Its HostFirmwareSettings contained Incus
settings, for example `volatile.uuid`. The check did not change them.

The check did not cover HTTPS images, downloads that reach the read timeout,
BIOS changes, secure boot, firmware updates or Red Hat Advanced Cluster
Management.

#### Ironic and sushy with a fake Incus client

- Versions: the published Ironic 39.0.0 and sushy 5.14.0
- Method: Ironic helper functions and sushy calls sent requests to the proxy
  code with this profile and a fake Incus client. Nothing changed the requests
  or the answers.

These steps passed:

1. Disk install: insert an ISO image, set the boot mode, boot from `Cd` with
   `Once`, power on, power off, eject the ISO image, set `Hdd` with
   `Continuous`, power on.
2. Live ISO image after the disk install: power off, insert an ISO image, change
   the target from `Hdd` to `Cd`. Then change the target back to `Hdd`.
3. Cleanup: read the media, eject the media, check that the device is empty. If
   Ironic ejects again, it sends no eject request.
4. Live ISO image without an earlier override: insert an ISO image, set `Cd`
   with `Continuous`, power on.

This check used a small image over HTTP.

## Access

The proxy has no login and no TLS (Transport Layer Security). It accepts any
credentials. Anyone who can reach it can control the instance. Use it only on a
trusted test network. By default, the proxy listens on port 8080 on all IPv4
interfaces. Use `--listen` to select an address on the test network.

Start the proxy for one instance:

```sh
incus-redfish-proxy --profile metal3 my-instance
```

Use an address with `+http` for the BareMetalHost. The address contains the
name of the Incus instance:

```yaml
spec:
  bmc:
    address: redfish-virtualmedia+http://192.0.2.10:8080/redfish/v1/Systems/my-instance
```

Replace the IP address and the port with those of the proxy. This format comes
from the source code of the Metal3 baremetal-operator v0.14.3. The manual check
with Metal3 used it.

Metal3 also needs a secret. Set `credentialsName` to its name. The secret needs
a non-empty `username` and `password`. The proxy does not check these values.

## Large images

By default, the proxy downloads the whole image and imports it into Incus
before it answers the insert. The default read timeout of the checked Ironic and
sushy versions is 60 seconds. A large image can take longer.

sushy retries read timeouts, with up to 10 attempts in total by default. A
canceled download starts again on retry. An Incus import can continue after the
timeout. A retry can receive 409 while the insert is running or after the media
is attached. Check the media state before trying again, even if Ironic reports
an error. Look for "Transient error during Redfish request" in the Ironic log.
The proxy does not log this request failure.

If the proxy runs on the Incus host, it can stream the image. Copy
`profile.yaml`, change its `name` and replace `virtual_media` with:

```yaml
virtual_media:
  boot_override_once: true
  boot_override_hdd: true
  delivery: stream
  stream:
    fallback: error
```

Pass the path of the copy to `--profile`. Keep `fallback: error`. Otherwise,
the proxy downloads the whole image if the server does not support range
requests, and the same timeout can occur.

`fallback: error` applies only when inserting the media. Keep the image server
available and the image URL valid while the instance uses the media. Later read
failures reach the instance as input/output errors. The proxy does not log their
cause, and Redfish still reports the media as inserted.

Do not stop or restart the proxy while the instance uses streamed media. A
normal stop ejects the streamed media and removes its media boot priority. A
restart does not restore that device. Insert the media and set its boot override
again. After a crash while the instance was running, eject the old media before
inserting it again. A stopped instance can use the restored mount after restart.
See [Shutdown](../../README.md#shutdown).

See [Lazy virtual media](../../README.md#lazy-virtual-media) for the
requirements.

Do not set `insert_response: 202-task`. By default, Ironic does not wait until
the media is inserted. It can set the boot target too early. The proxy then
answers with 409. If the request used `Continuous`, Ironic tries `Once`. If the
insert finishes between these requests, `Once` can succeed. The boot override is
then not persistent. Ironic logs "Could not set persistent boot device".

## HTTPS images

The host that runs the proxy must trust the certificate of an HTTPS image
server. See [HTTPS images](../../README.md#https-images). If you cannot use a
trusted certificate, you can use `--image-insecure` on a trusted test network.
The proxy then accepts every certificate. An attacker who can change the network
traffic can replace the boot image.

## Boot order and boot mode

The proxy refuses `Hdd` with 409 if another disk or network interface could boot
before the root disk, or if it cannot determine the boot order. The message
gives the reason. The check ignores the priority of the media that the proxy
inserted. The override removes that priority. A root disk with priority 0 also
causes 409, because new media could boot first.

To fix a conflict, stop the instance. Then change `boot.priority` of the devices
in Incus. The root disk needs a priority of at least 1. Its priority must also
be higher than that of every other disk and network interface, except the media
that the proxy inserted.

The proxy checks the order only when a client sets `Hdd`. See
[Known limitations](../../README.md#known-limitations).

The proxy accepts `BootSourceOverrideMode` but ignores it. This property does
not change the boot mode of the instance. Ironic cannot read the current mode.
It logs a warning and assumes that the change succeeded. Set the firmware mode
in Incus before you register the host. Make sure that it matches `bootMode` in
the BareMetalHost.
