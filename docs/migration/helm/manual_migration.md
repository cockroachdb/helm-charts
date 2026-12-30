## Migrate from a Helm StatefulSet to the CockroachDB Operator

Use the [controller migration](controller_migration.md) unless your deployment requires the
manual path. Rehearse on a separate cluster with similar configuration first. Do not upgrade
the CockroachDB Operator or change cluster configuration during migration. Complete or roll back first.

This guide migrates an existing CockroachDB cluster managed by the StatefulSet-based Helm
chart to the CockroachDB Operator. The process preserves the existing PVCs and replaces one
StatefulSet pod at a time with a `CrdbNode`. Cluster capacity is temporarily reduced by one
node during each replacement.

Before starting, confirm that all CockroachDB pods are Running and Ready and that no upgrade,
scale operation, or rolling restart is in progress. Keep the original chart version and values
available for rollback. Before starting, review
[resources to preserve before Helm adoption](controller_migration.md#resources-to-preserve-before-helm-adoption).
The same-release upgrade can delete source resources that the new chart does not render.

## Limits of the migration helper

The helper doesn't make the checks that the controller makes. See the
[compatibility table](controller_migration.md#compatibility) for what can be migrated, and check
these points yourself:

- **Start flags.** The helper drops `--log`, `--log-dir` and the other `--log-*` flags. It also can't
  carry over a flag without a value, such as `--disable-cluster-name-verification`, or one that runs
  a command, such as `--locality=$(curl ...)`. Review `startFlags` in
  each `crdbnode-*.yaml` before you apply it, not only in `values.yaml`. If you use such flags, the
  controller migration is the better choice.
- **Locality.** The helper doesn't carry over `--locality`. The new nodes get only `region` and `zone`,
  from the `topology.kubernetes.io` labels of their Kubernetes nodes. To keep your locality, add the
  old `--locality` to `startFlags.upsert` in every `crdbnode-*.yaml` and in `values.yaml`.
- **Locality after adoption.** Adoption restarts the pods one at a time. Unless `--locality` is in
  `startFlags.upsert`, the nodes then get `region` and `zone` with a `<cloudProvider>-` prefix. Set
  `cockroachdb.crdbCluster.noCloudPrefixedLocalities` to `true` to leave the prefix out.
- **cert-manager.** The helper recognizes only Certificates called `<name>-node` and
  `<name>-root-client`. If yours have other names, don't run `migrate-certs`. Add the
  [join names](controller_migration.md#before-you-begin) to your node Certificate instead, and create
  the ConfigMap `<name>-ca-secret-crt` with your CA certificate under `ca.crt` before you replace a
  node. Without it, the new pods don't start.
- **WAL failover.** The path in `--wal-failover` has to be the mount path of the failover volume. See
  [how to change it](controller_migration.md#wal-failover-path). Check `walFailoverSpec.path` in the
  generated files.
- **Physical cluster replication.** Migrate the primary and the standby separately. See
  [physical cluster replication](controller_migration.md#physical-cluster-replication).
- **Legacy operator in the same Kubernetes cluster.** Its webhooks have to use `matchPolicy: Exact`
  before you apply the CrdbCluster. See
  [how to set it](../operator/controller_migration.md#how-webhook-isolation-works). Install the
  CockroachDB Operator with `migration.enabled=true` and `appLabel=cockroachdb-operator`.

## Insecure clusters

Keep the source TLS mode throughout migration and adoption. For insecure clusters, the
exported values disable TLS and all certificate modes. If editing values yourself, set
`cockroachdb.tls.enabled`, `cockroachdb.tls.selfSigner.enabled`,
`cockroachdb.tls.certManager.enabled` and
`cockroachdb.tls.externalCertificates.enabled` to `false`. Disabling TLS alone fails
because the self-signer defaults to enabled.

Do not enable TLS on this running cluster later. Changing TLS mode is unsupported and
can leave the cluster unhealthy and unrecoverable. Check pod readiness and SQL through
the original public Service with `--insecure` after adoption or rollback.

## Certificates and renewal

Verify custom certificate DNS and IP names before and after running the migration helper.
The manual helper has separate certificate handling from the controller. Do not assume that
controller certificate-preservation behavior applies to this path.

`migrate-certs` regenerates the node certificate with the join-service DNS names the operator
requires and keeps the DNS/IP SANs of the existing node certificate in `<name>-node-secret`.
It logs the names it carries over. It also reissues the root client certificate alongside
the node certificate. `--client-duration` defaults to `--node-duration`.

Review the generated TLS values before chart adoption. Recognized legacy self-signer
sources retain automatic rotation, existing certificate lifetimes and DNS/IP SANs. Other
sources stay externally managed unless cert-manager is explicitly detected. A CA key
without the chart signer annotations or explicit provided-CA settings in the source Helm
release does not enable rotation in exported values.
Custom node or client Secret names also stay external. Keep the existing CA and verify
how renewal will continue. Do not delete the node/client Secrets
that the new pods still use. See
[certificate management after adoption](controller_migration.md#check-certificate-management-after-adoption)
for the CA ConfigMap references to check before cleaning up old resources.
The manual Helm path already uses `<name>-ca-secret-crt`. The controller path initially
uses `<name>-ca-crt` and changes that reference during self-signer adoption.

The key layout and CA steps in
[legacy chart TLS options](controller_migration.md#legacy-chart-tls-options) apply here too.
Rewrite `tlsSecret: false` Secrets with `tls.crt`, `tls.key` and `ca.crt` keys. For
`selfSigner.caProvided`, export preserves the supplied CA name and rotation setting from
the matching source Helm release in default Secret storage. The helper needs `get` and
`list` access to Secrets in that namespace. Review those values before
adoption. The manual helper supports the `tls.enableSighupRotation` projected volume and
keeps its node Secret name. With cert-manager or external certificates, the CA ConfigMap
isn't refreshed after a CA renewal. Update it yourself before nodes pick up certificates
signed by the new CA.

## Review exported start flags

Before chart adoption, review `cockroachdb.crdbCluster.startFlags.upsert` in the generated
values. Preserved flags, including `--join`, override operator defaults. You can change or
remove them after migration when they are no longer needed. Before removing a join override,
verify the region namespaces, DNS domains, join Service connectivity and certificate names.
Changes can trigger a rolling restart, so check readiness and SQL connectivity afterward.

## Prepare the migration helper

Build the migration helper and add the `bin` directory to your `PATH`:

```
make bin/migration-helper
export PATH=$PATH:$(pwd)/bin
```

Export environment variables for the current deployment:

```
# STS_NAME refers to the cockroachdb statefulset deployed via helm chart.
export STS_NAME="crdb-test-cockroachdb"

# NAMESPACE refers to the namespace where statefulset is installed.
export NAMESPACE="default"

# RELEASE_NAME refers to the release name of the installed Helm chart release.
export RELEASE_NAME=$(kubectl get sts $STS_NAME -n $NAMESPACE \
  -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-name}')

# ORIGINAL_CHART is the same chart source and version used by the current release.
export ORIGINAL_CHART="./cockroachdb-legacy"

# CLOUD_PROVIDER is the cloud vendor where the Kubernetes cluster runs.
# Supported values include gcp, aws, and azure.
export CLOUD_PROVIDER=gcp

# REGION corresponds to the cloud provider's identifier of this region.
# It must match the "topology.kubernetes.io/region" label on Kubernetes
# Nodes in this cluster.
export REGION=us-central1
```

Back up the release values and StatefulSet before making changes:

```bash
mkdir -p backup
helm get values $RELEASE_NAME -n $NAMESPACE -o yaml > backup/values.yaml
kubectl get statefulset $STS_NAME -n $NAMESPACE -o yaml > backup/statefulset-$STS_NAME.yaml
```

Next, migrate the TLS certificates. The CockroachDB Operator uses different certificate Secret
and ConfigMap names from the StatefulSet-based chart. The `migrate-certs` command generates and
uploads the required resources:

```
bin/migration-helper migrate-certs --statefulset-name $STS_NAME --namespace $NAMESPACE
```

Generate a manifest for each CrdbNode and the CrdbCluster from the current StatefulSet. The
generated resources retain the pod and PVC names, allowing operator-managed pods to reuse the
existing storage without replicating data into empty volumes:

```
mkdir -p manifests
bin/migration-helper build-manifest helm \
  --statefulset-name $STS_NAME \
  --namespace $NAMESPACE \
  --cloud-provider $CLOUD_PROVIDER \
  --cloud-region $REGION \
  --output-dir ./manifests
```

Create the PriorityClass required by the generated resources before replacing any pods:

```
kubectl get priorityclass crdb-critical >/dev/null 2>&1 || \
  kubectl create priorityclass crdb-critical --value 500000000
```

If the PriorityClass already existed, reuse it and do not delete it during rollback.

Next, install the CockroachDB Operator. `cloudRegion` must match the region generated in
`manifests/values.yaml`, and `watchNamespaces` limits this operator to the migrated cluster's
namespace:

```
helm upgrade --install crdb-operator ./cockroachdb-operator/charts/operator \
  --namespace $NAMESPACE \
  --set watchNamespaces=$NAMESPACE \
  --set cloudRegion=$REGION \
  --wait
```

Before the first scale-down, run the health check below as well, and save the locality of every node:

```bash
kubectl exec $STS_NAME-0 -n $NAMESPACE -c db -- \
  sh -c 'tr "\0" "\n" < /proc/1/cmdline' | grep -A1 -e '--locality'
```

For each CockroachDB pod, scale the StatefulSet down by one replica. For example, first scale a
three-node StatefulSet down to two replicas:

```
kubectl scale statefulset/$STS_NAME --replicas=2 -n $NAMESPACE
```

Then create the crdbnode corresponding to the Statefulset pod you just scaled down:

```
kubectl apply -f manifests/crdbnode-2.yaml
```
> ⚠️ If you want to rollback follow [rollback section](#rollback-plan-in-case-of-migration-failure).

Wait for the new pod to become ready. If it doesn't, check the CockroachDB operator logs for errors.

Don't stop with a node missing. If a CrdbNode can't be applied or its pod won't become ready, fix it
or roll that one node back first.

Before replacing the next replica, verify that every `ranges_underreplicated` value is zero and
that the expected nodes are live. Use a pod that was already replaced, for example the first one:

```bash
kubectl exec $STS_NAME-2 -n $NAMESPACE -c cockroachdb -- \
  /cockroach/cockroach node status --ranges --format table \
  --certs-dir=/cockroach/cockroach-certs
```

For insecure clusters, replace `--certs-dir=/cockroach/cockroach-certs` with `--insecure`.
`cockroach node status --ranges` targets the system virtual cluster automatically. For the
direct SQL alternative and its `allow_unsafe_internals` and UA routing requirements, see
[Inspect cluster health manually](../../../cockroachdb-operator/charts/operator/README.md#inspect-cluster-health-manually).

On a TLS cluster, the source pods don't have a root client certificate. Before the first replacement,
read the metrics of every source pod instead, because each one counts only the ranges it leads:

```bash
kubectl port-forward $STS_NAME-0 8080 -n $NAMESPACE
# In another terminal. Use http for an insecure cluster.
curl -sk 'https://localhost:8080/_status/vars?cluster=system' \
  | grep -E '^(ranges_underreplicated|liveness_livenodes)'
```

Compare the `locality` column with the locality you saved. A node that joined without its locality
looks healthy, but your zone configurations no longer match it.

Repeat this process for each crdb node until the statefulset has zero replicas.

After the final replacement, run the health check from a CrdbNode pod before deleting the
StatefulSet:

```bash
kubectl exec $STS_NAME-0 -n $NAMESPACE -c cockroachdb -- \
  /cockroach/cockroach node status --ranges --format table \
  --certs-dir=/cockroach/cockroach-certs
```

All nodes must be live and every `ranges_underreplicated` value must be zero. For insecure
clusters, use `--insecure` instead of `--certs-dir`.

The StatefulSet-based chart exposes SQL and gRPC connections differently from the CockroachDB
Operator. Apply the generated public Service so it uses the operator's gRPC port:

```
kubectl apply -f manifests/public-service.yaml
```

Delete the StatefulSet chart's PDB before applying the CrdbCluster because it conflicts with the
operator-managed PDB:

```
kubectl delete poddisruptionbudget $STS_NAME-budget -n $NAMESPACE --ignore-not-found
```

After confirming the final health check, delete the zero-replica StatefulSet. The chart blocks
the migration upgrade while this object still exists:

```
kubectl delete statefulset $STS_NAME -n $NAMESPACE --wait=true
```

Review any existing Ingress before adoption. The new chart uses `ui-<release>` and
`sql-<release>` and does not translate the legacy chart's Ingress name or routes.
Retain separately managed routes when the chart cannot express them. See
[Ingress adoption and backend ports](controller_migration.md#step-10-annotate-resources-for-helm-adoption)
for ownership and shared SQL/gRPC port handling. The operator leaves Ingresses unchanged.

Finally, apply the CrdbCluster manifest using helm upgrade to complete the migration:

```
helm upgrade $RELEASE_NAME ./cockroachdb-operator/charts/cockroachdb \
  --namespace $NAMESPACE \
  -f manifests/values.yaml \
  --force-conflicts
```

`--force-conflicts` performs the one-time ownership handoff for resources that were updated
during migration. Subsequent upgrades should not require it unless resources are modified
outside Helm.

The final step creates the `CrdbCluster` resource. The CockroachDB Operator immediately takes
over management of the existing database pods.

Verify the cluster mode is set correctly:

```bash
kubectl get crdbcluster $STS_NAME -n $NAMESPACE -o jsonpath='{.spec.mode}'
# Should output: MutableOnly
```

## Rollback Plan (in case of migration failure)

### ⚠️ Critical Warning: Point of No Return

This rollback procedure is valid only while the original StatefulSet still exists. After deleting
it for the final Helm upgrade, stop and contact support instead of following this rollback
procedure.

If migration fails while applying CrdbNode manifests, use the preserved StatefulSet and PVCs to
restore the original deployment.

1. Restore Service Connectivity and Ownership

Before scaling back the StatefulSet, ensure its Service selects the original Helm pods and has no
CockroachDB Operator owner reference.

```bash
# Remove ownerReferences from the Service to prevent accidental deletion
kubectl patch svc $STS_NAME -n $NAMESPACE --type=merge \
  -p='{"metadata":{"ownerReferences":[]}}'

# Update Service selectors to match original Helm pods
kubectl patch svc $STS_NAME -n $NAMESPACE --type='json' -p="[{\"op\": \"replace\", \"path\": \"/spec/selector\", \"value\": {\"app.kubernetes.io/component\": \"cockroachdb\", \"app.kubernetes.io/instance\": \"$RELEASE_NAME\", \"app.kubernetes.io/name\": \"cockroachdb\"}}]"
```

2. Delete the applied crdbnode resources and simultaneously scale the StatefulSet back up

Delete CrdbNode manifests in reverse creation order. After deleting each CrdbNode, scale the
StatefulSet up by one replica.

**Example**: 

1. If `crdbnode-2.yaml` and `crdbnode-1.yaml` were applied, delete `crdbnode-1.yaml` first.
2. Scale the StatefulSet to two replicas and wait for the restored pod to become Ready.
3. Verify that under-replicated ranges return to zero.
4. Delete `crdbnode-2.yaml`, scale the StatefulSet to three replicas, and repeat verification.

Drain a node before you delete it, so it can move its leases and close connections:

```
kubectl exec $STS_NAME-1 -n $NAMESPACE -c cockroachdb -- \
  /cockroach/cockroach node drain --self --port 26258 \
  --certs-dir=/cockroach/cockroach-certs
kubectl delete -f manifests/crdbnode-1.yaml
kubectl scale statefulset $STS_NAME --replicas=2 -n $NAMESPACE
```

For the drain, use `--insecure` instead of `--certs-dir` on an insecure cluster, your gRPC port if
it isn't 26258, and the `--cluster-name` flag if the cluster has one.

**Verification step**

After the StatefulSet pod becomes Ready, verify that all ranges are replicated before restoring
the next ordinal. Run the check from a pod that is still a CrdbNode. On a TLS cluster, use the
metrics as shown above once none is left:

```bash
kubectl exec $STS_NAME-<index> -n $NAMESPACE -c cockroachdb -- \
  /cockroach/cockroach node status --ranges --format table \
  --certs-dir=/cockroach/cockroach-certs
```

For insecure clusters, replace `--certs-dir=/cockroach/cockroach-certs` with `--insecure`.

Note: It might take some time for the `under-replicated` value to be zero.

Repeat the kubectl delete -f ... Command for each crdbnode manifest you applied during migration.

3. Restore the original Helm-managed resources

After every CrdbNode has been removed and the StatefulSet is back at its original replica count,
run an upgrade with the original chart version and values. This restores the original Services,
PDB, and other Helm-managed resources.

```bash
# ORIGINAL_CHART must be the same chart source and version used before migration.
helm upgrade $RELEASE_NAME $ORIGINAL_CHART \
  --namespace $NAMESPACE \
  -f backup/values.yaml
```

4. Delete the PriorityClass created for the CockroachDB Operator

Skip this command if `crdb-critical` existed before migration.

```bash
kubectl delete priorityclass crdb-critical --ignore-not-found
```

5. Uninstall the CockroachDB Operator

```bash
helm uninstall crdb-operator --namespace $NAMESPACE
```

Do not manually delete the CockroachDB Operator CRDs or cluster-wide webhook resources. CRDs are
not removed by `helm uninstall` and may be shared by other CockroachDB clusters or operators.

6. Confirm that all CockroachDB pods are Running and Ready

```bash
kubectl get pods -n $NAMESPACE -l app.kubernetes.io/name=cockroachdb
```
