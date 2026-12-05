package policy

const (
	DNSCredentialSocket   = "dns-credential.sock"
	DNSCredentialPath     = "/v1/dns-credential"
	DNSCredentialMaxBytes = 4096
)

type DNSCredentialRequest struct {
	Revision Revision `json:"revision"`
	Provider string   `json:"provider"`
	ZoneID   string   `json:"zoneID"`
}
