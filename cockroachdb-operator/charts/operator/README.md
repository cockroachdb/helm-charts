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
bundle, direct `CrdbCluster` examples, configuration guidance, and `kubectl`
install order.

## OpenShift SCC compatibility

These instructions cover OpenShift 4.14 or later and the certified bundle
distributed through the Red Hat catalog in OpenShift OperatorHub. The bundle
already sets `OPENSHIFT_SCC_COMPATIBILITY=true`. On other Kubernetes platforms,
leave the SCC setting disabled even if you use OLM.

| Starting point | Operator installation on OpenShift |
|---|---|
| Fresh `v1beta1` cluster | Install the certified bundle from OperatorHub once available, or install the operator chart with SCC compatibility enabled before creating the cluster. |
| [Legacy `v1alpha1` operator migration](../../../docs/migration/operator/controller_migration.md#openshift) | Start with the operator chart or standalone manifests and enable SCC compatibility before migrating. You can switch to the certified bundle after migration and CRD storage-version cleanup. |
| [Helm StatefulSet migration](../../../docs/migration/helm/controller_migration.md#openshift) | Use the certified bundle from the start once available, or enable SCC compatibility on the Helm-installed operator before migrating. |

For a Helm-installed operator, set `openshiftSCCCompatibility: true` in the
operator chart values or pass `--set openshiftSCCCompatibility=true`. Use an
operator image released after `v1.2.0` that supports the setting. It applies to
every workload the operator manages. Changing it on a running operator does
not roll existing pods.

When OLM manages the operator, you can still manage the database workload with
the separate [CockroachDB workload chart](../cockroachdb/README.md).

With the setting enabled, the operator leaves `runAsUser`, `runAsGroup` and
`fsGroup` unset by default. The `restricted-v2` SCC assigns a UID and fsGroup.
The operator pins CockroachDB pods to `restricted-v2` unless the pod template
specifies `runAsUser` or sets its own `openshift.io/required-scc` annotation.
Verify that your data PVCs support applying fsGroup before using this mode.

## Upgrade

Modify the required configuration in [`operator/values.yaml`](/cockroachdb-operator/charts/operator/values.yaml) and perform an upgrade through Helm:

```shell
$ helm upgrade $CRDBOPERATOR ./cockroachdb-operator/charts/operator -n $NAMESPACE
```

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
helm upgrade $CRDBOPERATOR ./cockroachdb-operator/charts/operator -n $NAMESPACE --reuse-values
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
