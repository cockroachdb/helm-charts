package migrate

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cockroachdb/helm-charts/pkg/resource"

	publicv1 "github.com/cockroachdb/cockroach-operator/apis/v1alpha1"
	"github.com/cockroachdb/errors"
	// TODO: When updating the v1beta1 API, keep supported fields in this internal
	// migration package and cockroachdb-operator/charts/operator/api/v1beta1 in sync.
	// The public copy intentionally omits deprecated compatibility fields.
	"github.com/cockroachdb/helm-charts/pkg/upstream/cockroach-operator/api/v1beta1"
	certv1 "github.com/jetstack/cert-manager/pkg/apis/certmanager/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"
)

const (
	logConfigVolumeName             = "log-config"
	crdbContainerName               = "db"
	joinStrPrefix                   = "--join="
	portPrefix                      = "--port="
	httpPortPrefix                  = "--http-port="
	insecureFlag                    = "--insecure"
	localityFlag                    = "--locality"
	logtostderrFlag                 = "--logtostderr"
	logFlag                         = "--log"
	grpcName                        = "grpc"
	grpcPort                        = 26258
	sqlName                         = "sql"
	sqlPort                         = 26257
	protocolName                    = "TCP"
	publicSvcYaml                   = "public-service.yaml"
	helmLogConfigKey                = "log-config.yaml"
	publicOperatorLogConfigKey      = "logging.yaml"
	cockroachdbOperatorLogConfigKey = "logs.yaml"
	certManagerGroup                = "cert-manager.io"
	certManagerVersion              = "v1"
	certificatesResource            = "certificates"
	issuersResource                 = "issuers"
	defaultLogsMountPath            = "/cockroach/cockroach-data/logs"
)

var (
	ignoreInitContainers    = []string{"copy-certs"}
	ignoreVolumes           = []string{"datadir", "certs", "certs-secret", "certs-combined", "client-secret", "emptydir", "failoverdir", "logsdir", "log-config"}
	creationTimestampNullRE = regexp.MustCompile(`\s*creationTimestamp: null`)
	startFlagRE             = regexp.MustCompile(`--([\w-]+)=(.*)`)
)

type parsedMigrationInput struct {
	sqlPort           int32
	grpcPort          int32
	httpPort          int32
	tlsEnabled        bool
	localityLabels    []string
	loggingConfigMap  string
	startFlags        *v1beta1.Flags
	certManagerInput  *certManagerInput
	caConfigMap       string
	nodeSecretName    string
	clientSecretName  string
	pcrSpec           *v1beta1.CrdbVirtualClusterSpec
	walFailoverSpec   *v1beta1.CrdbWalFailoverSpec
	logsStorePVCSpec  *v1beta1.CrdbLogsStoreSpec
	priorityClassName string
	initContainers    []corev1.Container
	customVolumes     []corev1.Volume
	imagePullSecrets  []corev1.LocalObjectReference
}

type certManagerInput struct {
	issuerName        string
	issuerKind        string
	nodeCertificate   *certv1.Certificate
	clientCertificate *certv1.Certificate
}

type walFailoverPVCDetails struct {
	name             string
	size             string
	storageClassName string
}

// yamlToDisk marshals the given data to YAML and writes it to the given path.
func yamlToDisk(path string, data []any) (retErr error) {
	file, err := os.Create(path)
	if err != nil {
		return errors.Wrap(err, "creating file")
	}
	defer func() {
		if err = file.Close(); err != nil && retErr == nil {
			retErr = errors.Wrap(err, "closing file")
		}
	}()

	for i := range data {
		bytes, err := yaml.Marshal(data[i])
		if err != nil {
			return errors.Wrap(err, "marshalling yaml")
		}
		// Hack: drop creationTimestamp: null lines. See
		// https://github.com/kubernetes/kubernetes/issues/67610 for details.
		lines := strings.Split(string(bytes), "\n")
		filteredLines := []string{}
		for _, line := range lines {
			if !creationTimestampNullRE.MatchString(line) {
				filteredLines = append(filteredLines, line)
			}
		}
		if i > 0 {
			if _, err = file.WriteString("---\n"); err != nil {
				return errors.Wrap(err, "writing yaml separator")
			}
		}
		if _, err = file.Write([]byte(strings.Join(filteredLines, "\n"))); err != nil {
			return errors.Wrap(err, "writing yaml")
		}
	}

	return nil
}

func appendOperatorRequiredEnv(env []corev1.EnvVar) []corev1.EnvVar {
	result := make([]corev1.EnvVar, 0, len(env)+2)
	result = append(result, env...)
	result = append(result, corev1.EnvVar{
		Name: "HOST_IP",
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{
				APIVersion: "v1",
				FieldPath:  "status.hostIP",
			},
		},
	}, corev1.EnvVar{
		Name:  "GODEBUG",
		Value: "disablethp=1",
	})
	return result
}

func validateStatefulSetForPublicOperatorMigration(sts *appsv1.StatefulSet) error {
	if sts == nil {
		return errors.New("statefulset is nil")
	}
	if len(sts.Spec.Template.Spec.Containers) == 0 {
		return errors.Newf("statefulset %s has no containers", sts.Name)
	}
	if len(sts.Spec.Template.Spec.Containers[0].Command) <= 2 {
		return errors.Newf("statefulset %s first container command must contain the cockroach start command at index 2", sts.Name)
	}
	if len(sts.Spec.VolumeClaimTemplates) == 0 {
		return errors.Newf("statefulset %s has no volumeClaimTemplates", sts.Name)
	}
	return nil
}

func validateStatefulSetForHelmMigration(sts *appsv1.StatefulSet) error {
	if sts == nil {
		return errors.New("statefulset is nil")
	}
	if len(sts.Spec.Template.Spec.Containers) == 0 {
		return errors.Newf("statefulset %s has no containers", sts.Name)
	}
	if len(sts.Spec.VolumeClaimTemplates) == 0 {
		return errors.Newf("statefulset %s has no volumeClaimTemplates", sts.Name)
	}
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name == crdbContainerName {
			if len(c.Args) <= 2 {
				return errors.Newf("statefulset %s container %s args must contain the cockroach start command at index 2", sts.Name, crdbContainerName)
			}
			return nil
		}
	}
	return errors.Newf("statefulset %s does not contain %q container", sts.Name, crdbContainerName)
}

// operatorExternalCertificates keeps custom source certificates. Only the built-in
// signer path uses the new leaf Secrets produced by migrate-certs.
func operatorExternalCertificates(cluster publicv1.CrdbCluster, sts *appsv1.StatefulSet) *v1beta1.ExternalCertificates {
	certs := &v1beta1.ExternalCertificates{
		CAConfigMapName:         cluster.Name + "-ca-crt",
		NodeSecretName:          cluster.Name + "-node-secret",
		RootSQLClientSecretName: cluster.Name + "-client-secret",
	}
	if cluster.Spec.NodeTLSSecret == "" && cluster.Spec.ClientTLSSecret == "" {
		return certs
	}
	certs.NodeSecretName, certs.RootSQLClientSecretName = cluster.Name+"-node", cluster.Name+"-root"
	// A partial override leaves the other certificate in its source Secret.
	for _, volume := range sts.Spec.Template.Spec.Volumes {
		if volume.Name != "certs" || volume.Projected == nil {
			continue
		}
		for _, source := range volume.Projected.Sources {
			if source.Secret == nil {
				continue
			}
			for _, item := range source.Secret.Items {
				switch item.Path {
				case "node.crt":
					certs.NodeSecretName = source.Secret.Name
				case "client.root.crt":
					certs.RootSQLClientSecretName = source.Secret.Name
				}
			}
		}
	}
	if cluster.Spec.NodeTLSSecret != "" {
		certs.NodeSecretName = cluster.Spec.NodeTLSSecret
	}
	if cluster.Spec.ClientTLSSecret != "" {
		certs.RootSQLClientSecretName = cluster.Spec.ClientTLSSecret
	}
	certs.HTTPSecretName = certs.RootSQLClientSecretName
	return certs
}

// migrationPodSecurityContext keeps replacement nodes and adoption values on the
// same identity as controller migration. Public-operator root sources use the
// operator defaults; Helm sources retain their configured identity. Align the
// primary group with fsGroup so CockroachDB can read group-readable TLS keys.
func migrationPodSecurityContext(source *corev1.PodSecurityContext, publicOperator bool) *corev1.PodSecurityContext {
	if source == nil || (publicOperator && (source.RunAsUser == nil || *source.RunAsUser == 0)) {
		return nil
	}
	result := source.DeepCopy()
	if result.FSGroup == nil {
		group := int64(1000)
		if publicOperator {
			group = *result.RunAsUser
		}
		result.FSGroup = &group
	}
	group := *result.FSGroup
	result.RunAsGroup = &group
	return result
}

