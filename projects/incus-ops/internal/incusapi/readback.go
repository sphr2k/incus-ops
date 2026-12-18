package incusapi

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
)

// ConnectReadback pins TLS and project scope without querying server metadata.
// The status input itself is served by an authenticated Incus endpoint, so
// the reader needs only the requested resource entitlement.
func ConnectReadback(ctx context.Context, config Config) (*Client, error) {
	return connectProject(ctx, config)
}

// ServerIdentity matches the journal's certificate public-key binding.
func ServerIdentity(certificate string) (uuid.UUID, error) {
	block, _ := pem.Decode([]byte(certificate))
	if block == nil {
		return uuid.Nil, errors.New("invalid Incus server pin")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return uuid.Nil, errors.New("invalid Incus server pin")
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, cert.RawSubjectPublicKeyInfo), nil
}

// ReadDeploymentStatus fetches only the fixed sanitized projection. Incus
// 7.7 uses the same entitlement for both file reads and writes, so automation
// must use a separate read-only file export or a method/path-scoped gateway.
func (c *Client) ReadDeploymentStatus(ctx context.Context, reconciler string) (deploymentstatus.Deployment, error) {
	body, response, err := c.server.WithContext(ctx).GetInstanceFile(reconciler, deploymentstatus.GuestPath)
	if body != nil {
		defer func() { _ = body.Close() }()
	}
	if err != nil {
		return deploymentstatus.Deployment{}, errors.New("read deployment status file")
	}
	if body == nil || response == nil || response.Type != "file" {
		return deploymentstatus.Deployment{}, errors.New("deployment status is not a regular file")
	}
	return deploymentstatus.Decode(body)
}

// ImageReleaseLabels confirms identity against the project-scoped native image
// record. Incus 7.7 copies standard OCI image labels to the oci.* properties.
func (c *Client) ImageReleaseLabels(ctx context.Context, fingerprint, architecture, version, revision string) bool {
	image, _, err := c.server.WithContext(ctx).GetImage(fingerprint)
	return err == nil && image != nil && image.Fingerprint == fingerprint && image.Architecture == architecture &&
		image.Type == "container" && image.Properties["type"] == "oci" &&
		version != "" && image.Properties["oci.version"] == version &&
		revision != "" && image.Properties["oci.revision"] == revision
}

// SupportsDeploymentStatusMount checks that the pinned daemon can isolate a
// disk device to a subdirectory of its custom volume.
func (c *Client) SupportsDeploymentStatusMount() bool {
	return c.server.HasExtension("disk_volume_subpath")
}


// ReadInstanceConsoleLog fetches the tail of an instance's console log, scanning
// at most maxScanBytes from Incus and retaining up to tailBytes.
func (c *Client) ReadInstanceConsoleLog(ctx context.Context, name string, maxScanBytes int64) ([]byte, error) {
	if c == nil || c.server == nil || name == "" {
		return nil, nil
	}
	if maxScanBytes <= 0 {
		maxScanBytes = 256 * 1024
	}
	const tailBytes = 8 * 1024
	body, err := c.server.WithContext(ctx).GetInstanceConsoleLog(name, nil)
	if body != nil {
		defer func() { _ = body.Close() }()
	}
	if err != nil || body == nil {
		return nil, err
	}
	var tail []byte
	buf := make([]byte, 4096)
	var scanned int64
	for scanned < maxScanBytes {
		toRead := int64(len(buf))
		if rem := maxScanBytes - scanned; rem < toRead {
			toRead = rem
		}
		n, readErr := body.Read(buf[:toRead])
		if n > 0 {
			scanned += int64(n)
			tail = append(tail, buf[:n]...)
			if len(tail) > tailBytes {
				tail = append([]byte(nil), tail[len(tail)-tailBytes:]...)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return tail, readErr
		}
	}
	return tail, nil
}
