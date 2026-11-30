# Automated IBI server preparation

This development workflow prepares a server with an IBI live ISO before the
normal ImageClusterInstall configuration workflow. It requires the matching
BMO, Ironic and Ironic runtime-image changes for concurrent virtual media.
Install the updated IBI-O CRD before deploying the new binaries. BMO uses
controller-owned annotations for its durable media ownership and does not
require a CRD change.

Preparation is optional. An ImageClusterInstall without `preProvisioning`
continues through the existing installation workflow. The default deployment
leaves the callback listener disabled and does not require a callback Service
or its serving-certificate Secret.

## Inputs

Add the following block to an otherwise complete ImageClusterInstall before
creating it:

```yaml
spec:
  preProvisioning:
    isoURL: https://iso.example.com/ibi/rhcos-ibi-preparation.iso
    isoDigest: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
    isoServerCACertRef:
      name: iso-server-ca
    timeout: 60m
    maxRetries: 0
    retryBackoff: 5m
```

The optional CA reference identifies a ConfigMap in the ImageClusterInstall
namespace with a `ca-bundle.crt` entry. The source must be an unauthenticated
HTTPS URL on an operator-allowed origin. Redirects are rejected; use the final
URL. Preparation verifies the ISO digest before requesting boot and serves
those verified bytes through the existing internal image service.

The referenced BareMetalHost must be offline, have no image, and be available
for this installation. Another ImageClusterInstall, an existing IBI installation,
or a conflicting preparation claim prevents preparation. An already externally
provisioned host is returned to available state with automated cleaning disabled
before the live deployment is requested.

## Operator configuration and networking

The manager uses these operator-owned environment settings:

| Setting | Purpose |
| --- | --- |
| `PREPARATION_BASE_URL` | Callback HTTPS URL reachable from the live host. |
| `PREPARATION_CA_FILE` | Optional PEM bundle for callback TLS trust. |
| `PREPARATION_ISO_ORIGINS` | Allowed HTTPS ISO origins, including ports. |

These settings are independent of template and request authors. Freeze the
endpoint and its trust configuration for active attempts during configuration
or certificate changes.

The server has two separate listeners:

- The existing internal image listener on port 8000 serves normal installation
  images and preparation boot/configuration images. Ironic downloads these
  images and publishes its own BMC-facing copies.
- The `image-based-install-preparation` Service on port 8444 accepts authenticated
  preparation callbacks. It does not serve either kind of ISO or expose the
  normal `/images/` endpoint.

For preparation development, deploy the opt-in overlay instead of `make deploy`:

```bash
bin/kustomize build config/preparation | \
  oc --kubeconfig /path/to/hub-kubeconfig apply -f -
```

This overlay adds the callback Service, port, listener environment and separate
serving-certificate mount. Configure the manager settings above and the network
policy below before creating an ImageClusterInstall that requests preparation.
The default deployment and bundle keep the ordinary installation configuration;
supported ACM enablement remains separate packaging work. Do not switch back to
the default deployment while a preparation attempt is active.

Setting the server's `PREPARATION_PORT` to an empty string disables the callback
listener and preparation image routes without changing ordinary image serving.
When enabling it, both listeners require HTTPS key/certificate settings and
must use different ports. Missing or invalid settings fail startup before any
preparation API client is created.

For an externally reachable hostname, configure a matching certificate or a
trusted HTTPS reverse proxy with a secure backend connection. The callback CA
bundle must trust the certificate presented at `PREPARATION_BASE_URL`.

The default NetworkPolicy does not open port 8444 outside the operator namespace.
Add an installation-specific policy for the preparation network or its trusted
proxy. Keep the internal image listener private; its configuration media carries
per-attempt credentials. Do not expose the internal image Service through the
callback proxy.

The existing HTTPS egress policy permits port 443. A source ISO on another port
needs an explicit egress rule for that server and port. Network configuration
must also permit the live server to reach its image registries and callback
endpoint. Hub-side checks cannot prove the later live-server network path.

