package bootstrap

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const maxInput = 1 << 20

const (
	policyVolume        = "ops-policy"
	ackVolume           = "ops-broker-ack"
	brokerControlVolume = "ops-broker-control"
	brokerState         = "ops-broker-state"
	sockets             = "ops-sockets"
	journalVolume       = "ops-journal"
	contracts           = "ops-launch-contracts"
	wrapper             = "ops-launch-wrapper"
	handoff             = "ops-bootstrap-state"
	inputs              = "ops-bootstrap-inputs"
	credentialTarget    = "/ops-credentials"
)

var controlVolumes = []string{policyVolume, ackVolume, brokerControlVolume, brokerState, sockets, journalVolume, contracts, wrapper, handoff, inputs}

type credential struct {
	local manifest.LocalFileSpec
	key   string
}

func (c credential) file() string {
	return "/" + path.Join(c.local.Directory, c.key)
}

func (c credential) target() string {
	return credentialTarget + "/" + c.local.Volume + c.file()
}

type stagedFile struct {
	credential
	data []byte
}

type layout struct {
	pool      string
	roles     [2]api.InstancesPost
	image     manifest.ImageSpec
	files     [2][]stagedFile
	providers []policy.DopplerSource
}

func makeLayout(set manifest.Set, plan manifest.BootstrapPlan, cfg Options) (layout, error) {
	var l layout
	images, err := set.ValidateImageReferences()
	if err != nil {
		return l, err
	}
	project := set.Project.Metadata.Name
	for i, instance := range []manifest.Instance{plan.Reconciler, plan.Broker} {
		image := images[manifest.MetadataKey{Project: project, Name: instance.Spec.ImageRef.Name}]
		oci := image.Source.OCI
		if oci == nil || oci.PullSecretRef != nil || oci.Digest == "sha256:"+strings.Repeat("0", 64) {
			return l, errors.New("bootstrap requires a published, digest-pinned public management image")
		}
		if i == 0 {
			l.image = image
		} else if image.Architecture != l.image.Architecture || *oci != *l.image.Source.OCI {
			return l, errors.New("both bootstrap roles must use the same release image and architecture")
		}
		fields := instance.Spec.Incus
		if len(instance.Spec.DependsOn) != 0 || len(instance.Spec.Files) != 0 || len(instance.Spec.Mounts) != 0 {
			return l, errors.New("management bootstrap does not support additional instance dependencies or file mounts")
		}
		fields.Source = oci.NativePublicSource()
		req, ok := fields.CreatePayload(instance.Metadata.Name)
		if !ok || len(req.Devices) != 1 {
			return l, errors.New("management bootstrap requires one root disk and an existing network")
		}
		for _, device := range req.Devices {
			if device["type"] != "disk" || device["path"] != "/" || device["pool"] == "" {
				return l, errors.New("management bootstrap requires an explicit root disk")
			}
			if i == 0 {
				l.pool = device["pool"]
			}
		}
		want := []string{incusapi.BootstrapBinary, []string{"reconcile", "broker"}[i], "run"}
		command, err := shellquote.Split(req.Config["oci.entrypoint"])
		if err != nil || !slices.Equal(command, want) ||
			req.Config["oci.uid"] != "" || req.Config["oci.gid"] != "" {
			return l, errors.New("management Instance must use its standard entrypoint and release image user")
		}
		// Inherited profiles could replace the image user or attach host or
		// credential storage. The existing network is attached explicitly.
		if len(req.Profiles) != 0 {
			return l, errors.New("management bootstrap requires explicit devices and no inherited profiles")
		}
		req.Profiles = []string{}
		req.Config["security.idmap.isolated"] = "true"
		req.Architecture = image.Architecture
		if instance.Spec.NetworkRef != nil {
			req.Devices["eth0"] = (*instance.Spec.WithNetwork().Devices)["eth0"]
		} else {
			if cfg.Network == "" {
				return l, errors.New("bootstrap requires a Network reference in each management role or an existing -network")
			}
			req.Devices["ops-network"] = map[string]string{"type": "nic", "network": cfg.Network, "name": "eth0"}
		}
		l.roles[i] = req
	}

	spec := set.IncusOps.Spec
	for _, input := range []struct {
		ref      manifest.SecretReference
		filename string
		private  bool
	}{
		{spec.Credentials.IncusClientCertificate, cfg.ClientCert, false},
		{spec.Credentials.IncusClientKey, cfg.ClientKey, true},
	} {
		if err := l.addCredential(0, set, input.ref, input.filename, input.private); err != nil {
			return l, err
		}
	}
	if spec.Credentials.GitToken != nil {
		if err := l.addCredential(0, set, *spec.Credentials.GitToken, cfg.Git.TokenFile, true); err != nil {
			return l, err
		}
	}
	if cfg.Git.CAFile != "" {
		if _, err := readInput(cfg.Git.CAFile, false); err != nil {
			return l, err
		}
	}
	for _, name := range spec.BrokerProviders {
		var doppler *manifest.DopplerSpec
		for _, provider := range set.Providers {
			if provider.Metadata.Name == name {
				doppler = provider.Spec.Doppler
			}
		}
		if doppler == nil {
			return l, errors.New("bootstrap currently requires Doppler as the broker provider")
		}
		if err := l.addCredential(1, set, doppler.TokenRef, cfg.BrokerTokens[name], true); err != nil {
			return l, fmt.Errorf("broker provider %s: %w", name, err)
		}
		token, err := findCredential(set, doppler.TokenRef)
		if err != nil {
			return l, err
		}
		l.providers = append(l.providers, policy.DopplerSource{Project: doppler.Project, Config: doppler.Config,
			Token: policy.LocalSource(token.local), TokenKey: token.key})
	}
	for alias := range cfg.BrokerTokens {
		if !slices.Contains(spec.BrokerProviders, alias) {
			return l, errors.New("broker token input does not match a declared provider")
		}
	}
	return l, nil
}