// buildNodeSpecFromOperator builds a CrdbNodeSpec from a publicv1.CrdbCluster and a StatefulSet created by the public operator.
func buildNodeSpecFromOperator(
	cluster publicv1.CrdbCluster, sts *appsv1.StatefulSet, nodeName string, startFlags *v1beta1.Flags,
) v1beta1.CrdbNodeSpec {
	certificates := v1beta1.Certificates{}
	if cluster.Spec.TLSEnabled {
		certificates.ExternalCertificates = operatorExternalCertificates(cluster, sts)
	}

	return v1beta1.CrdbNodeSpec{
		NodeName: nodeName,
		PodTemplate: &v1beta1.PodTemplateSpec{
			Metadata: v1beta1.PodMeta{
				Annotations: sts.Spec.Template.Annotations,
				Labels:      sts.Spec.Template.Labels,
			},
			Spec: corev1.PodSpec{
				SecurityContext:  migrationPodSecurityContext(sts.Spec.Template.Spec.SecurityContext, true),
				ImagePullSecrets: sts.Spec.Template.Spec.ImagePullSecrets,
				Containers: []corev1.Container{
					{
						Image:     sts.Spec.Template.Spec.Containers[0].Image,
						Name:      "cockroachdb",
						Resources: sts.Spec.Template.Spec.Containers[0].Resources,
						Env:       appendOperatorRequiredEnv(sts.Spec.Template.Spec.Containers[0].Env),
					},
				},
				ServiceAccountName:            sts.Spec.Template.Spec.ServiceAccountName,
				Affinity:                      sts.Spec.Template.Spec.Affinity,
				NodeSelector:                  sts.Spec.Template.Spec.NodeSelector,
				PriorityClassName:             sts.Spec.Template.Spec.PriorityClassName,
				Tolerations:                   sts.Spec.Template.Spec.Tolerations,
				TerminationGracePeriodSeconds: &cluster.Spec.TerminationGracePeriodSecs,
				TopologySpreadConstraints:     sts.Spec.Template.Spec.TopologySpreadConstraints,
			},
		},
		StartFlags: startFlags,
		DataStore: v1beta1.DataStore{
			VolumeClaimTemplate: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "datadir",
				},
				Spec: sts.Spec.VolumeClaimTemplates[0].Spec,
			},
		},
		Domain:               "",
		LoggingConfigMapName: cluster.Spec.LogConfigMap,
		Image:                sts.Spec.Template.Spec.Containers[0].Image,
		GRPCPort:             cluster.Spec.GRPCPort,
		SQLPort:              cluster.Spec.SQLPort,
		HTTPPort:             cluster.Spec.HTTPPort,
		Certificates:         certificates,
		TLSEnabled:           cluster.Spec.TLSEnabled,
		PersistentVolumeClaimRetentionPolicy: &v1beta1.CrdbNodePersistentVolumeClaimRetentionPolicy{
			WhenDeleted: appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
		},
	}
}

// buildHelmValuesFromOperator builds a map of values for the CockroachDB Helm chart from a publicv1.CrdbCluster and a StatefulSet created by the public
// operator.
func buildHelmValuesFromOperator(
	cluster publicv1.CrdbCluster,
	sts *appsv1.StatefulSet,
	cloudProvider string,
	cloudRegion string,
	namespace string,
	flags *v1beta1.Flags,
) map[string]interface{} {

	ingressValue := buildIngressValue(cluster)
	envVars := appendOperatorRequiredEnv(sts.Spec.Template.Spec.Containers[0].Env)

	tls := map[string]interface{}{
		"enabled": cluster.Spec.TLSEnabled,
		"selfSigner": map[string]interface{}{
			"enabled": false,
		},
	}
	if cluster.Spec.TLSEnabled {
		certs := operatorExternalCertificates(cluster, sts)
		references := map[string]interface{}{
			"caConfigMapName":         certs.CAConfigMapName,
			"nodeSecretName":          certs.NodeSecretName,
			"rootSqlClientSecretName": certs.RootSQLClientSecretName,
		}
		setIfNotEmpty(references, "httpSecretName", certs.HTTPSecretName)
		tls["externalCertificates"] = map[string]interface{}{
			"enabled":      true,
			"certificates": references,
		}
	}

	rbac := map[string]interface{}{}
	if sts.Spec.Template.Spec.ServiceAccountName != "" {
		rbac["serviceAccount"] = map[string]interface{}{
			"create": false,
			"name":   sts.Spec.Template.Spec.ServiceAccountName,
		}
	}

	podTemplateSpec := map[string]interface{}{
		"containers": []map[string]interface{}{
			{
				"image":     cluster.Spec.Image.Name,
				"env":       envVars,
				"resources": sts.Spec.Template.Spec.Containers[0].Resources,
				"name":      "cockroachdb",
			},
		},
		"terminationGracePeriodSeconds": cluster.Spec.TerminationGracePeriodSecs,
		"topologySpreadConstraints":     topologySpreadConstraintsForValues(sts.Spec.Template.Spec.TopologySpreadConstraints),
	}
	setIfNotEmpty(podTemplateSpec, "imagePullSecrets", sts.Spec.Template.Spec.ImagePullSecrets)
	setIfNotEmpty(podTemplateSpec, "securityContext", migrationPodSecurityContext(sts.Spec.Template.Spec.SecurityContext, true))
	setIfNotEmpty(podTemplateSpec, "affinity", sts.Spec.Template.Spec.Affinity)
	setIfNotEmpty(podTemplateSpec, "nodeSelector", sts.Spec.Template.Spec.NodeSelector)
	setIfNotEmpty(podTemplateSpec, "priorityClassName", sts.Spec.Template.Spec.PriorityClassName)
	setIfNotEmpty(podTemplateSpec, "tolerations", sts.Spec.Template.Spec.Tolerations)

	return map[string]interface{}{
		"cockroachdb": map[string]interface{}{
			"tls": tls,
			"crdbCluster": map[string]interface{}{
				"mode": "MutableOnly",
				"image": map[string]interface{}{
					"name": cluster.Spec.Image.Name,
				},
				"startFlags": flags,
				"regions": []map[string]interface{}{
					{
						"namespace":     namespace,
						"cloudProvider": cloudProvider,
						"code":          cloudRegion,
						"nodes":         cluster.Spec.Nodes,
						"domain":        "",
					},
				},
				"dataStore": map[string]interface{}{
					"volumeClaimTemplate": map[string]interface{}{
						"metadata": map[string]interface{}{
							"name": "datadir",
						},
						"spec": sts.Spec.VolumeClaimTemplates[0].Spec,
					},
				},
				"service": map[string]interface{}{
					"ports": map[string]interface{}{
						"grpc": map[string]interface{}{
							"port": cluster.Spec.GRPCPort,
						},
						"http": map[string]interface{}{
							"port": cluster.Spec.HTTPPort,
						},
						"sql": map[string]interface{}{
							"port": cluster.Spec.SQLPort,
						},
					},
					"public": map[string]interface{}{
						"name": cluster.Name + "-public",
					},
					"ingress": ingressValue,
				},
				"loggingConfigMapName": cluster.Spec.LogConfigMap,
				"rbac":                 rbac,
				"podTemplate": map[string]interface{}{
					"metadata": map[string]interface{}{
						"labels":      sts.Spec.Template.Labels,
						"annotations": sts.Spec.Template.Annotations,
					},
					"spec": podTemplateSpec,
				},
			},
		},
		"k8s": map[string]interface{}{
			"fullnameOverride": cluster.Name,
		},
	}
}

// buildIngressValue constructs the ingress section of the Helm values
func buildIngressValue(cluster publicv1.CrdbCluster) map[string]interface{} {
	spec := cluster.Spec.Ingress
	if spec == nil {
		return map[string]interface{}{"enabled": false}
	}

	result := map[string]interface{}{"enabled": true}

	if spec.UI != nil {
		result["ui"] = map[string]interface{}{
			"ingressClassName": spec.UI.IngressClassName,
			"annotations":      spec.UI.Annotations,
			"host":             spec.UI.Host,
		}
	}
	if spec.SQL != nil {
		result["sql"] = map[string]interface{}{
			"ingressClassName": spec.SQL.IngressClassName,
			"annotations":      spec.SQL.Annotations,
			"host":             spec.SQL.Host,
		}
	}
	return result
}

