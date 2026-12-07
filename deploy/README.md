# Deployment RBAC and hostpath e2e

## One shared RBAC manifest

[`rbac.yaml`](rbac.yaml) is the only maintained RBAC manifest for the AIO
sidecars. Users and the hostpath e2e deployment apply this same file:

```bash
kubectl apply -f deploy/rbac.yaml
```

It contains five resources:

- ServiceAccount `csi-sidecars` in `default`.
- ClusterRole `csi-sidecars-runner` and its ClusterRoleBinding.
- Role `csi-sidecars-cfg` in `default` and its RoleBinding.

Configure the driver workload with `serviceAccountName: csi-sidecars`. The
manifest installs permissions only, not a CSI driver or controller Deployment.
It combines the existing attacher, provisioner, resizer, snapshotter, and
health-monitor permissions. Leadership leases, CSIStorageCapacity publishing,
and ReplicaSet owner lookup remain namespace-scoped. It does not grant Secret
or ReferenceGrant access; add narrowly scoped permissions if required by your
driver or enabled features.

For another namespace, update the ServiceAccount, Role and RoleBinding
`metadata.namespace`, all binding subjects' `namespace`, and the workload
namespace consistently. Passing `kubectl -n` alone does not override explicit
namespaces in this file. Use distinct resource names/bindings when deploying
independent CSI installations into the same cluster.

### Manual maintenance

When updating upstream controller code, enabled features, or the health-monitor
image, review the permission changes and edit **only `deploy/rbac.yaml`**. Do not
retain per-controller upstream RBAC copies or a separate e2e variant. Neither
`sync.sh` nor deployment regenerates, downloads, or selects RBAC by version or
image tag. The previous `CSI_*_RBAC` and `UPDATE_RBAC_RULES` settings are unused.

The hostpath script references this file directly; its workload YAML does not
contain another ServiceAccount or RBAC bindings. Changes therefore take effect
for both user deployments and e2e without synchronization between copies.

### Upgrading an existing deployment

Apply the shared RBAC before rolling the workload to ServiceAccount
`csi-sidecars`. `kubectl apply` does **not** delete resources from older
manifests. After confirming that no workloads use the old per-controller
accounts or `csi-hostpathplugin-sa`, manually remove their obsolete bindings,
roles, and accounts as appropriate. Do not delete roles that other CSI
installations still use, or remove the shared RBAC while workloads reference it.

## Kubernetes 1.31 hostpath test deployment

`kubernetes-1.31/` is the legacy fixture selected by `.prow.sh`.
`release-tools/prow.sh` discovers its `deploy.sh`, loads the commands declared
by the root `Makefile`, and invokes it before running the storage tests.

The script applies `deploy/rbac.yaml`, rewrites configurable upstream image
references, deploys the hostpath manifests, retargets the snapshot-controller to
the locally built image, and waits for each StatefulSet rollout with a
five-minute timeout. An empty StatefulSet selection is an error. Failures retain
workload, shared-RBAC, and pod-log diagnostics. When `CSI_PROW_TEST_DRIVER` is set,
it writes the storage test configuration there and pins `ClientNodeName` to the
node hosting the driver.

| File under `kubernetes-1.31/` | Contents |
| --- | --- |
| `hostpath/csi-hostpath-driverinfo.yaml` | The `CSIDriver` object for `hostpath.csi.k8s.io`. |
| `hostpath/csi-hostpath-plugin.yaml` | Single-replica hostpath StatefulSet using the shared `csi-sidecars` ServiceAccount. |
| `hostpath/csi-hostpath-snapshotclass.yaml` | The `VolumeSnapshotClass` selected by the tests. |
| `hostpath/csi-hostpath-testing.yaml` | Test-only `socat` StatefulSet and NodePort service exposing `csi.sock`. Do not install in production. |
| `test-driver.yaml` | Storage-test capabilities copied to `CSI_PROW_TEST_DRIVER`. |

The plugin StatefulSet runs the hostpath driver, node-driver-registrar,
livenessprobe, health monitor, and one `csi-sidecars` container running all four
AIO controllers. Upstream images can be redirected using the registry/tag
variables documented in `deploy.sh`; these overrides do not change RBAC.

The cluster-wide snapshot-controller is separate from the AIO sidecars and this
shared RBAC. `.prow.sh` installs its CRDs, RBAC, and Deployment from the
committed `pkg/snapshotter/` snapshot, using the locally built
`snapshot-controller:csiprow` image. When the Deployment exists, `deploy.sh`
confirms that image and waits for its rollout before the e2e tests.