The manager caches verified boot ISOs under `DATA_DIR/preparation`. Allow
storage for one ISO per active attempt, up to 20 GiB per ISO. A pod replacement
can lose this cache; the manager then fetches and verifies the same artifact
again. Retain the source ISO until the workflow and its cleanup have completed.

## Prepare the reusable live ISO

The ISO needs generic networking and callback units. Existing ISOs do not gain
this behavior from a configuration DataImage. The guest must already contain
`jq`, `curl`, `nmstatectl`, `nm-online`, `mount` and `udevadm`; preparation
does not download tools to establish its initial network.

For development, extend a complete installer-generated Ignition and embed it
into a new ISO. Run these commands from the IBI-O repository and supply
`SOURCE_ISO`:

```bash
umask 077
run_dir=$(mktemp -d /tmp/ibi-preparation.XXXXXX)
coreos-installer iso ignition show "$SOURCE_ISO" > "$run_dir/original.ign"
go run ./cmd/preparation-ignition < "$run_dir/original.ign" \
  > "$run_dir/preparation.ign"
coreos-installer iso ignition embed --force \
  --ignition-file "$run_dir/preparation.ign" \
  --output "$run_dir/rhcos-ibi-preparation.iso" "$SOURCE_ISO"
sha256sum "$run_dir/rhcos-ibi-preparation.iso"
```

Publish the new ISO and put its URL and digest in the ImageClusterInstall.
The utility preserves existing SSH keys and preparation commands. It requires
the disk-preparation service to use `Type=oneshot`, including its drop-ins, so
success cannot be reported while disk preparation is still running. It adds:

- A required bootstrap unit before `install-rhcos-and-restore-seed.service`.
- A guest script that reads the `cluster-config` filesystem, applies the existing
  `raw_nm_state_config` payload, and checks networking before disk preparation.
- A success callback after the preparation service finishes and a failure
  callback unit for service failures.

The bootstrap fails before disk preparation if required configuration is absent
or invalid. With no per-host nmstate content, the environment must provide working
networking, for example DHCP. Callback retries are bounded by the attempt deadline.
SSH is available for diagnostics using the key already embedded in the ISO;
this callback workflow does not require the matching private SSH key in a Secret.

## State, recovery and cleanup

The controller records attempt identity, target identity, deadlines, callback
result and progress in `status.preProvisioning`. It freezes installation spec
changes when preparation starts. Normal installation timing is not started until
the preparation handoff completes.

Each attempt has fresh credentials and an immutable Secret containing its
configuration ISO. The Secret allows the exact same configuration bytes to be
served after a manager or server restart. Only a token hash appears in status.
The payload uses the existing `cluster-config` label and network-manifest layout;
it contains preparation settings rather than the final cluster credentials.

A successful callback does not immediately start disk boot. The controller:

1. Revokes the attempt token and requests power-off while retaining media.
2. Waits for actual power-off, then clears the live ISO request.
3. Waits for BMO deployment teardown to finish with cleaning disabled.
4. Deletes the preparation DataImage and waits for its finalizer to complete.
5. Removes the preparation artifacts and returns the host to externally
   provisioned state, offline and without a boot image.
6. Allows the normal IBI flow to generate a fresh cluster-configuration DataImage
   and request disk boot.

Timeout, failure and deletion use the same teardown barrier. A retry starts only
after the previous deployment and media are released, with a new attempt ID and
token. A final failure keeps normal installation gated. Cleanup errors retain
ownership and finalizers rather than claiming that an in-use server is released.
Before requesting live ISO boot, IBI-O sets
`baremetalhost.metal3.io/require-live-iso-dataimage: "true"` on the host in the
same patch as its image and power request. BMO treats this as an explicit request
for mandatory configuration, rather than inferring it from a DataImage's
existence. A missing or deleting required DataImage prevents boot. BMO passes
`instance_info.ramdisk_configuration_required=true` to Ironic; unsupported boot
interfaces fail before power-on. Existing callers without this opt-in retain
their legacy configuration handling, and older active deployments can be adopted
and removed without the new identity records.