// buildHelmValuesFromV1beta1 converts the live migrated v1beta1 resources into
// the Helm chart values shape used for post-migration adoption.
func buildHelmValuesFromV1beta1(
	cluster v1beta1.CrdbCluster, ingresses []networkingv1.Ingress,
) map[string]interface{} {
	podTemplateLabels := map[string]string{}
	podTemplateAnnotations := map[string]string{}
	podTemplateSpec := corev1.PodSpec{}
	if cluster.Spec.Template.Spec.PodTemplate != nil {
		if cluster.Spec.Template.Spec.PodTemplate.Metadata.Labels != nil {
			podTemplateLabels = cluster.Spec.Template.Spec.PodTemplate.Metadata.Labels
		}
		if cluster.Spec.Template.Spec.PodTemplate.Metadata.Annotations != nil {
			podTemplateAnnotations = cluster.Spec.Template.Spec.PodTemplate.Metadata.Annotations
		}
		podTemplateSpec = cluster.Spec.Template.Spec.PodTemplate.Spec
	}

	podTemplateValue := map[string]interface{}{}
	if len(podTemplateLabels) > 0 || len(podTemplateAnnotations) > 0 {
		metadata := map[string]interface{}{}
		if len(podTemplateLabels) > 0 {
			metadata["labels"] = podTemplateLabels
		}
		if len(podTemplateAnnotations) > 0 {
			metadata["annotations"] = podTemplateAnnotations
		}
		podTemplateValue["metadata"] = metadata
	}
	if !reflect.DeepEqual(podTemplateSpec, corev1.PodSpec{}) {
		podTemplateValue["spec"] = podTemplateSpec
	}

	crdbCluster := map[string]interface{}{
		"mode":    string(deref(cluster.Spec.Mode, v1beta1.MutableOnly)),
		"regions": cluster.Spec.Regions,
		"image": map[string]interface{}{
			"name": cluster.Spec.Template.Spec.Image,
		},
		"dataStore": cluster.Spec.Template.Spec.DataStore,
		"service": map[string]interface{}{
			"ports": map[string]interface{}{
				"grpc": map[string]interface{}{
					"port": deref(cluster.Spec.Template.Spec.GRPCPort, v1beta1.DefaultCockroachGRPCPort),
				},
				"http": map[string]interface{}{
					"port": deref(cluster.Spec.Template.Spec.HTTPPort, v1beta1.DefaultCockroachHTTPPort),
				},
				"sql": map[string]interface{}{
					"port": deref(cluster.Spec.Template.Spec.SQLPort, v1beta1.DefaultCockroachSQLPort),
				},
			},
		},
	}

	if len(podTemplateValue) > 0 {
		crdbCluster["podTemplate"] = podTemplateValue
	}

	if len(cluster.Spec.ClusterSettings) > 0 {
		crdbCluster["clusterSettings"] = cluster.Spec.ClusterSettings
	}
	if cluster.Spec.PostInitSQL != nil {
		crdbCluster["postInitSQL"] = cluster.Spec.PostInitSQL
	}
	if cluster.Spec.RollingRestartDelay != nil {
		crdbCluster["rollingRestartDelay"] = cluster.Spec.RollingRestartDelay
	}
	if cluster.Spec.Template.Spec.WALFailoverSpec != nil {
		crdbCluster["walFailoverSpec"] = cluster.Spec.Template.Spec.WALFailoverSpec
	}
	if len(cluster.Spec.Template.Spec.LocalityLabels) > 0 {
		crdbCluster["localityLabels"] = cluster.Spec.Template.Spec.LocalityLabels
	}
	if len(cluster.Spec.Template.Spec.LocalityMappings) > 0 {
		crdbCluster["localityMappings"] = cluster.Spec.Template.Spec.LocalityMappings
	}
	if cluster.Spec.Template.Spec.NoCloudPrefixedLocalities {
		crdbCluster["noCloudPrefixedLocalities"] = true
	}
	if cluster.Spec.Template.Spec.LoggingConfigMapName != "" {
		crdbCluster["loggingConfigMapName"] = cluster.Spec.Template.Spec.LoggingConfigMapName
	}
	if len(cluster.Spec.Template.Spec.LoggingConfigVars) > 0 {
		crdbCluster["loggingConfigVars"] = cluster.Spec.Template.Spec.LoggingConfigVars
	}
	if cluster.Spec.Template.Spec.LogsStore != nil {
		crdbCluster["log"] = map[string]interface{}{
			"logsStore": cluster.Spec.Template.Spec.LogsStore,
		}
	}
	if len(cluster.Spec.Template.Spec.SideCars.InitContainers) > 0 || len(cluster.Spec.Template.Spec.SideCars.Containers) > 0 || len(cluster.Spec.Template.Spec.SideCars.Volumes) > 0 {
		crdbCluster["sideCars"] = cluster.Spec.Template.Spec.SideCars
	}
	if cluster.Spec.Template.Spec.StartFlags != nil {
		crdbCluster["startFlags"] = cluster.Spec.Template.Spec.StartFlags
	}
	if cluster.Spec.Template.Spec.PersistentVolumeClaimRetentionPolicy != nil {
		crdbCluster["persistentVolumeClaimRetentionPolicy"] = cluster.Spec.Template.Spec.PersistentVolumeClaimRetentionPolicy
	}
	if cluster.Spec.Template.Spec.VirtualCluster != nil {
		crdbCluster["virtualCluster"] = cluster.Spec.Template.Spec.VirtualCluster
	}
	if podTemplateSpec.ServiceAccountName != "" && podTemplateSpec.ServiceAccountName != cluster.Name {
		crdbCluster["rbac"] = map[string]interface{}{
			"serviceAccount": map[string]interface{}{
				"create": false,
				"name":   podTemplateSpec.ServiceAccountName,
			},
		}
	}

	ingressValue := buildIngressValueFromV1beta1(ingresses)
	if ingressValue["enabled"] == true {
		crdbCluster["service"].(map[string]interface{})["ingress"] = ingressValue
	}

	tls := map[string]interface{}{
		"enabled": cluster.Spec.TLSEnabled,
		"selfSigner": map[string]interface{}{
			"enabled": false,
		},
		"certManager": map[string]interface{}{
			"enabled": false,
		},
		"externalCertificates": map[string]interface{}{
			"enabled":      false,
			"certificates": map[string]interface{}{},
		},
	}
	if cluster.Spec.TLSEnabled && cluster.Spec.Template.Spec.Certificates.ExternalCertificates != nil {
		tls["externalCertificates"] = map[string]interface{}{
			"enabled":      true,
			"certificates": cluster.Spec.Template.Spec.Certificates.ExternalCertificates,
		}
	}

	// Node discovery is rebuilt from regions. Custom join overrides already live
	// in startFlags; do not turn the template's generated Join into an override.
	// Certificate generation must use this Kubernetes cluster's region domain.
	clusterDomain := "cluster.local"
	for _, region := range cluster.Spec.Regions {
		if region.Code == cluster.Status.Region || len(cluster.Spec.Regions) == 1 {
			if region.Domain != "" {
				clusterDomain = region.Domain
			}
			break
		}
	}

	return map[string]interface{}{
		"cockroachdb": map[string]interface{}{
			"tls":           tls,
			"clusterDomain": clusterDomain,
			"crdbCluster":   crdbCluster,
		},
		"k8s": map[string]interface{}{
			"fullnameOverride": cluster.Name,
		},
	}
}

func buildIngressValueFromV1beta1(ingresses []networkingv1.Ingress) map[string]interface{} {
	result := map[string]interface{}{"enabled": false}
	for _, ingress := range ingresses {
		if len(ingress.Spec.Rules) == 0 || ingress.Spec.Rules[0].Host == "" {
			continue
		}

		entry := map[string]interface{}{
			"host":        ingress.Spec.Rules[0].Host,
			"annotations": ingress.Annotations,
		}
		if ingress.Spec.IngressClassName != nil {
			entry["ingressClassName"] = *ingress.Spec.IngressClassName
		}

		switch {
		case strings.HasPrefix(ingress.Name, "ui-"):
			result["ui"] = entry
			result["enabled"] = true
		case strings.HasPrefix(ingress.Name, "sql-"):
			result["sql"] = entry
			result["enabled"] = true
		}
	}
	return result
}

func deref[T any](p *T, def T) T {
	if p == nil {
		return def
	}
	return *p
}

// detectPCRFromInitJob extracts PCR configuration from the init job command
func detectPCRFromInitJob(
	clientset kubernetes.Interface, stsName, namespace string,
) *v1beta1.CrdbVirtualClusterSpec {
	ctx := context.TODO()
	jobName := stsName + "-init"

	// Get the init job
	job, err := clientset.BatchV1().Jobs(namespace).Get(ctx, jobName, metav1.GetOptions{})
	if err != nil {
		// If job doesn't exist, return nil
		return nil
	}

	// Ensure we have a valid job
	var jobSpec batchv1.JobSpec
	if job != nil {
		jobSpec = job.Spec
	}

	// Check the init job command for PCR flags
	if len(jobSpec.Template.Spec.Containers) == 0 {
		return nil
	}

	// Look for --virtualized or --virtualized-empty flags in the command
	command := jobSpec.Template.Spec.Containers[0].Command
	for _, cmd := range command {
		if strings.Contains(cmd, "--virtualized-empty") {
			return &v1beta1.CrdbVirtualClusterSpec{
				Mode: v1beta1.VirtualClusterModeStandby,
			}
		}
		if strings.Contains(cmd, "--virtualized") {
			return &v1beta1.CrdbVirtualClusterSpec{
				Mode: v1beta1.VirtualClusterModePrimary,
			}
		}
	}

	// If no PCR flags found, return nil
	return nil
}

