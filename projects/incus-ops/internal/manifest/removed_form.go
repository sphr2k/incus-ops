package manifest

import "io"

// DecodeRemovedCredentialForm decodes a Git revision that declares its
// management credentials with the fields ADR-040 removed
// (IncusOps.spec.credentials, localFile providers and Doppler tokenRefs),
// exactly as the releases before ADR-040 decoded it, including the authored
// management input.
//
// It exists to reproduce state that a previous release wrote: the journal
// snapshots and handoff plans this release still reads (cross-release
// fixtures and tests). Admission never uses it; Decode rejects the removed
// fields. The old form is read for one release window; #486 removes it.
func DecodeRemovedCredentialForm(defaultProject string, inputs ...io.Reader) (Set, error) {
	return decodeWithinLimit(defaultProject, MaxInputBytes, decodeRemovedForm, inputs...)
}
