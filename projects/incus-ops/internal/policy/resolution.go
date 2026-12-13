package policy

import "unicode/utf8"

const (
	ResolvePath       = "/v1/resolve"
	MaterializePath   = "/v1/materialize"
	MaxResolutionBody = 256 << 10
	MaxExecString     = 128 << 10

	BindingRevoked      = "BINDING_REVOKED"
	PolicyUnavailable   = "POLICY_UNAVAILABLE"
	ProtocolError       = "PROTOCOL_ERROR"
	ProviderUnavailable = "PROVIDER_UNAVAILABLE"
	RateLimited         = "RATE_LIMITED"
	SecretMissing       = "SECRET_MISSING"
)

// Resolution is the versioned workload response. Env and Files have separate target namespaces.
type Resolution struct {
	Version        int                    `json:"version"`
	BindingID      string                 `json:"bindingId"`
	Generation     uint64                 `json:"generation"`
	Env            map[string]string      `json:"env"`
	Files          map[string]string      `json:"files,omitempty"`
	Certificates   CertificateGenerations `json:"-"`
	StartupReceipt string                 `json:"-"`
}

type ResolveFailure struct {
	Code string `json:"code"`
}

func DecodeResolution(data []byte) (Resolution, error) {
	// A null value is an invalid response. A legitimate empty secret is a
	// JSON string, so use pointers to distinguish it from null.
	var wire struct {
		Resolution
		Env   map[string]*string `json:"env"`
		Files map[string]*string `json:"files"`
	}
	if len(data) > MaxResolutionBody || !utf8.Valid(data) || DecodeStrict(data, &wire) != nil || wire.Env == nil {
		return Resolution{}, ErrMalformed
	}
	wire.Resolution.Env = make(map[string]string, len(wire.Env))
	for key, value := range wire.Env {
		if value == nil {
			return Resolution{}, ErrMalformed
		}
		wire.Resolution.Env[key] = *value
	}
	if len(wire.Files) > 0 {
		wire.Resolution.Files = make(map[string]string, len(wire.Files))
		for target, value := range wire.Files {
			if value == nil || !ValidSecretFile(target) {
				return Resolution{}, ErrMalformed
			}
			wire.Resolution.Files[target] = *value
		}
	}
	return wire.Resolution, nil
}