The versioned hostpath manifests are an e2e fixture, not a production deployment.

In the Prow test cluster, the deployment first starts the four standalone
sidecars from the original hostpath fixture and waits for them to hold their
Leases. It then scales the StatefulSet to zero, waits for the old Pod to be
deleted, and deploys AIO. Before CSI sanity and storage E2E begin, the script
checks that migration is finalized and that each original Lease was taken over
once and released.

### Migrating from individual controller sidecars

Start AIO with `--leader-election`. It uses one Lease named
`csi-sidecars-<driver>` in the leader-election namespace, with the driver name
sanitized as in the individual sidecars. Without that flag, the single-replica
mode has no Lease migration guard.

For a forward RollingUpdate of a Deployment, pass `--legacy-rollout-selector`
on every new AIO replica. The selector must match **all old ReplicaSets and
Pods for the controllers being migrated**, including standbys, in the AIO
Pod's namespace. It must exclude the new revision. For example, if the
Deployment already selects `app=csi-controller`, add `sidecar-mode: aio` to
the new Pod template's labels and use these AIO container settings:

```yaml
args:
  - --controllers=attacher,provisioner,resizer,snapshotter
  - --leader-election
  - --legacy-rollout-selector=app=csi-controller,sidecar-mode!=aio
  - --http-endpoint=:18080
readinessProbe:
  httpGet: {path: /healthz/leader-election, port: 18080}
livenessProbe:
  httpGet: {path: /healthz/leader-election, port: 18080}
```

Before upgrading, check the selection with
`kubectl -n <namespace> get rs,pods -l 'app=csi-controller,sidecar-mode!=aio'`.
For a single old revision, `app=csi-controller,pod-template-hash=<old-hash>`
also selects its existing ReplicaSet and Pods using Kubernetes' built-in labels.
Apply the updated RBAC so AIO can list ReplicaSets and Pods there. During the
rollout a new Pod can pass both probes while the old leader continues working.
AIO waits for every selected ReplicaSet to observe zero desired replicas and
for every selected Pod to disappear, including terminating Pods. It then enters
the shared election and migrates the old Leases. Reconciliation pauses between
the last old leader stopping and the new leader starting its controllers.
The probe reports election health on both leaders and standbys. Check the
completion annotation, the current holder, and its renewals to verify handoff.

If the selector is omitted, stop all old replicas before starting AIO. In
either workflow, keep legacy workloads from being recreated after handoff.

All AIO replicas for the same driver and leader-election namespace share that
Lease and must use the same `--controllers` set. Only the elected replica runs
its selected controllers. To run separate controller groups for the same
driver, give each group a different `--leader-election-namespace` and grant its
ServiceAccount Lease access there. If the legacy Leases live in another
namespace, set `--legacy-lease-overrides` as described below.

On its first election, the AIO leader temporarily acquires the selected old
controllers' Leases through normal leader election, writes
`aio.csi.k8s.io/migration-status: completed` on the AIO Lease, releases the old
Leases, and then starts the controllers. A temporary
`aio.csi.k8s.io/migration-release-pending` annotation makes a later leader
repeat the check if release verification or finalization fails. It exits and
retries on the next container restart if an old holder is still active or a
Lease operation fails.
Never delete an active Lease to force migration. The completion annotation is a
record of the first check, not protection against old sidecars restarting.

The default old Lease names are `external-attacher-leader-<driver>`, `<driver>`,
`external-resizer-<driver>`, and `external-snapshotter-leader-<driver>` for
attacher, provisioner, resizer, and snapshotter respectively. The driver name
is sanitized as in each individual sidecar. All default to the AIO
leader-election namespace. Check the actual names and namespaces in the old
deployment; for differences, pass overrides such as
`--legacy-lease-overrides=attacher=storage/old-attacher,resizer=storage/old-resizer`.
Grant the AIO ServiceAccount Lease access in every overridden namespace.

To roll back, stop every AIO replica and confirm its process has terminated,
remove both migration annotations from the AIO Lease, then restore the old
sidecars. Keep AIO stopped while the old sidecars run. Clear the annotation
again before migrating a different set of controllers. Existing PVs, PVCs,
VolumeAttachments, and snapshots do not need to be deleted.

### Running the tests locally

```bash
python3 -B -m unittest discover -s tools/scripts -p 'deploy_test.py'
```

The `(block volmode)` and `(allowExpansion)` e2e patterns need loop devices,
because the hostpath driver backs those volumes with `losetup`. Under Podman
that requires a rootful machine whose `loop` module was loaded with `max_loop`
greater than zero; a rootless node container cannot create `/dev/loopN` nodes.
