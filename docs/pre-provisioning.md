# Automated IBI server preparation

This development workflow prepares a server with an IBI live ISO before the
normal ImageClusterInstall configuration workflow. It requires the matching
BMO, Ironic and Ironic runtime-image changes for concurrent virtual media.
Install the updated IBI-O CRD before deploying the new binaries. BMO uses
controller-owned annotations for its durable media ownership and does not
require a CRD change.

For an existing deployment, update the CRD through its Kustomize configuration
before restarting with the rebuilt image:

```bash
bin/kustomize build config/crd | \
  oc --kubeconfig /path/to/hub-kubeconfig apply -f -
```

The Kustomize patch adds `contracts.hive.openshift.io/clusterinstall: "true"`
to the CRD. Applying the generated base directly can remove this registration
label, causing Hive to reject ClusterDeployments that reference
`ImageClusterInstall`. Verify that Hive's `hive-supported-contracts` ConfigMap
includes the installer after the update. Applying this CRD-only configuration
preserves the existing deployment's installation-specific callback and TLS
settings.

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
`jq`, `curl`, `nmstatectl`, `nm-online`, `mount`, `udevadm` and `systemctl`; preparation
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

### Integration with ISO builders

The public Go package
`github.com/openshift/image-based-install-operator/pkg/preparation/bootstrap`
owns the generic guest assets. ISO builders can call `IgnitionOverride()` and
set the returned JSON string as `ignitionConfigOverride` in the installer's
`image-based-installation-config.yaml` before running
`openshift-install image-based create image`. This uses the installer's existing
ISO generation interface; a separate helper executable is not required in the
ISO build container.

The override adds the agent, two support units, and a drop-in file for the
installer's `install-rhcos-and-restore-seed.service`. It leaves the installer's
service definition and existing SSH configuration in place. The drop-in is a
storage file because the installer appends its own units after merging the
override. Adding another unit entry with the installation service's name at
that stage would create a duplicate.

Alternatively, `AddIgnition()` extends a complete generated Ignition, as used by
the development utility above. Choose one integration path for a given ISO.
Both paths install the same assets. The guest checks the effective installation
service type, including all drop-ins, before allowing disk preparation to start.
An unsupported service type fails preparation instead of reporting early success.

`bootstrap.ProtocolVersion` identifies the supported per-attempt configuration
and callback contract. It does not identify exact asset bytes. Consumers must
pin the Go module revision and retain the resulting ISO's digest. The bootstrap
assets contain no attempt token, callback URL, target identity or per-host network
settings; IBI-O supplies those in the configuration ISO at preparation time.

The installer interface and composition order were checked in its 4.22 source.
Unit tests validate the generated Ignition and exercise its merge before the
installer's service is appended. O-Cloud Manager integration and qualification
of an ISO built through this native override path remain separate work.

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
preparation.

### Ironic database-state loss

In the tested OpenShift Ironic image, the startup helper copies a bundled SQLite
template over the runtime database before starting Ironic. Retaining pod volumes
alone therefore does not prove retained-state recovery.

A separate November 30 test isolated database-state loss to the disposable target.
After confirming its preparation deployment was active and both ISOs were
attached, the test briefly paused its BMH reconciliation, placed only its Ironic
node in maintenance, and deleted that Ironic record through the API. It then
resumed BMH reconciliation. The BMH, DataImage, ICI, published ISO files, physical
power state and both mounted ISOs were retained. Other Ironic nodes were checked
before and after and remained unchanged. This models loss of one node's database
record; it is not a full Ironic container or pod restart.

Recovery failed in the tested implementation:

- BMO registered a replacement Ironic node with the ramdisk deploy interface,
  but did not restore its live ISO boot information, mandatory configuration
  requirement or deployment media identity.
- Adoption failed because the replacement node had no boot ISO or kernel/ramdisk
  information. A new Ironic node alone was insufficient to recover the deployment.
- IBI-O detected the BMO failure, revoked the callback token and requested
  power-off. BMO continued attempting adoption before reaching power management,
  leaving the ICI in `Stopping`, with the server still on and its media attached.
  Ownership and finalizers remained held; cleanup was not reported complete and
  normal IBI installation did not start.

This exposes a required recovery change, not a successful qualification. The
recovery contract and its regression tests must cover:

- Durable host, attempt, boot and configuration media identity sufficient to
  recover after Ironic loses its database, including a loss before BMO first
  observes successful attachment. Ironic's database and retained publication
  files cannot be the only ownership evidence.