IBI-O removes its request during teardown. Persisted media ownership remains
binding until BMO acknowledges release, so removing the request does not bypass
cleanup. BMO owns the `baremetalhost.metal3.io/live-iso-dataimage` and
`dataimage.metal3.io/deployment-owner` annotations. Preserve these keys in
GitOps and other automation; do not edit them to request or cancel preparation.
The DataImage receives an explicit release acknowledgement only after deployment
teardown succeeds. Missing or malformed ownership metadata is not treated as
evidence that configuration is optional or that cleanup has completed.

O-Cloud Manager integration must wait for preparation finalization before
releasing the allocation. The `deploymentReleased` status field records the
media-teardown checkpoint while artifact cleanup can still be in progress. That
integration and supported ACM deployment configuration are separate from
exercising this workflow directly through an ICI.

## Validation before platform delivery

Unit and workflow tests cover input validation, immutable payloads, token/target
binding, replay rejection, checksum/TLS verification, restart recovery, deadlines,
retries and cleanup ordering. They do not qualify BMC firmware or actual disk
preservation.

The November 25, 2026 integrated IBI-O/Metal3 run verified concurrent media,
static networking, actual seed restoration, a success callback, preparation media
release and normal disk-boot handoff on one Dell XR8620t/iDRAC combination. The
resulting cluster reached Ready without manual intervention during that attempt.

The November 30, 2026 compatibility run on the same hardware verified:

- The original unmodified IBI live ISO through the legacy BMO/Ironic path,
  without a DataImage or the new opt-in, including successful seed restoration
  and a BMO pod replacement during restoration.
- An ordinary IBI installation without `preProvisioning`, with the preparation
  listener and its serving-certificate mount disabled. The ICI completed and
  the OCP 4.22.15 cluster reached Available with its node Ready.
- Deletion after BMO claimed the preparation media and Ironic began deployment.
  Finalization removed the ICI, DataImage, attempt Secrets, cache and ownership,
  leaving the host available, powered off and without mounted media. An in-flight
  deployment briefly powered the host on after deletion was requested; cleanup
  waited for deployment release rather than bypassing finalizers.
- Immediate reuse of that host with the same shared preparation ISO. IBI-O and
  BMO pod replacements preserved attempt identity, deadlines, immutable Secrets,
  media ownership, guest boot ID and restoration-service start time. IBI-O
  regenerated its lost `emptyDir` boot cache and verified its checksum.
- An authenticated guest success callback, preparation media and artifact
  cleanup, and normal IBI disk-boot handoff on the same ICI. Installation
  completed with a matching cluster ID, healthy operators and a Ready node.

These were standalone ImageClusterInstall tests, not O-Cloud Manager-driven
provisioning. Hardware qualification remains limited to one Dell XR8620t with
iDRAC firmware 7.30.30.51.

Additional recovery tests on November 30 verified:

- A four-minute attempt timeout, one retry and a fixed overall deadline. Both
  attempts booted with concurrent media and timed out before completion. The
  retry used a new identity, token and immutable configuration, after positive
  release of the previous deployment. Exhausting the budget left normal
  installation gated, the host off and the preparation media and attempt
  artifacts removed. Deleting the failed ICI released its frozen inputs and
  remaining host claim without manual intervention.
- A real guest failure and successful retry. After target and attempt checks,
  the test killed the first attempt's preparation service. Its existing
  `OnFailure` unit reported an authenticated failure. Cleanup completed before
  the second attempt started on a fresh boot with the new payload. That attempt
  restored the seed, precached all 145 images, reported success and completed
  normal IBI installation to a healthy cluster on the same ICI.

The short-budget test did not simulate a callback-network outage after successful
preparation. In the tested OpenShift Ironic image, the startup helper copies a
bundled SQLite template over the runtime database before starting Ironic.
Retaining pod volumes alone therefore does not prove retained-state recovery.
No Ironic restart was performed in these recovery tests, and they do not establish
how the new media ownership protocol recovers after that database replacement.

Remaining hardware qualification includes other guest failures, unavailable
callback delivery after preparation, Ironic restart/database/publication loss,
and deletion at other boundaries such as disk restoration and artifact cleanup.
Independently updated component combinations and other Redfish implementations
also need qualification. These checks and full O-Cloud Manager integration remain
separate from the successful tests above.