func getWalFailoverPVCDetails(
	ctx context.Context,
	clientset kubernetes.Interface,
	sts *appsv1.StatefulSet,
	nodeName string,
	nodeIdx int,
) (*walFailoverPVCDetails, error) {
	// Get failover PVC name and size from the template
	var failoverPVCName, failoverSize string
	for _, vct := range sts.Spec.VolumeClaimTemplates {
		if strings.Contains(strings.ToLower(vct.Name), "failover") {
			failoverPVCName = vct.Name
			// Extract size from the PVC spec
			if storage := vct.Spec.Resources.Requests[corev1.ResourceStorage]; !storage.IsZero() {
				failoverSize = storage.String()
			}
			break
		}
	}

	// Get the pod for this node index
	podName := fmt.Sprintf("%s-%d", sts.Name, nodeIdx)
	pod, err := clientset.CoreV1().Pods(sts.Namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	// Verify this pod is on the correct node
	if pod.Spec.NodeName != nodeName {
		return nil, fmt.Errorf("pod %s is not on node %s", podName, nodeName)
	}

	// Look for failoverdir PVC in pod's volumes to get storage class
	var failoverStorageClass string
	for _, volume := range pod.Spec.Volumes {
		if volume.PersistentVolumeClaim != nil && strings.HasPrefix(volume.Name, "failoverdir") {
			pvcName := volume.PersistentVolumeClaim.ClaimName

			// Get the actual PVC
			pvc, err := clientset.CoreV1().PersistentVolumeClaims(sts.Namespace).Get(ctx, pvcName, metav1.GetOptions{})
			if err != nil {
				return nil, err
			}

			// Get storage class name
			if pvc.Spec.StorageClassName != nil {
				failoverStorageClass = *pvc.Spec.StorageClassName
			}
			break
		}
	}

	if failoverPVCName == "" {
		return nil, fmt.Errorf("no failoverdir PVC found for node %s", nodeName)
	}

	return &walFailoverPVCDetails{
		name:             failoverPVCName,
		size:             failoverSize,
		storageClassName: failoverStorageClass,
	}, nil
}

func buildWalFailoverSpec(
	ctx context.Context,
	clientset kubernetes.Interface,
	sts *appsv1.StatefulSet,
	nodeName string,
	nodeIdx int32,
	input *parsedMigrationInput,
) error {
	// Derive walFailoverSpec from --wal-failover flag if present and store it in input.
	if input.startFlags != nil {
		for _, f := range input.startFlags.Upsert {
			if !strings.HasPrefix(f, "--wal-failover=") {
				continue
			}

			val := strings.TrimPrefix(f, "--wal-failover=")
			if val == "disabled" {
				// do not include the walFailoverSpec - when the wal-failover is disabled
				input.walFailoverSpec = nil
			} else if val == "among-stores" {
				return errors.New("multi-store WAL failover configuration (among-stores) is not supported in the CockroachDB Operator")
			} else if strings.HasPrefix(val, "path=") {
				// Get the failover PVC details using the unified function
				pvcDetails, err := getWalFailoverPVCDetails(ctx, clientset, sts, nodeName, int(nodeIdx))
				if err != nil {
					return errors.Wrap(err, "getting WAL failover PVC details")
				}

				path := strings.TrimPrefix(val, "path=")
				input.walFailoverSpec = &v1beta1.CrdbWalFailoverSpec{
					Name:             pvcDetails.name,
					Status:           "enable",
					Path:             path,
					Size:             pvcDetails.size,
					StorageClassName: pvcDetails.storageClassName,
				}
			}
		}
	}
	return nil
}

// buildNodeSpecFromHelm builds a CrdbNodeSpec from a StatefulSet created by the CockroachDB Helm chart.
func buildNodeSpecFromHelm(
	sts *appsv1.StatefulSet, nodeName string, input parsedMigrationInput,
) v1beta1.CrdbNodeSpec {

	nodeSpec := v1beta1.CrdbNodeSpec{
		NodeName: nodeName,
		PodTemplate: &v1beta1.PodTemplateSpec{
			Metadata: v1beta1.PodMeta{
				Labels:      sts.Spec.Template.Labels,
				Annotations: sts.Spec.Template.Annotations,
			},
			Spec: corev1.PodSpec{
				SecurityContext:  migrationPodSecurityContext(sts.Spec.Template.Spec.SecurityContext, false),
				ImagePullSecrets: input.imagePullSecrets,
				InitContainers:   input.initContainers,
				Containers: []corev1.Container{
					{
						Image:     sts.Spec.Template.Spec.Containers[0].Image,
						Name:      "cockroachdb",
						Resources: sts.Spec.Template.Spec.Containers[0].Resources,
						Env:       appendOperatorRequiredEnv(sts.Spec.Template.Spec.Containers[0].Env),
					},
				},
				Volumes:                       input.customVolumes,
				ServiceAccountName:            sts.Spec.Template.Spec.ServiceAccountName,
				PriorityClassName:             input.priorityClassName,
				Affinity:                      sts.Spec.Template.Spec.Affinity,
				NodeSelector:                  sts.Spec.Template.Spec.NodeSelector,
				Tolerations:                   sts.Spec.Template.Spec.Tolerations,
				TerminationGracePeriodSeconds: sts.Spec.Template.Spec.TerminationGracePeriodSeconds,
				TopologySpreadConstraints:     sts.Spec.Template.Spec.TopologySpreadConstraints,
			},
		},
		StartFlags: input.startFlags,
		DataStore: v1beta1.DataStore{
			VolumeClaimTemplate: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "datadir",
				},
				Spec: sts.Spec.VolumeClaimTemplates[0].Spec,
			},
		},
		Domain:               "",
		LocalityLabels:       input.localityLabels,
		LoggingConfigMapName: input.loggingConfigMap,
		Image:                sts.Spec.Template.Spec.Containers[0].Image,
		GRPCPort:             &input.grpcPort,
		SQLPort:              &input.sqlPort,
		HTTPPort:             &input.httpPort,
		PersistentVolumeClaimRetentionPolicy: &v1beta1.CrdbNodePersistentVolumeClaimRetentionPolicy{
			WhenDeleted: appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
		},
		TLSEnabled:     input.tlsEnabled,
		VirtualCluster: input.pcrSpec,
	}

	if input.tlsEnabled {
		nodeSpec.Certificates = v1beta1.Certificates{
			ExternalCertificates: &v1beta1.ExternalCertificates{
				CAConfigMapName:         input.caConfigMap,
				NodeSecretName:          input.nodeSecretName,
				RootSQLClientSecretName: input.clientSecretName,
				HTTPSecretName:          input.clientSecretName,
			},
		}
	}
	// Add WAL failover spec if present in input
	if input.walFailoverSpec != nil {
		nodeSpec.WALFailoverSpec = input.walFailoverSpec
	}
	// Add LogsStore if a dedicated logsdir PVC was detected
	if input.logsStorePVCSpec != nil {
		nodeSpec.LogsStore = input.logsStorePVCSpec
	}
	return nodeSpec
}