- Reconstruction of the required Ironic boot/configuration settings without
  reprovisioning or interrupting a guest that is already running. If continuity
  cannot be proven, the controller must follow a safe failure/cleanup path.
- Power-off and teardown after adoption failure. Cleanup must verify release of
  the claimed media before acknowledging completion, and preserve unrelated or
  unidentifiable media rather than falling back to type-wide ejection.
- Database loss during boot, steady-state preparation and teardown; loss of
  publication files; and ICI deletion during recovery. A real container or pod
  restart must also be qualified separately from the targeted record-loss test.

A follow-up BMO/Ironic implementation adds a publication acknowledgement
barrier: Ironic publishes the images and holds deployment while BMO journals
the publication identity in Kubernetes annotations, before either ISO is
inserted or the host boots. Re-registration restores the original Ironic UUID,
source inputs and media identity. Shutdown bypasses failed adoption; selective
teardown can recover without downloading sources. Later power-on and reboot
requests also require the acknowledged media identities. This adds no Metal3
CRD fields or RBAC permissions and needs no IBI-O implementation change.

The follow-up has unit coverage for database-record loss, lost publications,
partial insertion while off, preservation of a running guest and unrelated
media, failed journal writes, actual conductor deployment hold, and shutdown
after adoption failure. At that point these were unit-test results; the
implementation still required matching rebuilt images and a fresh journaled
hardware test. An old prototype attempt without the journal cannot infer its
lost ownership from occupied BMC slots; restoring a verified pre-fault backup
for test cleanup must not be counted as automatic recovery.

The first journaled lab attempt on December 1 did not reach boot. Ironic
published the images and BMO persisted their identity, but the node API
rejected the acknowledgement PATCH while in `deploy hold`. The attempt timed
out with the server off and both media slots empty; no database-loss fault was
injected. Reviewing that path also found that ordinary `unhold` waits for an
agent heartbeat and held-deployment cancellation requires `abort`.

The follow-up correction restricts held-state PATCH access to the matching
acknowledgement and teardown intent, explicitly schedules the agentless ramdisk
continuation, retries interrupted unhold transitions and uses `abort` for
cancellation. Regression tests exercise the node HTTP API and actual conductor
state transitions, in addition to BMO's provider calls.

A subsequent December 1 run with rebuilt images verified the acknowledgement
and agentless continuation on hardware. After the preparation service started,
the test removed only the target's Ironic record while preserving its BMH,
DataImage, ICI, published files, power and inserted media. BMO recreated the
original Ironic UUID, restored frozen inputs and the journaled media identity,
and completed adoption in approximately 30 seconds. The live guest's boot ID,
preparation-service invocation ID and service start time remained unchanged;
preparation continued without a reboot. The other Ironic node remained
unchanged. This qualifies isolated record loss with retained publications,
not a complete Ironic pod restart or publication-file loss.

That run later reached its configured 15-minute deadline while
`coreos-installer` was writing the disk. The controller shut the target down,
released both preparation ISOs and ownership, and removed its artifacts
without manual media changes or a finalizer bypass.

A repeat with a 40-minute timeout also recovered the original Ironic record
without changing the running guest's identity. Disk preparation and seed
restoration succeeded, and image precaching started. The guest subsequently
reported an authenticated failure. IBI-O kept normal installation gated and
completed shutdown and media cleanup without intervention. The precise guest
error was not captured before automatic shutdown removed access to its live
journal.

A diagnostic repeat without record-loss injection streamed the guest journal
before cleanup. Disk preparation and seed restoration succeeded, and 144 of
145 images were pulled. The remaining Intel SR-IOV FEC operator bundle at
`registry.connect.redhat.com/intel/sriov-fec-operator-bundle` was rejected with
`denied: Token rejected by upstream registry`, including after five guest pull
attempts. Reading that same manifest from the workstation using the current
pull-secret file produced the same rejection. Credential fingerprints confirmed
that the guest's entry for this registry matched the current file and hub
namespace; no credential values were exposed in the comparison.

The guest's real failure callback gated normal installation, and controller
cleanup again left the server off with no preparation media inserted and its
deployment ownership released. The failed ICI retains its host reservation and
frozen inputs until deletion; attempt credentials, cache and published ISOs
were removed. The callback currently carries the terminal result rather than
guest error details, so collect guest logs before automatic cleanup when
investigating a preparation failure.

