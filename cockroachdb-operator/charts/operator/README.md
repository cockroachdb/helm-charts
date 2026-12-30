<!--- Generated file, DO NOT EDIT. Source: build/templates/cockroachdb-operator/charts/operator/README.md --->
# Operator Helm Chart

This is a subchart for installing the CockroachDB operator.

## Prerequisites

* Kubernetes 1.30 or higher; see the [Kubernetes compatibility matrix](../../README.md#kubernetes-compatibility) for tested versions.
* Helm 3.0 or higher
* Create a namespace to perform the operations against. In this case, we are using `cockroach-ns` namespace.
* If you want to secure your cluster to use TLS certificates for all network communications, [Helm must be installed with RBAC privileges](https://helm.sh/docs/topics/rbac/) or else you will get an "attempt to grant extra privileges" error.

Set the environment variables:

``` shell
export CRDBOPERATOR=crdb-operator
export NAMESPACE=cockroach-ns
```

## Notes

All the Helm commands below use the local chart folder after checking out this
repository. You can also use the published charts listed in the
[installation overview](../../README.md#supported-installation).
Install the operator and CockroachDB charts as separate releases
(installing the umbrella chart directly is unsupported).

## Installation
- Update `cloudRegion` accordingly in [`operator/values.yaml`](/cockroachdb-operator/charts/operator/values.yaml). This value must be same as the current region provided under regions section at [`cockroachdb/values.yaml`](/cockroachdb-operator/charts/cockroachdb/values.yaml).

```
  cloudRegion: us-central1
```

```shell
$ helm install $CRDBOPERATOR ./cockroachdb-operator/charts/operator -n $NAMESPACE
```

## Install without Helm

Non-Helm users can install the operator from the checked-in Kubernetes manifests.
See [`manifests/README.md`](manifests/README.md) for the CRDs, rendered operator
manifest, direct `CrdbCluster` examples, configuration guidance, and `kubectl`
install order.

## OpenShift

OpenShift 4.17 or later is supported, with operator v1.3.0 or later. Versions 4.14 to 4.16 may work,
but we don't test them. How you install the operator depends on where you start:

| Starting point | Operator installation |
|---|---|
| New cluster | This chart, or the certified operator from OperatorHub. |
| [Cluster run by the legacy operator](../../../docs/migration/operator/controller_migration.md#openshift) | This chart or the [manifests](manifests/README.md). The OperatorHub version can't run this migration. You can move to it afterwards. |
| [Cluster installed with the legacy Helm chart](../../../docs/migration/helm/controller_migration.md#openshift) | This chart, or OperatorHub. |

Whichever way you install the operator, create and manage the database with the
[CockroachDB chart](../cockroachdb/README.md) or a `CrdbCluster` manifest.

### Install with this chart

Turn on `openshiftSCCCompatibility` before you create the first cluster:

```shell
$ helm install $CRDBOPERATOR ./cockroachdb-operator/charts/operator -n $NAMESPACE \
  --set openshiftSCCCompatibility=true
```

OpenShift then assigns the user and group IDs of the CockroachDB pods, and the pods run under the
`restricted-v2` SCC. Things to know:

- The data volumes need storage that applies `fsGroup`. Check `fsGroupPolicy` on the `CSIDriver` of
  your storage class. `File` and `ReadWriteOnceWithFSType` work. `None`, NFS and `hostPath` don't,
  and pods fail with permission denied on the data directory.
- Leave `runAsUser`, `runAsGroup` and `fsGroup` out of `podTemplate`. A pod with its own `runAsUser`
  isn't tied to `restricted-v2`, so its service account needs an SCC that allows that user.
- The setting applies to every cluster this operator manages. Changing it later doesn't restart
  existing pods.
- Leave it off on other Kubernetes platforms.

### Install from OperatorHub

Install the `cockroachdb-operator-v2` package from OperatorHub. The `cockroachdb-certified` package is
the legacy operator. The new one has the OpenShift and migration settings turned on and manages its
own webhook certificates. It differs from this chart in a few ways:

- It watches all namespaces. `watchNamespaces`, `appLabel` and the other values of this chart
  don't apply. Don't run it next to another CockroachDB Operator.
- It works only with `v1beta1` clusters and doesn't start while the `CrdbCluster` CRD still lists
  `v1alpha1` in `status.storedVersions`.
- It's certified for amd64 only.
- OperatorHub lists it on OpenShift 4.14 and every later version, including versions that we don't
  test. Try such a version on a test cluster first.
- The operator reads its region from the `topology.kubernetes.io/region` label on its node. If your
  nodes don't have that label, set the region on the Subscription:

  ```yaml
  spec:
    config:
      env:
        - name: CLOUD_REGION
          value: us-east-1
  ```

- Choose Manual approval for the Subscription if you want to decide when the operator is
  [updated](#update-the-operator-from-operatorhub).

### Update the operator from OperatorHub

With Automatic approval, OLM updates the operator as soon as a new version is in the catalog. With
Manual approval, OLM creates an InstallPlan and waits for you:

1. Check that your CockroachDB clusters are healthy and that no migration is running. Keep the
   CockroachDB version unchanged during the update.
2. Find the InstallPlan and review the versions it installs. It can also contain updates for other
   operators in the same namespace.

   ```shell
   $ kubectl get subscriptions.operators.coreos.com -n $NAMESPACE
   $ SUBSCRIPTION=<subscription-name>
   $ INSTALL_PLAN=$(kubectl get subscriptions.operators.coreos.com $SUBSCRIPTION -n $NAMESPACE \
       -o jsonpath='{.status.installPlanRef.name}')
   $ kubectl get installplans.operators.coreos.com $INSTALL_PLAN -n $NAMESPACE \
       -o jsonpath='{.spec.clusterServiceVersionNames}'
   ```

3. Approve it:

   ```shell
   $ kubectl patch installplans.operators.coreos.com $INSTALL_PLAN -n $NAMESPACE \
       --type merge -p '{"spec":{"approved":true}}'
   ```

4. Wait until the new CSV is `Succeeded` and the operator pods are ready. Then check that your
   CockroachDB pods are ready and accept SQL connections.

   ```shell
   $ kubectl get clusterserviceversions.operators.coreos.com -n $NAMESPACE
   $ kubectl rollout status deployment/cockroach-operator -n $NAMESPACE
   ```

### Before you upgrade OpenShift

Upgrade one thing at a time. Finish and check any operator, CockroachDB or migration change before
you upgrade OpenShift.

If the operator came from OperatorHub, also check that the catalog of the new OpenShift version has
the `cockroachdb-operator-v2` package. Each OpenShift version has its own catalog. If you mirror the
catalog, mirror the new one first. This lists the operator versions in the OpenShift 5.0 catalog
(requires `opm`, `jq` and a login to `registry.redhat.io`):

```shell
$ opm render registry.redhat.io/redhat/certified-operator-index:v5.0 \
    | jq -r 'select(.schema == "olm.bundle" and .package == "cockroachdb-operator-v2") | .name'
```

If your operator version isn't in the list, first update the operator to a version that is. A listed
version isn't always tested on that OpenShift version, so rehearse the upgrade on a test cluster.

If you still run the legacy operator, check the `cockroachdb-certified` package in the same way.
Version 2.18.7 is listed up to OpenShift 4.22, and 2.18.8 up to 5.0. Update to 2.18.8 before you
upgrade to 5.0. Before you upgrade to 5.1,
[migrate](../../../docs/migration/operator/controller_migration.md#openshift) to the CockroachDB
Operator.

After the OpenShift upgrade, check the Subscription, the operator pods and your CockroachDB clusters.

### Use the Red Hat images

The operator images are also certified in the Red Hat registry, for amd64 only. On arm64 nodes, use
the default images. Using the Red Hat images takes all four values, because `image` alone changes
only the operator:

```yaml
image:
  registry: registry.connect.redhat.com/cockroachdb
  repository: operator-v2
relatedImages:
  initContainer:
    repository: operator-v2-init-container
  inotifywait:
    repository: operator-v2-cert-reloader
```

### Mirrored and disconnected clusters

Mirror the operator, init container and cert reloader images, and set the values above to your
registry. The CockroachDB image is separate. It isn't part of the OperatorHub bundle either. Mirror
it as well and set it on the cluster, either by digest or by tag through an `ImageTagMirrorSet`. The
operator needs no extra environment variables for it, unlike the legacy operator.

To use a digest, get it from the Red Hat registry (requires `crane` and a login to
`registry.connect.redhat.com`):

```shell
$ crane digest registry.connect.redhat.com/cockroachdb/cockroach:<version>
```

Then set the mirrored image in the values of the CockroachDB chart:

```yaml
cockroachdb:
  crdbCluster:
    image:
      name: <your-registry>/cockroachdb/cockroach@<digest>
```

If you need certified images, pick a CockroachDB version that is listed in the
[Red Hat catalog](https://catalog.redhat.com/software/containers/cockroachdb/cockroach/596691854b339a3561489ac2).
The default version of the chart may not be there.

[`images.txt`](../../images.txt) lists the default images of the charts, and
[`mirror-images.sh`](../../../scripts/mirror-images.sh) copies them to your registry.

## Upgrade

Modify the required configuration in [`operator/values.yaml`](/cockroachdb-operator/charts/operator/values.yaml) and perform an upgrade through Helm:

```shell
$ helm upgrade $CRDBOPERATOR ./cockroachdb-operator/charts/operator -n $NAMESPACE
```

Upgrade the chart together with the operator image. Don't set a newer `image.tag` on an older chart,
because a new operator version can need permissions that the older chart doesn't grant. For example,
operator v1.3.0 needs access to EndpointSlices, which chart 1.2.0 doesn't have.

Don't use `--reuse-values` when you move to a new chart version. It keeps the image tags of the old chart. Without it and without
any `--set` or `-f`, Helm keeps the values you set before. If you change a value, pass your other
values again too.

### Helm 4 server-side apply

Helm 4 uses server-side apply by default for releases first installed with Helm
4. Normal installs and upgrades do not require any additional flags when
`CrdbCluster` changes are made through chart values. Manually changing a
Helm-managed `CrdbCluster` with `kubectl` or another tool can give that tool
field ownership and cause a later Helm 4 upgrade to report an SSA conflict. See
the CockroachDB chart's
[Helm 4 server-side apply guidance](../cockroachdb/README.md#helm-4-server-side-apply)
before using `--force-conflicts` or changing the release's apply mode.

## Uninstalling the Chart

To uninstall/delete the Operator cluster:

```bash
helm uninstall $CRDBOPERATOR -n $NAMESPACE
```

## Namespace Scoping

By default the operator watches all namespaces cluster-wide. You can restrict it to specific
namespaces using `watchNamespaces`.

The operator's own namespace and the namespaces it watches are independent. You can install the
operator into `cockroach-operator-system` and have it watch only `prod-a,prod-b`.

```yaml
# Global mode (default) — watches all namespaces.
watchNamespaces: ""

# Single namespace.
watchNamespaces: "prod"

# Multiple namespaces.
watchNamespaces: "prod-a,prod-b,prod-c"
```

### Use cases

- Side-by-side version testing: deploy operator v2.12 scoped to `staging` and v2.13 scoped to `prod`.
- Reconciliation scoping: limits which namespaces the operator reconciles, not which resources it
  can access. The cluster role still grants cluster-wide permissions regardless of this setting.
- Gradual rollouts: promote a new version namespace-by-namespace before making it global.

### Constraints

- Do not configure multiple operators to watch the same namespace. Both will reconcile the same
  clusters with no coordination, and different versions will fight each other with unpredictable results.
  Overlapping is only safe briefly during migrations when both operators run the same version.
- Run the same operator version across all scoped deployments. CRDs and webhooks are cluster-scoped
  and shared. If two operators register different CRD schemas, the last writer wins.
- Admission webhooks are not yet scoped to `watchNamespaces`. Every `CrdbCluster` in the cluster is
  validated by whichever operator's webhook is registered, regardless of which namespaces that
  operator watches. Only reconciliation is scoped.

### Migration: global to multiple scoped operators

1. Deploy the scoped operators. The global operator keeps running and both will reconcile the same
   clusters during this window. Only do this when all operators run the same version.
   ```bash
   helm install operator-prod ./cockroachdb-operator/charts/operator \
     --namespace cockroach-prod-operator --create-namespace \
     --set watchNamespaces="prod-a\,prod-b"

   helm install operator-staging ./cockroachdb-operator/charts/operator \
     --namespace cockroach-staging-operator --create-namespace \
     --set watchNamespaces="staging-a\,staging-b"
   ```

2. Verify the new operators are reconciling clusters correctly.

3. Uninstall the global operator. Helm removes its cluster-scoped resources automatically.
   ```bash
   helm uninstall $CRDBOPERATOR -n $NAMESPACE
   ```

   The operator creates admission webhook configurations at runtime. Verify that no stale global
   webhook configurations remain after the global operator is removed. Stale webhooks can continue
   to route admission or conversion traffic to the old operator service.

   ```bash
   kubectl delete validatingwebhookconfiguration cockroach-webhook-config --ignore-not-found
   kubectl delete mutatingwebhookconfiguration cockroach-mutating-webhook-config --ignore-not-found
   ```

Complete the migration quickly. Minutes to hours, not days.

### Migration: scoped to global

1. Deploy a global operator with `watchNamespaces: ""`.
2. Verify it reconciles all namespaces.
3. Uninstall each scoped operator. Helm removes their cluster-scoped resources automatically.
   ```bash
   helm uninstall operator-prod -n cockroach-prod-operator
   helm uninstall operator-staging -n cockroach-staging-operator
   ```

## Operator TLS Certificates (`selfSignedOperatorCerts`)

Controls who provisions the `cockroach-operator-certs` Secret used by the operator's webhook.

```yaml
# false (default): Helm generates certificates on each render, including GitOps syncs.
selfSignedOperatorCerts: false

# true: the operator provisions and owns the shared Secret.
# Each replica copies the same certificates into its Pod-local emptyDir.
selfSignedOperatorCerts: true
```

In operator-managed mode, certificates are created with a ten-year lifetime and persist
across Pod restarts. They are not automatically renewed. Replacing them requires deleting
the shared Secret and restarting all operator replicas so they load the replacement
certificates; plan for a brief webhook interruption.

With the default, each render creates a new CA and certificate, so every `helm upgrade` and
GitOps sync replaces the Secret and GitOps tools show a permanent diff. The operator reloads
the new certificates and updates its webhook CA bundles without a restart, but webhook calls
can fail briefly while each replica picks up the new Secret. For GitOps, use
`selfSignedOperatorCerts: true` so the certificates are created once and stay stable.

Before switching this flag on an existing installation, delete the `cockroach-operator-certs`
Secret and plan for a brief webhook interruption while it is recreated. Helm checks for an
incompatible existing Secret when it has cluster access. Render-only GitOps tools may not
report that error.

## Operator Pod Annotations and Labels

Use `podAnnotations` and `podLabels` to add metadata to the operator pods. Both default to empty,
and the Deployment selector is not affected by `podLabels`.

A common use is keeping a service mesh such as Istio from injecting a sidecar into the operator.
With a sidecar, the operator can start before the proxy is ready and fail its first call to the
Kubernetes API.

```yaml
podAnnotations:
  sidecar.istio.io/inject: "false"
podLabels:
  team: platform
```

To keep the operator in the mesh instead, have Istio start the proxy before the operator container:

```yaml
podAnnotations:
  proxy.istio.io/config: '{"holdApplicationUntilProxyStarts": true}'
```

To annotate the CockroachDB pods, use `cockroachdb.crdbCluster.podTemplate.metadata.annotations`
in the CockroachDB chart.

## Operator Resources and Scheduling

Use `resources` to configure requests and limits for the operator container, and
`nodeSelector`, `tolerations`, and `affinity` to control where its pods run.
The resource defaults remain requests of `500m` CPU and `1000Mi` memory, with limits
of `2000m` CPU and `4000Mi` memory. Scheduling settings default to empty.

For example, pass these operator chart values when installing or upgrading:

```yaml
resources:
  requests:
    cpu: 100m
    memory: 256Mi
  limits:
    cpu: "1"
    memory: 1Gi
nodeSelector:
  workload: operators
tolerations:
  - key: workload
    operator: Equal
    value: operators
    effect: NoSchedule
affinity:
  podAntiAffinity:
    preferredDuringSchedulingIgnoredDuringExecution:
      - weight: 100
        podAffinityTerm:
          labelSelector:
            matchLabels:
              app: cockroach-operator
          topologyKey: kubernetes.io/hostname
```

Unset resources keep these defaults on upgrades with `--reuse-values` too.
Set `resources: null` or `resources: {}` to omit all resource requests and limits, or set individual
entries to `null` to remove them. For example, `resources.limits.cpu: null` removes
the CPU limit while keeping the other defaults.

These values apply to the operator Deployment. Configure CockroachDB pod scheduling
through `cockroachdb.crdbCluster.podTemplate` in the CockroachDB chart.

## Split-Chart Node Reader RBAC

CockroachDB pod init containers read Kubernetes Node labels to derive locality, so the pod
ServiceAccount needs cluster-scoped node read permissions. In standalone installs, the
CockroachDB chart can create that RBAC itself.

In split-chart installs where tenants cannot create ClusterRoles or ClusterRoleBindings, the
platform team can pre-authorize the tenant CockroachDB ServiceAccounts through the operator chart:

```yaml
nodeReader:
  enabled: true
  subjects:
    - namespace: tenant-a
      serviceAccountName: crdb-cockroachdb
```

The listed ServiceAccount does not need to exist when the operator chart is installed. Kubernetes
applies the binding once the CockroachDB chart creates the ServiceAccount. The namespace and
ServiceAccount name must exactly match the CockroachDB chart values. If tenants override
`cockroachdb.crdbCluster.rbac.serviceAccount.name`, use that exact value here. For split-chart
installs, explicitly setting `serviceAccount.name` in the CockroachDB chart is recommended so the
platform-owned binding and tenant-owned ServiceAccount cannot drift.

If `nodeReader.name` is empty, the chart uses `cockroachdb-node-reader` in global mode. When
`watchNamespaces` is set, the default becomes `cockroachdb-node-reader-<operator-namespace>`
so multiple scoped operator releases do not try to own the same ClusterRole/ClusterRoleBinding.
Most installations should leave `nodeReader.name` empty. Set it explicitly only when the platform
requires a specific cluster-scoped resource name.

After this RBAC is installed by the platform, tenants can set
`cockroachdb.crdbCluster.rbac.nodeReader.create=false` in the CockroachDB chart.
Do not set `nodeReader.name` to the CockroachDB chart's generated node-reader name while
`cockroachdb.crdbCluster.rbac.nodeReader.create=true` because both Helm releases would try to own
the same ClusterRole/ClusterRoleBinding.

## Under-Replicated Ranges Check

Before advancing a rolling upgrade or scale-down, the operator checks cluster-wide replication
health so it does not take another node out of service while ranges are already under-replicated.

The check runs right before the operator starts a new pod eviction during a rolling upgrade and
before it starts a new node decommission during scale-down. It does not block a pod update or node
decommission that is already in flight.

If under-replicated ranges are present, or if the check cannot complete, the operator holds the next
disruptive step and retries later. Other reconciliation work can continue while scale-down is held.

The result is written to the `RangesUnderReplicated` condition on the `CrdbCluster`:

- `False` / `AllReplicated`: no under-replicated ranges were found.
- `True` / `UnderReplicated`: one or more ranges are under-replicated.
- `True` / `CheckError`: the check failed, so the operator fails closed.
- `False` / `CheckSkipped`: the check was bypassed by feature flag.

### Inspect cluster health manually

Use `cockroach node status --ranges` to inspect the same cluster-wide health
signals used by the operator:

```shell
kubectl exec <cockroachdb-pod> -n <namespace> -c cockroachdb -- \
  /cockroach/cockroach node status --ranges --format table --port 26257 \
  --certs-dir=/cockroach/cockroach-certs
```

The `ranges_underreplicated` column should be zero for every node, and the
`is_live` column identifies live nodes. This command handles access to the
system virtual cluster automatically, including on virtualized (UA) clusters.
For insecure clusters, replace `--certs-dir=/cockroach/cockroach-certs` with
`--insecure`.
See the [`cockroach node`
documentation](https://www.cockroachlabs.com/docs/stable/cockroach-node).

Prefer this command over querying `crdb_internal.kv_store_status` directly.
That table is an unsafe, system-only internal table. If Cockroach Labs Support
asks you to query it for diagnostics, CockroachDB 26.1 and later require
`allow_unsafe_internals` to be enabled in the same session. On a virtualized
(UA) cluster, explicitly target the system virtual cluster; otherwise the
connection can land on the default virtual cluster and the query will fail.

```shell
kubectl exec <cockroachdb-pod> -n <namespace> -c cockroachdb -- \
  /cockroach/cockroach sql --port 26257 --certs-dir=/cockroach/cockroach-certs \
  --database=cluster:system/defaultdb \
  --execute="SET allow_unsafe_internals = on; SELECT COALESCE(sum((metrics->>'ranges.underreplicated')::INT8), 0) FROM crdb_internal.kv_store_status;"
```

For CockroachDB versions older than 26.1, omit the `SET` statement because the
session variable may not exist. See the
[`crdb_internal` access guidance](https://www.cockroachlabs.com/docs/stable/crdb-internal).

Use the `skip-under-replicated-ranges-check` feature flag only as a recovery override when the
gate blocks the change needed to recover the cluster. Preserve any existing `spec.features`
entries when adding the override:

```yaml
spec:
  features:
    - skip-under-replicated-ranges-check
```

## Upgrading from a previous chart version

### What changes after upgrading

Cluster-scoped resources are renamed with a `cockroachdb-` prefix. In scoped mode they also include
the release namespace as a suffix. `<namespace>` below is the Helm release namespace (`-n` value).

| Resource | Old name | Global mode | Scoped mode |
|---|---|---|---|
| PriorityClass | `cockroach-operator` | `cockroachdb-operator` | `cockroachdb-operator-<namespace>` |
| ClusterRole | `cockroach-operator-role` | `cockroachdb-operator-role` | `cockroachdb-operator-role-<namespace>` |
| ClusterRoleBinding | `cockroach-operator-default` | `cockroachdb-operator` | `cockroachdb-operator-<namespace>` |

The Deployment selector and pod labels are unchanged (`app: cockroach-operator`) when upgrading
without modifying `appLabel`, so a normal `helm upgrade` works without `--force` and without any
downtime. Changing `appLabel` requires `helm upgrade --force` because the deployment selector is
immutable, which causes a brief operator restart.

### Step 1 — Run helm upgrade

```bash
helm upgrade $CRDBOPERATOR ./cockroachdb-operator/charts/operator -n $NAMESPACE
```

### Step 2 — Remove stale cluster-scoped resources

The new chart creates differently-named resources, so the old ones are orphaned. Remove them once
the operator is healthy:

```bash
kubectl delete priorityclass cockroach-operator
kubectl delete clusterrole cockroach-operator-role
kubectl delete clusterrolebinding cockroach-operator-default
```

Switching between global and scoped modes via `helm upgrade` does not leave stale resources. Helm
automatically handles the rename as part of the upgrade.