func (l *layout) addCredential(role int, set manifest.Set, ref manifest.SecretReference, filename string, private bool) error {
	destination, err := findCredential(set, ref)
	if err != nil {
		return err
	}
	data, err := readInput(filename, private)
	if err != nil {
		return fmt.Errorf("input for %s/%s: %w", ref.Name, ref.Key, err)
	}
	for _, existing := range l.files[1-role] {
		if existing.local.Volume == destination.local.Volume {
			return errors.New("bootstrap roles must use separate credential volumes")
		}
	}
	for _, existing := range l.files[role] {
		if existing.local.Volume != destination.local.Volume {
			continue
		}
		if existing.local != destination.local || (existing.key == destination.key && !bytes.Equal(existing.data, data)) {
			return errors.New("inconsistent bootstrap credential destination")
		}
		if existing.key == destination.key {
			clear(data)
			return nil
		}
	}
	l.files[role] = append(l.files[role], stagedFile{credential: destination, data: data})
	return nil
}

func findCredential(set manifest.Set, ref manifest.SecretReference) (credential, error) {
	for _, secret := range set.Secrets {
		if secret.Metadata.Name != ref.Name {
			continue
		}
		output := secret.Spec.Keys[ref.Key]
		for _, provider := range set.Providers {
			local := provider.Spec.LocalFile
			if provider.Metadata.Name == secret.Spec.Provider && local != nil && output.Key != "" &&
				output.Template == "" && !slices.Contains(controlVolumes, local.Volume) && !strings.HasPrefix(local.Volume, manifest.IncusMetricsVolumePrefix) {
				return credential{local: *local, key: output.Key}, nil
			}
		}
	}
	return credential{}, errors.New("bootstrap inputs require a direct localFile output in a dedicated credential volume")
}

func readInput(filename string, private bool) ([]byte, error) {
	errInput := errors.New("expected a readable, bounded absolute input file with appropriate permissions")
	if !filepath.IsAbs(filename) {
		return nil, errInput
	}
	info, err := os.Lstat(filename)
	if err != nil || !info.Mode().IsRegular() || (private && info.Mode().Perm()&0077 != 0) {
		return nil, errInput
	}
	file, err := os.Open(filename)
	if err != nil {
		return nil, errInput
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || (private && opened.Mode().Perm()&0077 != 0) {
		return nil, errInput
	}
	data, err := io.ReadAll(io.LimitReader(file, maxInput+1))
	if err != nil || len(data) == 0 || len(data) > maxInput {
		clear(data)
		return nil, errInput
	}
	return data, nil
}