// buildHelmValuesFromHelm builds a values.yaml for the CockroachDB Operator Helm chart from a StatefulSet created by the CockroachDB Helm chart.
func buildHelmValuesFromHelm(
	sts *appsv1.StatefulSet,
	cloudProvider string,
	cloudRegion string,
	namespace string,
	input parsedMigrationInput,
) map[string]interface{} {

	tls := map[string]interface{}{
		"enabled": input.tlsEnabled,
		"selfSigner": map[string]interface{}{
			"enabled": false,
		},
		"externalCertificates": map[string]interface{}{
			"enabled": input.tlsEnabled,
			"certificates": map[string]interface{}{
				"caConfigMapName":         input.caConfigMap,
				"nodeSecretName":          input.nodeSecretName,
				"rootSqlClientSecretName": input.clientSecretName,
				"httpSecretName":          input.clientSecretName,
			},
		},
	}
	certManagerSupported := input.certManagerInput != nil
	if certManagerSupported && input.certManagerInput.nodeCertificate != nil && input.certManagerInput.clientCertificate != nil {
		certManagerSupported = input.certManagerInput.nodeCertificate.Spec.IssuerRef == input.certManagerInput.clientCertificate.Spec.IssuerRef
	}
	if input.tlsEnabled && certManagerSupported {
		tls = map[string]interface{}{
			"enabled": input.tlsEnabled,
			"selfSigner": map[string]interface{}{
				"enabled": false,
			},
			"certManager": map[string]interface{}{
				"enabled":          true,
				"caConfigMap":      input.caConfigMap,
				"nodeSecret":       input.nodeSecretName,
				"clientRootSecret": input.clientSecretName,
				"issuer": map[string]interface{}{
					"name": input.certManagerInput.issuerName,
					"kind": input.certManagerInput.issuerKind,
				},
			},
		}
	}

	if input.tlsEnabled && certManagerSupported && input.certManagerInput.nodeCertificate != nil {
		cm := tls["certManager"].(map[string]interface{})
		issuer := cm["issuer"].(map[string]interface{})
		node := input.certManagerInput.nodeCertificate
		setIfNotEmpty(issuer, "group", node.Spec.IssuerRef.Group)
		setIfNotEmpty(cm, "additionalDnsNames", node.Spec.DNSNames)
		setIfNotEmpty(cm, "additionalIpAddresses", node.Spec.IPAddresses)
		if node.Spec.Duration != nil {
			issuer["nodeCertDuration"] = node.Spec.Duration.Duration.String()
		}
		if node.Spec.RenewBefore != nil {
			issuer["nodeCertExpiryWindow"] = node.Spec.RenewBefore.Duration.String()
		}
		if root := input.certManagerInput.clientCertificate; root != nil {
			if root.Spec.Duration != nil {
				issuer["clientCertDuration"] = root.Spec.Duration.Duration.String()
			}
			if root.Spec.RenewBefore != nil {
				issuer["clientCertExpiryWindow"] = root.Spec.RenewBefore.Duration.String()
			}
		}
	}

	podTemplateSpec := map[string]interface{}{
		"containers": []map[string]interface{}{
			{
				"image":     sts.Spec.Template.Spec.Containers[0].Image,
				"env":       appendOperatorRequiredEnv(sts.Spec.Template.Spec.Containers[0].Env),
				"resources": sts.Spec.Template.Spec.Containers[0].Resources,
				"name":      "cockroachdb",
			},
		},
		"topologySpreadConstraints": topologySpreadConstraintsForValues(sts.Spec.Template.Spec.TopologySpreadConstraints),
	}
	setIfNotEmpty(podTemplateSpec, "imagePullSecrets", input.imagePullSecrets)
	setIfNotEmpty(podTemplateSpec, "securityContext", migrationPodSecurityContext(sts.Spec.Template.Spec.SecurityContext, false))
	setIfNotEmpty(podTemplateSpec, "priorityClassName", input.priorityClassName)
	setIfNotEmpty(podTemplateSpec, "initContainers", input.initContainers)
	setIfNotEmpty(podTemplateSpec, "volumes", input.customVolumes)
	setIfNotEmpty(podTemplateSpec, "affinity", sts.Spec.Template.Spec.Affinity)
	setIfNotEmpty(podTemplateSpec, "nodeSelector", sts.Spec.Template.Spec.NodeSelector)
	setIfNotEmpty(podTemplateSpec, "tolerations", sts.Spec.Template.Spec.Tolerations)

	crdbCluster := map[string]interface{}{
		"mode": "MutableOnly",
		"image": map[string]interface{}{
			"name": sts.Spec.Template.Spec.Containers[0].Image,
		},
		"localityLabels": input.localityLabels,
		"startFlags":     input.startFlags,
		"regions": []map[string]interface{}{
			{
				"namespace":     namespace,
				"cloudProvider": cloudProvider,
				"code":          cloudRegion,
				"nodes":         sts.Spec.Replicas,
				"domain":        "",
			},
		},
		"dataStore": map[string]interface{}{
			"volumeClaimTemplate": map[string]interface{}{
				"metadata": map[string]interface{}{
					"name": "datadir",
				},
				"spec": sts.Spec.VolumeClaimTemplates[0].Spec,
			},
		},
		"virtualCluster": input.pcrSpec,
		"service": map[string]interface{}{
			"ports": map[string]interface{}{
				"grpc": map[string]interface{}{
					"port": input.grpcPort,
				},
				"http": map[string]interface{}{
					"port": input.httpPort,
				},
				"sql": map[string]interface{}{
					"port": input.sqlPort,
				},
			},
		},
		"loggingConfigMapName": input.loggingConfigMap,
		"podTemplate": map[string]interface{}{
			"metadata": map[string]interface{}{
				"labels":      sts.Spec.Template.Labels,
				"annotations": sts.Spec.Template.Annotations,
			},
			"spec": podTemplateSpec,
		},
	}

	// Add walFailoverSpec if present in input
	if input.walFailoverSpec != nil {
		crdbCluster["walFailoverSpec"] = map[string]interface{}{
			"name":             input.walFailoverSpec.Name,
			"path":             input.walFailoverSpec.Path,
			"size":             input.walFailoverSpec.Size,
			"status":           input.walFailoverSpec.Status,
			"storageClassName": input.walFailoverSpec.StorageClassName,
		}
	}
	if sts.Spec.Template.Spec.TerminationGracePeriodSeconds != nil {
		crdbCluster["podTemplate"].(map[string]interface{})["spec"].(map[string]interface{})["terminationGracePeriodSeconds"] = *sts.Spec.Template.Spec.TerminationGracePeriodSeconds
	}

	// Add log.logsStore if a dedicated logsdir PVC was detected in the StatefulSet.
	if input.logsStorePVCSpec != nil {
		crdbCluster["log"] = map[string]interface{}{
			"logsStore": map[string]interface{}{
				"mountPath":           input.logsStorePVCSpec.MountPath,
				"volumeClaimTemplate": input.logsStorePVCSpec.VolumeClaimTemplate,
			},
		}
	}

	return map[string]interface{}{
		"cockroachdb": map[string]interface{}{
			"tls":         tls,
			"crdbCluster": crdbCluster,
		},
	}
}

type providedCASettings struct {
	secretName  string
	rotateCerts bool
}

// sourceProvidedCA reads explicit signer intent from Helm's default Secret storage.
// Match the rendered source StatefulSet, since controller handoff removes that
// workload and the new parent need not have Helm ownership annotations yet.
func (m *Manifest) sourceProvidedCA(ctx context.Context, name string) (*providedCASettings, error) {
	releases, err := m.clientset.CoreV1().Secrets(m.namespace).List(ctx, metav1.ListOptions{LabelSelector: "owner=helm,status=deployed"})
	if err != nil {
		return nil, errors.Wrap(err, "reading source Helm release settings")
	}
	var settings *providedCASettings
	matched := false
	for _, secret := range releases.Items {
		if secret.Type != "helm.sh/release.v1" {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(string(secret.Data["release"]))
		if err != nil {
			continue
		}
		// Helm also supports old, uncompressed release records. An unreadable
		// record cannot identify the source and must not block other releases.
		if bytes.HasPrefix(data, []byte{0x1f, 0x8b, 0x08}) {
			reader, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				continue
			}
			data, err = io.ReadAll(io.LimitReader(reader, 32<<20))
			closeErr := reader.Close()
			if err != nil || closeErr != nil {
				continue
			}
		}
		var release struct {
			Namespace string          `json:"namespace"`
			Manifest  string          `json:"manifest"`
			Config    json.RawMessage `json:"config"`
		}
		if json.Unmarshal(data, &release) != nil || release.Namespace != m.namespace {
			continue
		}
		decoder := yamlutil.NewYAMLOrJSONDecoder(strings.NewReader(release.Manifest), 4096)
		source := false
		for {
			var obj struct {
				Kind     string            `json:"kind"`
				Metadata metav1.ObjectMeta `json:"metadata"`
			}
			if err := decoder.Decode(&obj); err != nil {
				break
			}
			if obj.Kind == "StatefulSet" && obj.Metadata.Name == name &&
				(obj.Metadata.Namespace == "" || obj.Metadata.Namespace == m.namespace) {
				source = true
				break
			}
		}
		if !source {
			continue
		}
		if matched {
			return nil, errors.New("multiple deployed Helm releases match the source StatefulSet")
		}
		matched = true
		// Other charts may use entirely different tls/certs value types.
		// Decode chart-specific values only after identifying our source.
		var config struct {
			TLS struct {
				Certs struct {
					SelfSigner struct {
						Enabled     *bool  `json:"enabled"`
						CAProvided  bool   `json:"caProvided"`
						CASecret    string `json:"caSecret"`
						RotateCerts *bool  `json:"rotateCerts"`
					} `json:"selfSigner"`
				} `json:"certs"`
			} `json:"tls"`
		}
		if len(release.Config) != 0 && json.Unmarshal(release.Config, &config) != nil {
			return nil, errors.Newf("cannot read source Helm release settings in Secret %s", secret.Name)
		}
		signer := config.TLS.Certs.SelfSigner
		if !signer.CAProvided || (signer.Enabled != nil && !*signer.Enabled) {
			continue
		}
		if signer.CASecret == "" {
			return nil, errors.New("source Helm release enables caProvided without caSecret")
		}
		settings = &providedCASettings{secretName: signer.CASecret, rotateCerts: signer.RotateCerts == nil || *signer.RotateCerts}
	}
	return settings, nil
}

