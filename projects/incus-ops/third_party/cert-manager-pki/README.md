# cert-manager PKI helpers (copied)

Source: module `github.com/cert-manager/cert-manager` **v1.21.3**, commit `925c22283de556172d48d96a165dc2fa27f7a6ff`, directories `pkg/util/pki`, `internal/pem` and `pkg/util/errors`. License: Apache-2.0 ([LICENSE](LICENSE), [NOTICE](NOTICE)). [ADR-041](../../../../docs/adr/041-internal-certificate-issuer.md) records why incus-ops copies this code instead of importing the module.

The copy is the separate module `github.com/cert-manager/cert-manager/incus-ops-pki`, wired in with a `replace` directive like the other `third_party` modules. It links no Kubernetes package; its only dependency is `golang.org/x/crypto`, already in the incus-ops module graph. The first line of every Go file names its upstream path and whether it was modified. `scripts/generate-third-party-notices.py` checks those lines and ships `LICENSE` and `NOTICE` with the release notices.

## Copied unmodified

`internal/pem/decode.go`, `pkg/util/errors/errors.go`, `pkg/util/pki/asn1_util.go`, `basicconstraints.go`, `keyusage.go`, `nameconstraints.go` and `sans.go`. `asn1_util.go` contains code cert-manager copied from the Go standard library (BSD-3-Clause, shipped with the Go toolchain notices).

## Modifications

- `parse.go`, `parse_certificate_chain.go`: the imports of `internal/pem` and `pkg/util/errors` point into this module.
- `certificatetemplate.go`: removed `CertificateTemplateFromCertificate`, `CertificateTemplateFromCertificateRequest` and `CertificateTemplateFromCertificateSigningRequest` (Kubernetes and cert-manager API types). Usage mismatch errors print the numeric `crypto/x509` values instead of cert-manager API usage names.
- `csr.go`: removed `SubjectForCertificate`, `KeyUsagesForCertificateOrCertificateRequest`, `GenerateCSR` with its options, and `SignatureAlgorithm` with its algorithm tables (cert-manager API types).
- `generate.go`: removed `GeneratePrivateKeyForCertificate` and `EncodePrivateKey` (cert-manager API types).
- `subject.go`: removed `UnmarshalSubjectStringToRDNSequence` and its attribute table (they need `github.com/go-ldap/ldap/v3`).
- `renewaltime.go`: `RenewalTime` takes plain `time.Duration` and percentage values and returns `time.Time` instead of `metav1` types. ACME renewal information (ARI) and cron renewal windows are removed.
- Not copied: `kube.go`, `match.go`, `temporarycertificate.go` and all tests.
