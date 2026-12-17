/*
Copyright 2026 The Cockroach Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package generator

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cockroachdb/helm-charts/pkg/resource"
	"github.com/cockroachdb/helm-charts/pkg/security"
	"github.com/cockroachdb/helm-charts/pkg/testutils"
)

func TestLoadCASecretRequiresCertificateAndKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		data map[string][]byte
	}{
		{name: "empty"},
		{name: "empty values", data: map[string][]byte{resource.CaKey: nil, resource.CaCert: nil}},
		{name: "key only", data: map[string][]byte{resource.CaKey: []byte("key")}},
		{name: "certificate only", data: map[string][]byte{resource.CaCert: []byte("certificate")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cl := testutils.NewFakeClient(testutils.InitScheme(t))
			require.NoError(t, cl.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "provided-ca", Namespace: "test"},
				Data:       tc.data,
			}))
			gen := NewGenerateCert(cl)
			gen.CaSecret = "provided-ca"
			gen.CertsDir = t.TempDir()
			gen.CAKey = filepath.Join(gen.CertsDir, resource.CaKey)
			require.EqualError(t, gen.LoadCASecret(ctx, "test"), "CA secret provided-ca must contain ca.crt and ca.key")
			_, err := os.Stat(filepath.Join(gen.CertsDir, resource.CaCert))
			require.True(t, os.IsNotExist(err), "incomplete CA must not be written to disk")
		})
	}
}

// Self-signer chart adoption reuses the CA and issued leaves. The chart references
// <cluster>-ca-secret-crt, so sync it even if migration only created <cluster>-ca-crt.
func TestAdoptExistingSelfSignerCertificates(t *testing.T) {
	for _, providedCA := range []bool{false, true} {
		t.Run(fmt.Sprintf("provided-ca=%t", providedCA), func(t *testing.T) {
			ctx := context.Background()
			const namespace = "test-namespace"
			cl := testutils.NewFakeClient(testutils.InitScheme(t))
			gen := NewGenerateCert(cl)
			gen.DiscoveryServiceName = "test-crdb"
			gen.PublicServiceName = "test-crdb-public"
			gen.ClusterDomain = "cluster.local"
			gen.AdditionalSANs = []string{"sql.example.com", "10.0.0.10"}
			require.NoError(t, gen.CaCertConfig.SetConfig("43800h", "648h"))
			require.NoError(t, gen.NodeCertConfig.SetConfig("8760h", "168h"))
			require.NoError(t, gen.ClientCertConfig.SetConfig("672h", "48h"))
			t.Setenv("USER_NAME", "")
			require.NoError(t, os.Unsetenv("USER_NAME"))
			require.NoError(t, gen.Do(ctx, namespace))
			caName := gen.getCASecretName()
			if providedCA {
				ca := &corev1.Secret{}
				require.NoError(t, cl.Get(ctx, client.ObjectKey{Namespace: namespace, Name: caName}, ca))
				require.NoError(t, cl.Delete(ctx, ca))
				caName = "user-provided-ca"
				ca.Name, ca.ResourceVersion, ca.UID, ca.Annotations = caName, "", "", nil
				require.NoError(t, cl.Create(ctx, ca))
				gen.CaSecret = caName
			}
			before := map[string]map[string][]byte{}
			for _, name := range []string{caName, gen.getNodeSecretName(), gen.getClientSecretName()} {
				secret := &corev1.Secret{}
				require.NoError(t, cl.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret))
				before[name] = secret.Data
			}
			gen.OperatorManaged = true
			require.NoError(t, gen.Do(ctx, namespace))
			for name, data := range before {
				secret := &corev1.Secret{}
				require.NoError(t, cl.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret))
				require.Equal(t, data, secret.Data, "adoption must not replace %s", name)
			}
			cm := &corev1.ConfigMap{}
			require.NoError(t, cl.Get(ctx, client.ObjectKey{Namespace: namespace, Name: gen.getCASecretName() + "-crt"}, cm))
			require.Equal(t, string(before[caName][resource.CaCert]), cm.Data[resource.CaCert])
		})
	}
}

func TestCertificateRotation(t *testing.T) {
	for _, operatorManaged := range []bool{false, true} {
		for _, rotateCA := range []bool{false, true} {
			t.Run(fmt.Sprintf("operator=%t/ca=%t", operatorManaged, rotateCA), func(t *testing.T) {
				ctx := context.Background()
				const namespace = "test-namespace"
				cl := testutils.NewFakeClient(testutils.InitScheme(t))
				gen := NewGenerateCert(cl)
				gen.DiscoveryServiceName = "test-crdb"
				gen.PublicServiceName = "test-crdb-public"
				gen.ClusterDomain = "cluster.local"
				gen.OperatorManaged = operatorManaged
				gen.AdditionalSANs = []string{"sql.example.com", "10.0.0.10"}
				require.NoError(t, gen.CaCertConfig.SetConfig("43800h", "648h"))
				require.NoError(t, gen.NodeCertConfig.SetConfig("8760h", "168h"))
				require.NoError(t, gen.ClientCertConfig.SetConfig("672h", "48h"))
				t.Setenv("USER_NAME", "")
				require.NoError(t, os.Unsetenv("USER_NAME"))
				// Seed the secrets an existing cluster would have before upgrading.
				func() {
					originalKeySize := keySize
					defer func() { keySize = originalKeySize }()
					keySize = 2048
					require.NoError(t, gen.Do(ctx, namespace))
				}()

				getSecret := func(name string) *corev1.Secret {
					t.Helper()
					secret := &corev1.Secret{}
					require.NoError(t, cl.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret))
					return secret
				}
				oldCA := getSecret(gen.getCASecretName())
				oldNode := getSecret(gen.getNodeSecretName())
				oldClient := getSecret(gen.getClientSecretName())
				requireRSAKeyBits(t, oldCA.Data[resource.CaCert], 2048)
				requireRSAKeyBits(t, oldNode.Data[corev1.TLSCertKey], 2048)
				requireRSAKeyBits(t, oldClient.Data[corev1.TLSCertKey], 2048)

				// With rotation enabled but not yet due, ready secrets are kept.
				// Nothing is regenerated, so the legacy path never reaches the
				// StatefulSet restart and both modes succeed.
				gen.RotateNodeCert = true
				gen.RotateClientCert = true
				gen.NodeAndClientCronSchedule = "0 0 * * *"
				require.NoError(t, gen.Do(ctx, namespace))
				require.Equal(t, oldCA.Data, getSecret(gen.getCASecretName()).Data)
				require.Equal(t, oldNode.Data, getSecret(gen.getNodeSecretName()).Data)
				require.Equal(t, oldClient.Data, getSecret(gen.getClientSecretName()).Data)

				// Make rotation due without deleting the existing secrets.
				for _, name := range []string{gen.getCASecretName(), gen.getNodeSecretName(), gen.getClientSecretName()} {
					secret := getSecret(name)
					secret.Annotations[resource.CertValidUpto] = time.Now().Add(-time.Hour).Format(time.RFC3339)
					require.NoError(t, cl.Update(ctx, secret))
				}
				gen.RotateCACert = rotateCA
				gen.RotateNodeCert = !rotateCA
				gen.RotateClientCert = !rotateCA
				gen.CACronSchedule = "0 0 * * *"
				gen.NodeAndClientCronSchedule = "0 0 * * *"
				err := gen.Do(ctx, namespace)
				if operatorManaged {
					// There is no StatefulSet. The operator reloads projected certificates.
					require.NoError(t, err)
				} else {
					require.True(t, apierrors.IsNotFound(err), "legacy rotation must still try to restart the StatefulSet: %v", err)
				}

				newCA := getSecret(gen.getCASecretName())
				newNode := getSecret(gen.getNodeSecretName())
				newClient := getSecret(gen.getClientSecretName())
				if rotateCA {
					requireRSAKeyBits(t, newCA.Data[resource.CaCert], 3072)
					require.NotEqual(t, oldCA.Data[resource.CaCert], newCA.Data[resource.CaCert])
					require.Contains(t, string(newCA.Data[resource.CaCert]), string(oldCA.Data[resource.CaCert]))
					require.Equal(t, newCA.Data[resource.CaCert], newNode.Data[resource.CaCert])
					require.Equal(t, newCA.Data[resource.CaCert], newClient.Data[resource.CaCert])
					require.Equal(t, oldNode.Data[corev1.TLSCertKey], newNode.Data[corev1.TLSCertKey])
					if operatorManaged {
						cm := &corev1.ConfigMap{}
						require.NoError(t, cl.Get(ctx, client.ObjectKey{Namespace: namespace, Name: gen.getCASecretName() + "-crt"}, cm))
						require.Equal(t, string(newCA.Data[resource.CaCert]), cm.Data[resource.CaCert])
					}
				} else {
					require.Equal(t, oldCA.Data, newCA.Data)
					requireRSAKeyBits(t, newNode.Data[corev1.TLSCertKey], 3072)
					requireRSAKeyBits(t, newClient.Data[corev1.TLSCertKey], 3072)
					require.NotEqual(t, oldNode.Data[corev1.TLSCertKey], newNode.Data[corev1.TLSCertKey])
					require.NotEqual(t, oldClient.Data[corev1.TLSCertKey], newClient.Data[corev1.TLSCertKey])
				}

				before, err := security.GetCertObj(oldNode.Data[corev1.TLSCertKey])
				require.NoError(t, err)
				after, err := security.GetCertObj(newNode.Data[corev1.TLSCertKey])
				require.NoError(t, err)
				require.ElementsMatch(t, before.DNSNames, after.DNSNames)
				require.Equal(t, before.IPAddresses, after.IPAddresses)
				roots := x509.NewCertPool()
				require.True(t, roots.AppendCertsFromPEM(newCA.Data[resource.CaCert]))
				clientCert, err := security.GetCertObj(newClient.Data[corev1.TLSCertKey])
				require.NoError(t, err)
				_, err = clientCert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
				require.NoError(t, err)
				hosts := []string{"test-crdb-public", "test-crdb-0.test-crdb.test-namespace.svc.cluster.local", "sql.example.com", "10.0.0.10"}
				if operatorManaged {
					hosts = append(hosts, "test-crdb-join", "test-crdb-join.test-namespace", "test-crdb-join.test-namespace.svc.cluster.local")
				}
				for _, host := range hosts {
					_, err := after.Verify(x509.VerifyOptions{Roots: roots, DNSName: host})
					require.NoError(t, err, "rotated certificate must verify for %s", host)
				}
			})
		}
	}
}

func requireRSAKeyBits(t *testing.T, pemCert []byte, bits int) {
	t.Helper()
	cert, err := security.GetCertObj(pemCert)
	require.NoError(t, err)
	key, ok := cert.PublicKey.(*rsa.PublicKey)
	require.True(t, ok, "expected an RSA certificate")
	require.Equal(t, bits, key.N.BitLen())
}

const testCALifetime = 5 * 366 * 24 * time.Hour   // five years
const testCertLifetime = 1 * 366 * 24 * time.Hour // one year

// tempDir creates a temporary directory for testing.
func tempDir(t *testing.T) (string, func()) {
	certsDir, err := os.MkdirTemp("", "generator_test")
	if err != nil {
		t.Fatal(err)
	}
	return certsDir, func() {
		if err := os.RemoveAll(certsDir); err != nil {
			t.Fatal(err)
		}
	}
}

// setupTestCertEnv creates a test environment with temp dir, CA pair, and GenerateCert instance.
func setupTestCertEnv(t *testing.T, additionalSANs []string) (string, string, GenerateCert, func()) {
	certsDir, cleanup := tempDir(t)
	caKey := filepath.Join(certsDir, "ca.key")

	// Create CA first
	err := security.CreateCAPair(certsDir, caKey, defaultKeySize, testCALifetime, true, true)
	require.NoError(t, err, "Failed to create CA pair")

	genCert := GenerateCert{
		CertsDir:             certsDir,
		CAKey:                caKey,
		PublicServiceName:    "test-public",
		DiscoveryServiceName: "test-service",
		ClusterDomain:        "cluster.local",
		NodeCertConfig: &certConfig{
			Duration:     testCertLifetime,
			ExpiryWindow: 7 * 24 * time.Hour,
		},
		AdditionalSANs: additionalSANs,
	}

	return certsDir, caKey, genCert, cleanup
}

// createAndParseCert creates a node certificate and returns the parsed x509 certificate.
func createAndParseCert(t *testing.T, certsDir, caKey string, genCert GenerateCert, hosts []string) *x509.Certificate {
	// Create node certificate
	err := security.CreateNodePair(
		certsDir,
		caKey,
		defaultKeySize,
		genCert.NodeCertConfig.Duration,
		true,
		hosts,
	)
	require.NoError(t, err, "Failed to create node certificate")

	// Read and parse the generated certificate
	pemCert, err := os.ReadFile(filepath.Join(certsDir, "node.crt"))
	require.NoError(t, err, "Failed to read node certificate")

	cert, err := security.GetCertObj(pemCert)
	require.NoError(t, err, "Failed to parse certificate")

	return cert
}

// getStandardSANs returns the list of standard SANs expected in all node certificates.
func getStandardSANs() []string {
	return []string{
		"localhost",
		"test-public",
		"test-public.default",
		"test-public.default.svc.cluster.local",
		"*.test-service",
		"*.test-service.default",
		"*.test-service.default.svc.cluster.local",
	}
}

// TestCreateNodeCertWithAdditionalSANs tests node certificate generation with various
// additional SAN configurations using a table-driven approach.
func TestCreateNodeCertWithAdditionalSANs(t *testing.T) {
	tests := []struct {
		name                string
		additionalSANs      []string
		expectedDNSSANs     []string
		expectedIPSANs      []string
		unexpectedDNSSANs   []string
		sanitizeAndValidate bool
	}{
		{
			name: "WithAdditionalSANs",
			additionalSANs: []string{
				"my-loadbalancer.example.com",
				"10.20.30.40",
				"backup-lb.example.com",
			},
			expectedDNSSANs: []string{
				"my-loadbalancer.example.com",
				"backup-lb.example.com",
			},
			expectedIPSANs:    []string{"10.20.30.40"},
			unexpectedDNSSANs: nil,
		},
		{
			name:              "NoAdditionalSANs",
			additionalSANs:    nil,
			expectedDNSSANs:   nil,
			expectedIPSANs:    nil,
			unexpectedDNSSANs: []string{"my-loadbalancer.example.com", "backup-lb.example.com"},
		},
		{
			name: "SanitizeAdditionalSANs",
			additionalSANs: []string{
				"valid-san.example.com",
				"  whitespace-before.example.com",
				"whitespace-after.example.com  ",
				"  whitespace-both.example.com  ",
				"",    // empty string
				"   ", // whitespace only
				"192.168.1.1",
				"  192.168.1.2  ",
			},
			expectedDNSSANs: []string{
				"valid-san.example.com",
				"whitespace-before.example.com",
				"whitespace-after.example.com",
				"whitespace-both.example.com",
			},
			expectedIPSANs:      []string{"192.168.1.1", "192.168.1.2"},
			sanitizeAndValidate: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			certsDir, caKey, genCert, cleanup := setupTestCertEnv(t, tt.additionalSANs)
			defer cleanup()

			namespace := "default"
			hosts := genCert.NodeCertHosts(namespace)

			// Apply sanitization and append additional SANs
			validSANs := SanitizeAdditionalSANs(genCert.AdditionalSANs)
			if tt.sanitizeAndValidate {
				// For sanitization test, verify the sanitization worked correctly
				expectedValidCount := len(tt.expectedDNSSANs) + len(tt.expectedIPSANs)
				require.Len(t, validSANs, expectedValidCount, "Should have correct number of valid SANs after filtering empty/whitespace")
			}
			if len(validSANs) > 0 {
				hosts = append(hosts, validSANs...)
			}

			// Create and parse certificate
			cert := createAndParseCert(t, certsDir, caKey, genCert, hosts)

			// Verify standard SANs are always present
			for _, san := range getStandardSANs() {
				assert.Contains(t, cert.DNSNames, san, "Standard SAN %s should be present", san)
			}

			// Verify expected additional DNS SANs
			for _, san := range tt.expectedDNSSANs {
				assert.Contains(t, cert.DNSNames, san, "Additional DNS SAN %s should be present", san)
			}

			// Verify expected IP SANs
			if len(tt.expectedIPSANs) > 0 {
				require.NotEmpty(t, cert.IPAddresses, "Certificate should contain IP addresses")
				ipStrings := make([]string, len(cert.IPAddresses))
				for i, ip := range cert.IPAddresses {
					ipStrings[i] = ip.String()
				}
				for _, expectedIP := range tt.expectedIPSANs {
					assert.Contains(t, ipStrings, expectedIP, "IP SAN %s should be present", expectedIP)
				}
			}

			// Verify unexpected SANs are not present
			for _, san := range tt.unexpectedDNSSANs {
				assert.NotContains(t, cert.DNSNames, san, "Should not contain unexpected SAN %s", san)
			}
		})
	}
}

// TestSanitizeAdditionalSANs tests the SAN sanitization helper function directly.
func TestSanitizeAdditionalSANs(t *testing.T) {
	tests := []struct {
		name     string
		input    []string
		expected []string
	}{
		{
			name:     "nil input",
			input:    nil,
			expected: nil,
		},
		{
			name:     "empty slice",
			input:    []string{},
			expected: nil,
		},
		{
			name:     "valid SANs",
			input:    []string{"host1.example.com", "192.168.1.1"},
			expected: []string{"host1.example.com", "192.168.1.1"},
		},
		{
			name:     "SANs with leading whitespace",
			input:    []string{"  host1.example.com", "  192.168.1.1"},
			expected: []string{"host1.example.com", "192.168.1.1"},
		},
		{
			name:     "SANs with trailing whitespace",
			input:    []string{"host1.example.com  ", "192.168.1.1  "},
			expected: []string{"host1.example.com", "192.168.1.1"},
		},
		{
			name:     "SANs with both leading and trailing whitespace",
			input:    []string{"  host1.example.com  ", "  192.168.1.1  "},
			expected: []string{"host1.example.com", "192.168.1.1"},
		},
		{
			name:     "empty strings filtered out",
			input:    []string{"host1.example.com", "", "192.168.1.1"},
			expected: []string{"host1.example.com", "192.168.1.1"},
		},
		{
			name:     "whitespace-only strings filtered out",
			input:    []string{"host1.example.com", "   ", "192.168.1.1"},
			expected: []string{"host1.example.com", "192.168.1.1"},
		},
		{
			name:     "mixed valid, empty, and whitespace",
			input:    []string{"  host1.example.com", "", "   ", "192.168.1.1  ", "host2.example.com"},
			expected: []string{"host1.example.com", "192.168.1.1", "host2.example.com"},
		},
		{
			name:     "all empty or whitespace",
			input:    []string{"", "   ", "\t", "  \n  "},
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := SanitizeAdditionalSANs(tt.input)
			if tt.expected == nil {
				assert.Nil(t, result, "Expected nil result")
			} else {
				assert.Equal(t, tt.expected, result, "Sanitized SANs should match expected")
			}
		})
	}
}

// TestNodeCertHosts pins the one definition of the node certificate's standard
// identity. Everything else that reasons about "standard versus extra" SANs
// (GenerateNodeCert, InheritSANs, the migration helper) builds on it.
func TestNodeCertHosts(t *testing.T) {
	base := GenerateCert{
		PublicServiceName:    "test-public",
		DiscoveryServiceName: "test-service",
		ClusterDomain:        "cluster.local",
		AdditionalSANs:       []string{"extra.example.com"},
	}
	standard := []string{
		"localhost",
		"127.0.0.1",
		"test-public",
		"test-public.default",
		"test-public.default.svc.cluster.local",
		"*.test-service",
		"*.test-service.default",
		"*.test-service.default.svc.cluster.local",
	}
	join := []string{
		"test-service-join",
		"test-service-join.default",
		"test-service-join.default.svc.cluster.local",
	}

	plain := base
	require.Equal(t, standard, plain.NodeCertHosts("default"))

	managed := base
	managed.OperatorManaged = true
	require.Equal(t, append(append([]string{}, standard...), join...), managed.NodeCertHosts("default"))

	// AdditionalSANs are appended by GenerateNodeCert, never by NodeCertHosts,
	// so callers can tell the two apart.
	require.NotContains(t, managed.NodeCertHosts("default"), "extra.example.com")
}

// TestInheritSANs covers the carry-over a path that reissues an existing node
// certificate relies on: everything the certificate carries beyond
// NodeCertHosts is kept, nothing standard is duplicated, and names already in
// AdditionalSANs are not added twice.
func TestInheritSANs(t *testing.T) {
	certsDir, caKey, genCert, cleanup := setupTestCertEnv(t, nil)
	defer cleanup()
	genCert.OperatorManaged = true
	namespace := "default"

	extras := []string{"sql.example.com", "backup.example.com", "10.0.0.10"}
	hosts := append(genCert.NodeCertHosts(namespace), extras...)
	createAndParseCert(t, certsDir, caKey, genCert, hosts)
	pemCert, err := os.ReadFile(filepath.Join(certsDir, "node.crt"))
	require.NoError(t, err)

	t.Run("extras are carried over, standard and join names are not", func(t *testing.T) {
		rc := genCert
		require.NoError(t, rc.InheritSANs(pemCert, namespace))
		require.ElementsMatch(t, extras, rc.AdditionalSANs)
	})

	t.Run("already-known names are not duplicated", func(t *testing.T) {
		rc := genCert
		rc.AdditionalSANs = []string{"sql.example.com"}
		require.NoError(t, rc.InheritSANs(pemCert, namespace))
		require.ElementsMatch(t, extras, rc.AdditionalSANs)
	})

	t.Run("a standard-only certificate adds nothing", func(t *testing.T) {
		// A separate directory: the CLI refuses to overwrite node.crt.
		dir, key, rc, cleanupStandard := setupTestCertEnv(t, nil)
		defer cleanupStandard()
		rc.OperatorManaged = true
		createAndParseCert(t, dir, key, rc, rc.NodeCertHosts(namespace))
		standardPEM, err := os.ReadFile(filepath.Join(dir, "node.crt"))
		require.NoError(t, err)
		require.NoError(t, rc.InheritSANs(standardPEM, namespace))
		require.Empty(t, rc.AdditionalSANs)
	})

	t.Run("garbage is an error", func(t *testing.T) {
		rc := genCert
		require.Error(t, rc.InheritSANs([]byte("not a certificate"), namespace))
	})
}