// restoreSelfSignerValues recognizes a legacy Helm self-signer source by its CA
// metadata and signing key, or explicit provided-CA settings from its release.
// The default leaf Secrets must chain to that CA. Export lifetimes and SANs from
// the current certificates; a signing key alone leaves the source external.
// Discovery and Service settings are exported independently of signer ownership.
func (m *Manifest) restoreSelfSignerValues(
	ctx context.Context, values map[string]interface{}, name, nodeName, clientName string,
) error {
	tlsValues := values["cockroachdb"].(map[string]interface{})["tls"].(map[string]interface{})
	if tlsValues["enabled"] != true {
		return nil
	}
	if cm, ok := tlsValues["certManager"].(map[string]interface{}); ok && cm["enabled"] == true {
		return nil
	}
	// The self-signer writes these names. Never redirect a custom external Secret.
	if nodeName != name+"-node-secret" || clientName != name+"-client-secret" {
		return nil
	}
	providedCA, err := m.sourceProvidedCA(ctx, name)
	if err != nil {
		return err
	}
	caName := name + "-ca-secret"
	if providedCA != nil {
		caName = providedCA.secretName
	}
	ca, err := m.clientset.CoreV1().Secrets(m.namespace).Get(ctx, caName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && providedCA == nil {
		return nil
	}
	if err != nil {
		return errors.Wrap(err, "reading self-signer CA metadata")
	}
	if providedCA == nil && (ca.Annotations[resource.CertValidFrom] == "" || ca.Annotations[resource.CertValidUpto] == "" || ca.Annotations[resource.CertDuration] == "") {
		return nil
	}
	// The install hook otherwise treats this CA as incomplete and replaces it.
	if providedCA == nil && ca.Annotations[resource.SecretDataHash] == "" {
		return errors.New("self-signer CA is missing secret-data-hash; repair its metadata before exporting values")
	}
	caPair, err := tls.X509KeyPair(ca.Data[resource.CaCert], ca.Data[resource.CaKey])
	if err != nil {
		return errors.Wrap(err, "validating self-signer CA pair")
	}
	caCert, err := x509.ParseCertificate(caPair.Certificate[0])
	if err != nil {
		return errors.Wrap(err, "parsing self-signer CA")
	}
	if !caCert.IsCA {
		return errors.New("self-signer CA certificate is not a CA")
	}
	durations := map[string]int64{}
	var nodeCert *x509.Certificate
	for field, secretName := range map[string]string{"ca": ca.Name, "node": nodeName, "client": clientName} {
		secret := ca
		if field != "ca" {
			secret, err = m.clientset.CoreV1().Secrets(m.namespace).Get(ctx, secretName, metav1.GetOptions{})
			if err != nil {
				return errors.Wrapf(err, "reading self-signer %s Secret", field)
			}
		}
		if secret.Annotations["cert-manager.io/certificate-name"] != "" || secret.Annotations["cert-manager.io/issuer-name"] != "" {
			return nil
		}
		cert := caCert
		if field != "ca" {
			pair, err := tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
			if err != nil {
				return errors.Wrapf(err, "validating self-signer %s pair", field)
			}
			cert, err = x509.ParseCertificate(pair.Certificate[0])
			if err != nil {
				return errors.Wrapf(err, "parsing self-signer %s certificate", field)
			}
			if err := cert.CheckSignatureFrom(caCert); err != nil {
				return errors.Wrapf(err, "self-signer %s certificate does not use the original CA", field)
			}
		}
		hours, err := exportedCertificateHours(secret, cert)
		if err != nil {
			return errors.Wrapf(err, "exporting self-signer %s duration", field)
		}
		durations[field] = hours
		if field == "node" {
			nodeCert = cert
		}
	}
	sans := append([]string{}, nodeCert.DNSNames...)
	for _, ip := range nodeCert.IPAddresses {
		sans = append(sans, ip.String())
	}
	sans = slices.Compact(sans)
	// Keep the chart's normal windows, reducing them for shorter custom lifetimes.
	caWindow := min(int64(648), durations["ca"]/4)
	nodeWindow := min(int64(168), durations["node"]/4)
	clientWindow := min(int64(48), durations["client"]/4)
	minimum := min(int64(624), caWindow, durations["ca"]-caWindow,
		durations["node"]-nodeWindow, durations["client"]-clientWindow)
	if minimum < 1 {
		return errors.New("self-signer certificate lifetimes must allow at least one hour for rotation")
	}
	tlsValues["selfSigner"] = map[string]interface{}{
		"enabled": true, "rotateCerts": true,
		"caProvided":             false,
		"caCertDuration":         fmt.Sprintf("%dh", durations["ca"]),
		"nodeCertDuration":       fmt.Sprintf("%dh", durations["node"]),
		"clientCertDuration":     fmt.Sprintf("%dh", durations["client"]),
		"caCertExpiryWindow":     fmt.Sprintf("%dh", caWindow),
		"nodeCertExpiryWindow":   fmt.Sprintf("%dh", nodeWindow),
		"clientCertExpiryWindow": fmt.Sprintf("%dh", clientWindow),
		"minimumCertDuration":    fmt.Sprintf("%dh", minimum),
		"additionalSANs":         sans,
	}
	if providedCA != nil {
		signer := tlsValues["selfSigner"].(map[string]interface{})
		signer["caProvided"], signer["caSecret"], signer["rotateCerts"] = true, providedCA.secretName, providedCA.rotateCerts
	}
	tlsValues["externalCertificates"] = map[string]interface{}{"enabled": false, "certificates": map[string]interface{}{}}
	return nil
}

func exportedCertificateHours(secret *corev1.Secret, cert *x509.Certificate) (int64, error) {
	duration := cert.NotAfter.Sub(cert.NotBefore)
	// The migration controller can regenerate a leaf without updating annotations.
	// Use the recorded intent only when the annotation dates still match the leaf.
	from, fromErr := time.Parse(time.RFC3339, secret.Annotations[resource.CertValidFrom])
	until, untilErr := time.Parse(time.RFC3339, secret.Annotations[resource.CertValidUpto])
	if fromErr == nil && untilErr == nil && from.Equal(cert.NotBefore) && until.Equal(cert.NotAfter) {
		var err error
		duration, err = time.ParseDuration(secret.Annotations[resource.CertDuration])
		if err != nil || duration <= 0 {
			return 0, errors.New("invalid certificate-duration annotation")
		}
	}
	if duration <= 0 {
		return 0, errors.New("invalid certificate lifetime")
	}
	// Helm's certificate schedule helpers consume whole hours.
	return int64((duration + time.Hour - 1) / time.Hour), nil
}

// setIfNotEmpty adds a generated Helm value only when it has meaningful
// content. In particular, this prevents nil Kubernetes maps and slices from
// rendering as explicit null values, which fail strict Server-Side Apply
// validation for typed CRD fields.
func setIfNotEmpty(values map[string]interface{}, key string, value interface{}) {
	if value == nil {
		return
	}

	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Map, reflect.Slice, reflect.String:
		if rv.Len() == 0 {
			return
		}
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Pointer:
		if rv.IsNil() {
			return
		}
	}

	values[key] = value
}

func topologySpreadConstraintsForValues(
	constraints []corev1.TopologySpreadConstraint,
) []corev1.TopologySpreadConstraint {
	if constraints == nil {
		return []corev1.TopologySpreadConstraint{}
	}
	return constraints
}

