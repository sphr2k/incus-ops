package policy

import "maps"

// CertificateGenerations records the opaque issuance IDs rendered for a
// workload's activation scopes. It contains no material or key-derived values.
type CertificateGenerations struct {
	Restart map[string]string `json:"restart,omitempty"`
	Live    map[string]string `json:"live,omitempty"`
}

func (g CertificateGenerations) Clone() CertificateGenerations {
	return CertificateGenerations{Restart: maps.Clone(g.Restart), Live: maps.Clone(g.Live)}
}

func (g CertificateGenerations) Equal(other CertificateGenerations) bool {
	return maps.Equal(g.Restart, other.Restart) && maps.Equal(g.Live, other.Live)
}
