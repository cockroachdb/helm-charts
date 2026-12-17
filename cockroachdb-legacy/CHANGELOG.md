# CockroachDB Helm Chart CHANGELOG

All notable changes to the CockroachDB Helm chart will be documented in this file.

## [23.0.4] 2026-12-16
### Changed
  - Updated the default CockroachDB image version from `v26.4.2` to `v26.4.3`.

## [Unreleased]
### Changed
  - Updated the self-signer image to `1.16`. It includes the earlier self-signer changes
    (syncing the CA ConfigMap during chart adoption and rejecting a supplied CA Secret missing
    `ca.crt` or `ca.key`) and calculates the next rotation run in UTC.
  - The self-signer now generates RSA-3072 keys for new CA, node, and client certificates. Upgrades
    reuse existing valid certificates and keys until their usual rotation.
  - cert-manager node and root client certificates now use RSA-3072 with private key rotation enabled.
    Upgrades can trigger reissuance of existing RSA-2048 certificates.

### Fixed
- Rotation CronJobs now schedule in UTC on Kubernetes 1.25 and later, so certificates rotate on
  time when kube-controller-manager isn't on UTC. On such clusters the rotation schedule shifts
  once to UTC.

## [23.0.3] 2026-12-03
### Changed
  - Updated the default CockroachDB image version from `v26.4.1` to `v26.4.2`.

### Fixed
- Fixed permission drift between self-signer install and rotation jobs by sharing their RBAC
  rules. The rotation CronJobs also render the same pod and container `securityContext` as the
  install Job and require `tls.enabled` like it, so namespaces enforcing Pod Security Admission
  `restricted` no longer reject them.
- Removed the unused `delete` verb on ConfigMaps from the self-signer Roles. The self-signer
  creates and updates the CA ConfigMap but never deletes it.

### Upgrade notes
- On OpenShift, if you granted a SecurityContextConstraint to the self-signer install
  ServiceAccount so that it can run as user 1000, grant the same SCC to the rotation
  ServiceAccount (`<release>-cockroachdb-rotate-self-signer`), or set
  `tls.certs.selfSigner.securityContext.enabled=false`. The rotation CronJobs now set the same
  `securityContext` as the install Job.

## [23.0.2] 2026-11-18
### Changed
  - Updated the default CockroachDB image version from `v26.4.0` to `v26.4.1`.

## [23.0.1] 2026-11-13
### Changed
  - Updated the self-signer image to `1.13`.

### Release notes
- No chart release was published for CockroachDB `v26.3.5`. This chart defaults
  to `v26.4.0`. To deploy `v26.3.5`, set `image.tag` to `v26.3.5`
  in your values file.

## [23.0.0] 2026-11-11
### Changed
  - Updated the default CockroachDB image version from `v26.3.4` to `v26.4.0`.

## [22.0.6] 2026-10-29
### Changed
  - Updated the default CockroachDB image version from `v26.3.3` to `v26.3.4`.

## [22.0.5] 2026-10-21
### Added
  - Added `tls.certs.certManagerIssuer.additionalDnsNames` and
    `tls.certs.certManagerIssuer.additionalIpAddresses` to append custom DNS names and
    IP addresses to the cert-manager issued node certificate SANs.

### Changed
  - Updated the default CockroachDB image version from `v26.3.2` to `v26.3.3`.
  - Updated the self-signer image to `1.11` for operator-managed certificate rotation fixes.

## [22.0.4] 2026-09-23
### Changed
  - Updated the default CockroachDB image version from `v26.3.1` to `v26.3.2`.

## [22.0.1] 2026-08-26
### Changed
  - Updated the default CockroachDB image version from `v26.3.0` to `v26.3.1`.

## [22.0.0] 2026-08-19
### Changed
  - Updated the default CockroachDB image version from `v26.2.5` to `v26.3.0`.

## [21.0.4] 2026-08-05
### Changed
  - Updated the default CockroachDB image version from `v26.2.3` to `v26.2.5`.

## [21.0.3] 2026-07-31
### Changed
  - Updated the default CockroachDB image version from `v26.2.2` to `v26.2.3`.

## [21.0.1] 2026-06-11
### Changed
  - Updated the default CockroachDB image version from `v26.2.0` to `v26.2.1`.

## [21.0.0] 2026-05-25
### Changed
  - Updated the default CockroachDB image version from `v26.1.4` to `v26.2.0`.

## [20.0.5] 2026-05-12
### Changed
  - Updated the default CockroachDB image version from `v26.1.3` to `v26.1.4`.

### Added
  - Added `tls.enableSighupRotation` configuration option to enable zero-downtime certificate rotation using SIGHUP signal.
    - When enabled, node certificates are mounted directly from Kubernetes secrets with 0440 permissions.
    - Supports live certificate reload via SIGHUP without pod restarts.
    - Only compatible with externally managed certificates (user-provided or cert-manager). Not compatible with self-signed certificates.
    - **Backward compatible**: This is an opt-in feature (defaults to `false`). Existing deployments are unaffected and will continue to use the traditional certificate rotation approach with pod restarts.

  - **Additional Subject Alternative Names (SANs) for Self-Signer Certificates (CRDB-55385)**
    - Added `tls.certs.selfSigner.additionalSANs` configuration option to allow custom hostnames and IP addresses in node certificates
    - Enables SSL certificate validation (`sslmode=verify-full`) when routing traffic through load balancers
    - Supports Physical Cluster Replication (PCR) scenarios where replication traffic goes through external endpoints
    - Additional SANs are automatically included in both initial certificate generation and subsequent rotations
    - Configuration example:
      ```yaml
      tls:
        certs:
          selfSigner:
            additionalSANs:
              - "my-loadbalancer.example.com"
              - "192.168.1.100"
      ```