// generateParsedMigrationInput parses the command arguments, extracts the --join string, and replaces env variables.
func generateParsedMigrationInput(
	ctx context.Context, clientset kubernetes.Interface, sts *appsv1.StatefulSet,
) (parsedMigrationInput, error) {
	var startCmd string
	var parsedInput = parsedMigrationInput{
		tlsEnabled: true,
	}
	if err := validateStatefulSetForHelmMigration(sts); err != nil {
		return parsedInput, err
	}

	// In the public Helm chart, logging configuration is provided as a secret to the StatefulSet.
	// However, in the CockroachDB Operator, it is supplied as a ConfigMap.
	for _, vol := range sts.Spec.Template.Spec.Volumes {
		if vol.Name == logConfigVolumeName {
			if vol.Secret != nil {
				parsedInput.loggingConfigMap = vol.Secret.SecretName
				if err := ConvertSecretToConfigMap(ctx, clientset, sts.Namespace, parsedInput.loggingConfigMap); err != nil {
					return parsedInput, err
				}
			}
		}
	}

	// Detect logsdir volumeClaimTemplate — dedicated log PVC from StatefulSet chart.
	// If present, populate logsStorePVCSpec so the operator values.yaml gets log.logsStore.* set
	// and the CrdbNode gets LogsStore set (mirrors DataStore pattern from the operator API).
	for _, vct := range sts.Spec.VolumeClaimTemplates {
		if vct.Name == "logsdir" {
			// Extract mount path from the db container's volumeMounts.
			// Defaults to defaultLogsMountPath if no logsdir VolumeMount is found.
			mountPath := defaultLogsMountPath
			for _, c := range sts.Spec.Template.Spec.Containers {
				if c.Name != crdbContainerName {
					continue
				}
				for _, vm := range c.VolumeMounts {
					if vm.Name == "logsdir" {
						mountPath = vm.MountPath
						break
					}
				}
				break
			}
			pvc := vct // copy
			parsedInput.logsStorePVCSpec = &v1beta1.CrdbLogsStoreSpec{
				VolumeClaimTemplate: &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name: pvc.Name,
					},
					Spec: pvc.Spec,
				},
				MountPath: mountPath,
			}
			break
		}
	}

	// Extract priority class from StatefulSet
	parsedInput.priorityClassName = sts.Spec.Template.Spec.PriorityClassName
	// Extract init containers from StatefulSet (excluding the default cockroach init container)
	for _, initContainer := range sts.Spec.Template.Spec.InitContainers {
		// Skip the default cockroach init container as it's handled separately
		if !slices.Contains(ignoreInitContainers, initContainer.Name) {
			parsedInput.initContainers = append(parsedInput.initContainers, initContainer)
		}
	}

	// Extract custom volumes from StatefulSet (excluding default cockroach volumes)
	for _, volume := range sts.Spec.Template.Spec.Volumes {
		switch volume.Name {
		case "certs-secret", "certs-combined", "client-secret":
			var secretName string
			if volume.Secret != nil {
				secretName = volume.Secret.SecretName
			} else if volume.Projected != nil && len(volume.Projected.Sources) == 1 && volume.Projected.Sources[0].Secret != nil {
				secretName = volume.Projected.Sources[0].Secret.Name
			}
			if secretName == "" {
				return parsedInput, errors.Newf("%s must reference a single certificate Secret", volume.Name)
			}
			if volume.Name == "client-secret" {
				parsedInput.clientSecretName = secretName
			} else {
				parsedInput.nodeSecretName = secretName
			}
		}
		if !slices.Contains(ignoreVolumes, volume.Name) {
			parsedInput.customVolumes = append(parsedInput.customVolumes, volume)
		}
	}

	// Extract image pull secrets from StatefulSet
	parsedInput.imagePullSecrets = sts.Spec.Template.Spec.ImagePullSecrets

	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name == crdbContainerName {
			startCmd = c.Args[2]
		}
	}
	if startCmd == "" {
		return parsedInput, errors.Newf("statefulset %s does not contain a cockroach start command", sts.Name)
	}

	if err := extractJoinStringAndFlags(&parsedInput, strings.Fields(startCmd)); err != nil {
		return parsedInput, err
	}

	return parsedInput, nil
}

// certificatesInput detects cert-manager and otherwise keeps the source Secret
// names. Signer ownership is checked separately before restoring chart rotation.
func certificatesInput(
	ctx context.Context,
	dynamicClient dynamic.Interface,
	parsedInput *parsedMigrationInput,
	sts *appsv1.StatefulSet,
) error {
	var (
		err error
	)

	nodeCertificateName := fmt.Sprintf("%s-node", sts.Name)
	// if the node certificate is not present, then we assume that the cert-manager is not managing the certificates
	// and we will use the self-signer utility to generate the certificates.
	nodeCertificate, err := getCertificate(ctx, dynamicClient, nodeCertificateName, sts.Namespace)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return errors.Wrap(err, "fetching node certificate")
		}
		parsedInput.caConfigMap = fmt.Sprintf("%s-ca-secret-crt", sts.Name)
		if parsedInput.nodeSecretName == "" {
			parsedInput.nodeSecretName = fmt.Sprintf("%s-node-secret", sts.Name)
		}
		if parsedInput.clientSecretName == "" {
			parsedInput.clientSecretName = fmt.Sprintf("%s-client-secret", sts.Name)
		}
		return nil
	}

	parsedInput.caConfigMap = fmt.Sprintf("%s-ca-crt", sts.Name)
	parsedInput.certManagerInput = &certManagerInput{
		issuerName: nodeCertificate.Spec.IssuerRef.Name,
		issuerKind: nodeCertificate.Spec.IssuerRef.Kind,
	}
	parsedInput.nodeSecretName = nodeCertificate.Spec.SecretName

	clientCertificateName := fmt.Sprintf("%s-root-client", sts.Name)
	clientCertificate, err := getCertificate(ctx, dynamicClient, clientCertificateName, sts.Namespace)
	if err != nil {
		return err
	}
	parsedInput.clientSecretName = clientCertificate.Spec.SecretName
	parsedInput.certManagerInput.nodeCertificate = nodeCertificate
	parsedInput.certManagerInput.clientCertificate = clientCertificate

	return nil
}

// extractJoinStringAndFlags parses the command arguments, extracts the --join string, and replaces env variables.
func extractJoinStringAndFlags(parsedInput *parsedMigrationInput, args []string) error {

	flags := &v1beta1.Flags{
		Upsert: []string{},
		Omit:   []string{},
	}
	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, joinStrPrefix):
			flags.Upsert = append(flags.Upsert, arg)
		case strings.HasPrefix(arg, portPrefix):
			num, err := parseInt32(strings.TrimPrefix(arg, portPrefix))
			if err != nil {
				return fmt.Errorf("invalid --port value: %w", err)
			}
			parsedInput.sqlPort = num

		case strings.HasPrefix(arg, httpPortPrefix):
			num, err := parseInt32(strings.TrimPrefix(arg, httpPortPrefix))
			if err != nil {
				return fmt.Errorf("invalid --http-port value: %w", err)
			}
			parsedInput.httpPort = num

		case arg == insecureFlag:
			parsedInput.tlsEnabled = false
		case strings.HasPrefix(arg, insecureFlag+"="):
			insecure, err := strconv.ParseBool(strings.TrimPrefix(arg, insecureFlag+"="))
			if err != nil {
				return fmt.Errorf("invalid --insecure value: %w", err)
			}
			parsedInput.tlsEnabled = !insecure

		case strings.HasPrefix(arg, localityFlag):
			value := strings.TrimPrefix(arg, localityFlag+"=")
			labels := strings.Split(value, ",")
			for i := range labels {
				parsedInput.localityLabels = append(parsedInput.localityLabels, strings.Split(labels[i], "=")[0])
			}

		// CockroachDB Operator automatically adds "--logs" flag if it is not present.
		case strings.HasPrefix(arg, logtostderrFlag):
			continue

		case strings.HasPrefix(arg, logFlag):
			continue

		default:
			if matches := startFlagRE.FindStringSubmatch(arg); len(matches) == 3 {
				flags.Upsert = append(flags.Upsert, fmt.Sprintf("--%s=%s", matches[1], matches[2]))
			}
		}
	}
	if len(flags.Upsert) > 0 || len(flags.Omit) > 0 {
		parsedInput.startFlags = flags
	}

	// The helm chart configures crdb to listen for grpc and sql on one port and for http on another.
	// The CockroachDB Operator uses three distinct ports for grpc, sql, and http.
	// Default port for grpc is 26258
	parsedInput.grpcPort = 26258

	return nil
}

// parseInt32 safely converts a string to int32
func parseInt32(value string) (int32, error) {
	num, err := strconv.ParseInt(value, 10, 32) // Base 10, 32-bit size
	if err != nil {
		return 0, err
	}
	return int32(num), nil
}