After upstream registry access was repaired, the previously rejected manifest
could be read using the unchanged credentials. A fresh standalone test with a
40-minute preparation budget repeated target-only Ironic record loss while the
live preparation service was running. The original Ironic UUID, media journal,
guest boot ID, service invocation and service start time were preserved during
recovery. The same attempt then restored the seed, successfully pulled all
145 images and delivered its authenticated success callback.

The controller revoked the callback token, shut the live environment down,
released its preparation media and removed attempt artifacts and ownership
before normal IBI installation. The same ICI completed installation to a
healthy 4.22.15 cluster, with a Ready node, matching cluster ID and a new disk
boot identity. The source cluster remained unchanged. No manual media changes,
status fabrication or finalizer bypass were needed in this run. This qualifies
isolated record loss with retained publications through ordinary standalone
IBI installation; it does not include O-Cloud Manager provisioning.

A later December 1 run sent SIGTERM to Ironic's master process during active
disk preparation. Its container restarted through the unchanged startup path
with default SQLite database initialization. Container IDs and restart
counters confirmed one Ironic container restart while the pod, HTTP server
and published ISOs remained in place. No individual database records were
manually deleted in this test.

BMO restored the target's original Ironic UUID and journaled media identity,
and adoption preserved the live guest's boot ID, preparation-service invocation
and start time. The same attempt pulled all 145 images, delivered its real
success callback, released preparation artifacts and completed normal IBI
installation to a healthy 4.22.15 cluster.

Because database initialization affects every Ironic record, the ordinary
source host was also automatically re-registered and adopted, with a new Ironic
UUID. Its BMH spec and annotations, physical power and reset marker (allowing
observed second-level BMC timestamp jitter), and fulfilled source
ProvisioningRequest remained unchanged. The test issued no
source-host patches or BMC power commands. This qualifies the exercised
container restart with database recreation and retained publications; whole-pod
replacement and publication-file loss remain separate tests.

Remaining hardware qualification includes other guest failures, unavailable
callback delivery after preparation, whole-pod replacement and publication loss,
and additional deletion boundaries such as disk restoration and artifact cleanup.
Independently updated component combinations and other Redfish implementations
also need qualification. These checks and full O-Cloud Manager integration
remain separate from the successful standalone tests.

## Creation gate for an external orchestrator

An orchestrator that supplies `spec.preProvisioning` after SiteConfig creates
an ImageClusterInstall must set the following annotation **at creation**:

```yaml
metadata:
  annotations:
    imageclusterinstall.extensions.hive.openshift.io/preparation-required: "true"
```

IBI-O reports `PreparationConfigurationPending` through `PreProvisioningCompleted`
and `RequirementsMet` while configuration is absent. It performs no ordinary
installation, host or media operations and starts no preparation attempt timeout.
The orchestrator must bound configuration delivery separately. Supply the complete
`spec.preProvisioning` object in one guarded patch to release the wait. Invalid
configuration remains blocked; the annotation must remain present for the ICI's
lifetime, including on subsequent SiteConfig renders. Admission rejects its
removal or a value other than `"true"`. Recorded preparation progress also keeps
the controller from falling through to ordinary installation if the annotation
is unexpectedly absent.

Deleting an ICI cancelled before preparation starts removes its finalizer without
changing its referenced BMH or DataImage. Once preparation starts, existing attempt
ownership and cleanup apply. ICIs with neither preparation configuration nor the
creation marker retain the ordinary IBI workflow.

This is the provisional configuration-delivery option for CNF-30312. It avoids a
new ClusterInstance API field and can be revisited after maintainer discussion.
It does not remove the requirement to qualify shared SiteConfig field ownership
and preparation cleanup ordering before integrated deployment.

A configuring orchestrator must include `preProvisioning.expectedHostUID` in the
atomic configuration patch. Resolve it from the allocated BareMetalHost and
verify the intended host reference before supplying configuration. IBI-O rejects
a replacement BMH with the same name before starting preparation. This field
requires the matching updated ICI CRD, in addition to the controller image.
Standalone ICIs without a creation gate may omit it; attempts still bind the
observed host UID, BMC address and boot MAC before performing host operations.

`status.preProvisioning.phase: Completed` checkpoints media teardown. External
consumers must wait for `PreProvisioningCompleted=True`, which also acknowledges
release of the preparation host claim, before starting normal install timing.