// ConvertSecretToConfigMap retrieves a secret and creates a ConfigMap with the same data.
func ConvertSecretToConfigMap(
	ctx context.Context, clientset kubernetes.Interface, namespace, secretName string,
) error {
	// Get the Secret
	secret, err := clientset.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get secret %s: %w", secretName, err)
	}

	// Convert Secret data to ConfigMap data
	configMapData := make(map[string]string)
	for key, value := range secret.Data {
		if key == helmLogConfigKey {
			configMapData[cockroachdbOperatorLogConfigKey] = string(value)
		}
	}

	// Create a new ConfigMap
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: namespace,
		},
		Data: configMapData,
	}

	if _, err = clientset.CoreV1().ConfigMaps(namespace).Create(ctx, configMap, metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
		existing, getErr := clientset.CoreV1().ConfigMaps(namespace).Get(ctx, secretName, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("failed to get existing ConfigMap %s: %w", secretName, getErr)
		}
		existing.Data = configMapData
		_, err = clientset.CoreV1().ConfigMaps(namespace).Update(ctx, existing, metav1.UpdateOptions{})
	}
	if err != nil {
		return fmt.Errorf("failed to create or update ConfigMap %s: %w", secretName, err)
	}

	fmt.Println("ConfigMap created successfully:", secretName)
	return nil
}

// moveConfigMapKey copies the "logging.yaml" key to "logs.yaml" in the ConfigMap,
// preserving the original key so the public operator and its pods can still read
// it during the migration window and on rollback.
func moveConfigMapKey(
	ctx context.Context, clientset kubernetes.Interface, namespace, configMapName string,
) error {
	configMap, err := clientset.CoreV1().ConfigMaps(namespace).Get(ctx, configMapName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get ConfigMap %s: %w", configMapName, err)
	}

	if val, ok := configMap.Data[publicOperatorLogConfigKey]; ok {
		configMap.Data[cockroachdbOperatorLogConfigKey] = val
	}

	_, err = clientset.CoreV1().ConfigMaps(namespace).Update(ctx, configMap, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("failed to update ConfigMap %s: %w", configMapName, err)
	}

	return nil
}

// generateUpdatedPublicServiceConfig updates the "cockroachdb-public" service with separate sql and grpc ports.
func generateUpdatedPublicServiceConfig(
	ctx context.Context, clientset kubernetes.Interface, namespace, name, outputDir string,
) error {
	var (
		grpcFound, sqlFound bool
	)

	svc, err := clientset.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get service %s: %w", name, err)
	}
	grpcSvcPort := corev1.ServicePort{
		Name:       grpcName,
		Protocol:   protocolName,
		Port:       grpcPort,
		TargetPort: intstr.IntOrString{Type: 1, StrVal: grpcName},
	}

	sqlSvcPort := corev1.ServicePort{
		Name:       sqlName,
		Protocol:   protocolName,
		Port:       sqlPort,
		TargetPort: intstr.IntOrString{Type: 1, StrVal: sqlName},
	}

	for i := range svc.Spec.Ports {
		switch svc.Spec.Ports[i].Name {
		case grpcName:
			grpcFound = true
			svc.Spec.Ports[i] = grpcSvcPort
		case sqlName:
			sqlFound = true
			svc.Spec.Ports[i] = sqlSvcPort
		}
	}

	if !grpcFound {
		svc.Spec.Ports = append(svc.Spec.Ports, grpcSvcPort)
	}

	if !sqlFound {
		svc.Spec.Ports = append(svc.Spec.Ports, sqlSvcPort)
	}

	svc.TypeMeta = metav1.TypeMeta{
		APIVersion: "v1",
		Kind:       "Service",
	}

	if err := yamlToDisk(filepath.Join(outputDir, publicSvcYaml), []any{svc}); err != nil {
		return err
	}

	return nil
}

// buildRBACFromPublicOperator builds the RBAC resources from the public operator which is used by the CockroachDB operator.
func buildRBACFromPublicOperator(
	cluster publicv1.CrdbCluster, sts *appsv1.StatefulSet, outputDir string,
) error {
	serviceAccountName := cluster.Name
	if sts != nil && sts.Spec.Template.Spec.ServiceAccountName != "" {
		serviceAccountName = sts.Spec.Template.Spec.ServiceAccountName
	}

	clusterRole := &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "rbac.authorization.k8s.io/v1",
			Kind:       "ClusterRole",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: cluster.Name,
			Annotations: map[string]string{
				"meta.helm.sh/release-name":      cluster.Name,
				"meta.helm.sh/release-namespace": cluster.Namespace,
			},
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "Helm",
			},
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{""},
				Resources: []string{"nodes"},
				Verbs:     []string{"get"},
			},
			{
				APIGroups: []string{"certificates.k8s.io"},
				Resources: []string{"certificatesigningrequests"},
				Verbs:     []string{"create", "get", "watch"},
			},
		},
	}

	clusterRoleBinding := &rbacv1.ClusterRoleBinding{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "rbac.authorization.k8s.io/v1",
			Kind:       "ClusterRoleBinding",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: cluster.Name,
			Annotations: map[string]string{
				"meta.helm.sh/release-name":      cluster.Name,
				"meta.helm.sh/release-namespace": cluster.Namespace,
			},
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "Helm",
			},
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     cluster.Name,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      serviceAccountName,
				Namespace: cluster.Namespace,
			},
		},
	}

	role := &rbacv1.Role{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "rbac.authorization.k8s.io/v1",
			Kind:       "Role",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cluster.Name,
			Namespace: cluster.Namespace,
			Annotations: map[string]string{
				"meta.helm.sh/release-name":      cluster.Name,
				"meta.helm.sh/release-namespace": cluster.Namespace,
			},
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "Helm",
			},
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{""},
				Resources: []string{"secrets"},
				Verbs:     []string{"create", "get"},
			},
		},
	}

	roleBinding := &rbacv1.RoleBinding{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "rbac.authorization.k8s.io/v1",
			Kind:       "RoleBinding",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cluster.Name,
			Namespace: cluster.Namespace,
			Annotations: map[string]string{
				"meta.helm.sh/release-name":      cluster.Name,
				"meta.helm.sh/release-namespace": cluster.Namespace,
			},
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "Helm",
			},
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "Role",
			Name:     cluster.Name,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      serviceAccountName,
				Namespace: cluster.Namespace,
			},
		},
	}

	serviceAccount := &corev1.ServiceAccount{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "ServiceAccount",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceAccountName,
			Namespace: cluster.Namespace,
			Annotations: map[string]string{
				"meta.helm.sh/release-name":      cluster.Name,
				"meta.helm.sh/release-namespace": cluster.Namespace,
			},
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "Helm",
			},
		},
	}

	return yamlToDisk(filepath.Join(outputDir, "rbac.yaml"), []any{clusterRole, clusterRoleBinding, role, roleBinding, serviceAccount})
}

// backupCAIssuerAndCert if generated by the previous helm chart.
func backupCAIssuerAndCert(
	ctx context.Context, dynamicClient dynamic.Interface, sts *appsv1.StatefulSet, outputDir string,
) error {
	certManagerResources := []struct {
		name     string
		resource string
	}{
		{
			name:     fmt.Sprintf("%s-ca-issuer", sts.Name),
			resource: issuersResource,
		},
		{
			name:     fmt.Sprintf("%s-ca-cert", sts.Name),
			resource: certificatesResource,
		},
	}

	for i := range certManagerResources {
		resourceName := certManagerResources[i].name
		resourceType := certManagerResources[i].resource

		gvr := schema.GroupVersionResource{
			Group:    certManagerGroup,
			Version:  certManagerVersion,
			Resource: resourceType,
		}

		resource, err := dynamicClient.Resource(gvr).Namespace(sts.Namespace).Get(ctx, resourceName, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				fmt.Printf("Resource %s %s not found, skipping backup.\n", resourceType, resourceName)
				continue
			}
			return fmt.Errorf("failed to get %s %s: %w", resourceType, resourceName, err)
		}

		annotations := resource.GetAnnotations()
		if _, ok := annotations["meta.helm.sh/release-name"]; !ok {
			// helm release annotation is not present, no need to backup as resource is not managed by helm.
			continue
		}

		if err := yamlToDisk(filepath.Join(outputDir, resourceName+".yaml"), []any{resource}); err != nil {
			return fmt.Errorf("failed to write %s to disk: %w", resourceType, err)
		}
		fmt.Printf("📁Backed up %s %s to %s\n", resourceType, resourceName, filepath.Join(outputDir, resourceName+".yaml"))
	}

	fmt.Println("⚙️ After helm upgrade, the backed up resources will be removed. Please recreate these resource after upgrade.")

	return nil
}

// getCertificate retrieves a certificate by name and namespace using the dynamic client.
func getCertificate(
	ctx context.Context, dynamicClient dynamic.Interface, name, namespace string,
) (*certv1.Certificate, error) {
	cert := &certv1.Certificate{}
	certGVR := schema.GroupVersionResource{
		Group:    certManagerGroup,
		Version:  certManagerVersion,
		Resource: certificatesResource,
	}

	certUnstructured, err := dynamicClient.Resource(certGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(certUnstructured.Object, &cert); err != nil {
		return nil, errors.Wrap(err, "unmarshalling public crdbcluster objectName")
	}

	return cert, nil
}
