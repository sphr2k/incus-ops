package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/initartifact"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

func (d *deployment) stage(ctx context.Context, cfg Options, set manifest.Set, pin []byte) error {
	fingerprint, err := d.releaseFingerprint(ctx)
	if err != nil {
		return err
	}
	process, err := d.writer.OCIImageProcess(ctx, fingerprint)
	if err != nil || process.User.UID == 0 || process.User.GID == 0 {
		return errors.New("bootstrap requires a release image with a verifiable non-root user")
	}
	d.uid, d.gid = process.User.UID, process.User.GID
	defaults := process.Defaults()
	for i := range d.layout.roles {
		d.layout.roles[i].Config["oci.uid"] = defaults["oci.uid"]
		d.layout.roles[i].Config["oci.gid"] = defaults["oci.gid"]
	}
	for _, files := range d.layout.files {
		for _, file := range files {
			if file.local.UID != d.uid || file.local.GID != d.gid {
				return errors.New("credential provider UID and GID must match the release image user")
			}
		}
	}
	if err := d.prepareVolumes(ctx, cfg, pin, set.IncusOps.Spec.MetricsConsumer); err != nil {
		return err
	}
	if cluster := set.Cluster(); cluster != nil {
		if err := d.stageClusterConfig(ctx, cluster); err != nil {
			return fmt.Errorf("stage the cluster config: %w", err)
		}
	}
	d.commands(cfg, set, fingerprint)
	for _, role := range d.layout.roles {
		if err := d.prepareRole(ctx, role); err != nil {
			return fmt.Errorf("prepare %s: %w", role.Name, err)
		}
	}
	if len(process.Args) != 0 && process.Args[0] == initartifact.RuntimePath {
		if err := d.writer.VerifyBootstrapInit(ctx, d.layout.roles[0].Name); err != nil {
			return err
		}
	} else if !d.state.Authorized {
		binary, err := d.writer.ReadBootstrapBinary(ctx, d.layout.roles[0].Name)
		if err != nil {
			return fmt.Errorf("read the pinned release launch wrapper: %w", err)
		}
		if err := d.volumes[wrapper].Publish(ctx, "/incus-ops", 0, 0, 0755, binary); err != nil {
			return fmt.Errorf("stage the pinned release launch wrapper: %w", err)
		}
	} else if _, err := d.volumes[wrapper].Read(ctx, "/incus-ops", 0, 0, 0755, incusapi.MaxBootstrapBinary); err != nil {
		return errors.New("cannot verify the previously installed launch wrapper")
	}
	// Start the broker first. The reconciler verifies its own runtime and
	// Git access, then waits for authorization without running controllers.
	for _, index := range []int{1, 0} {
		role := d.layout.roles[index]
		if err := d.startRole(ctx, role); err != nil {
			return fmt.Errorf("start %s: %w", role.Name, err)
		}
	}
	return nil
}

func (d deployment) releaseFingerprint(ctx context.Context) (string, error) {
	if !d.state.Authorized {
		fingerprint, err := d.writer.ImportOCIImage(ctx, d.layout.roles[0].Source, d.layout.image.Architecture, true)
		if err != nil {
			return "", fmt.Errorf("import the pinned management release: %w", err)
		}
		return fingerprint, nil
	}
	live, _, err := d.writer.GetInstance(ctx, d.layout.roles[0].Name)
	if err != nil || live == nil || live.Config[incusapi.BootstrapOwnerKey] != d.state.Owner.String() ||
		live.Config[incusapi.BootstrapIdentityKey] != d.identity {
		return "", errors.New("previously handed-off reconciler no longer has its original identity")
	}
	fingerprint := live.Config["volatile.base_image"]
	if err := d.writer.LocalOCIImage(ctx, fingerprint, d.layout.image.Architecture, true); err != nil {
		return "", errors.New("previously handed-off release image is unavailable")
	}
	return fingerprint, nil
}

func (d deployment) prepareVolumes(ctx context.Context, cfg Options, pin []byte, metricsConsumer *manifest.NamedReference) error {
	openVolume := func(name string, uid, gid uint32, mode int) (incusapi.BootstrapVolume, error) {
		volume, err := d.writer.BootstrapVolume(ctx, d.layout.pool, name, d.state.Owner, d.identity, !d.state.Authorized)
		if err == nil && !d.state.Authorized {
			err = volume.Directory(ctx, "/", uid, gid, mode)
		}
		if err != nil {
			return volume, fmt.Errorf("prepare volume %s: %w", name, err)
		}
		d.volumes[name] = volume
		return volume, nil
	}
	for _, name := range controlVolumes {
		uid, gid, mode := d.uid, d.gid, 0700
		switch name {
		case wrapper:
			uid, gid, mode = 0, 0, 0755
		case certExportVolume:
			mode = 0750
		}
		if _, err := openVolume(name, uid, gid, mode); err != nil {
			return err
		}
	}
	if metricsConsumer != nil {
		if _, err := openVolume(manifest.IncusMetricsVolume(metricsConsumer.Name), d.uid, d.gid, 0755); err != nil {
			return err
		}
	}
	if !d.state.Authorized {
		if err := d.volumes[brokerState].Directory(ctx, "/private", d.uid, d.gid, 0700); err != nil {
			return fmt.Errorf("prepare broker state directory: %w", err)
		}
	}
	publish := func(volume incusapi.BootstrapVolume, name string, data []byte) error {
		if !d.state.Authorized {
			return volume.Publish(ctx, name, d.uid, d.gid, 0400, data)
		}
		current, err := volume.Read(ctx, name, d.uid, d.gid, 0400, len(data))
		defer clear(current)
		if err != nil || !slices.Equal(current, data) {
			return incusapi.ErrBootstrapResource
		}
		return nil
	}
	for _, files := range d.layout.files {
		for _, file := range files {
			volume, exists := d.volumes[file.local.Volume]
			if !exists {
				var err error
				volume, err = openVolume(file.local.Volume, d.uid, d.gid, 0700)
				if err != nil {
					return err
				}
			}
			if !d.state.Authorized {
				directory := ""
				for _, component := range strings.Split(file.local.Directory, "/") {
					directory += "/" + component
					if err := volume.Directory(ctx, directory, d.uid, d.gid, 0700); err != nil {
						return fmt.Errorf("prepare credential directory: %w", err)
					}
				}
			}
			if err := publish(volume, file.file(), file.data); err != nil {
				return fmt.Errorf("stage credential in %s: %w", file.local.Volume, err)
			}
		}
	}
	if err := publish(d.volumes[inputs], "/server.crt", pin); err != nil {
		return fmt.Errorf("stage Incus server pin: %w", err)
	}
	if cfg.Git.CAFile != "" {
		ca, err := readInput(cfg.Git.CAFile, false)
		if err != nil {
			return err
		}
		if err := publish(d.volumes[inputs], "/git-ca.crt", ca); err != nil {
			return fmt.Errorf("stage Git CA: %w", err)
		}
	}
	return nil
}

func (d *deployment) commands(cfg Options, set manifest.Set, fingerprint string) {
	for index := range d.layout.roles {
		req := &d.layout.roles[index]
		req.Source = api.InstanceSource{Type: "image", Fingerprint: fingerprint}
		req.Config[incusapi.BootstrapOwnerKey] = d.state.Owner.String()
		req.Config[incusapi.BootstrapIdentityKey] = d.identity
		for _, file := range d.layout.files[index] {
			d.mount(req, file.local.Volume, credentialTarget+"/"+file.local.Volume, "true")
		}
	}
	reconciler := &d.layout.roles[0]
	controlArgs := []string{"-control-dir", "/ops-broker-control"}
	d.mount(reconciler, brokerControlVolume, "/ops-broker-control", "true")
	d.mount(reconciler, journalVolume, "/ops-journal", "false")
	d.mount(reconciler, certStorageVolume, "/ops-certs", "false")
	d.mount(reconciler, certExportVolume, "/ops-cert-export", "false")
	d.mount(reconciler, contracts, "/ops-contracts", "false")
	d.mount(reconciler, handoff, handoffMount, "false")
	d.mount(reconciler, inputs, "/ops-inputs", "true")
	spec := set.IncusOps.Spec.Credentials
	cert, _ := findCredential(set, spec.IncusClientCertificate)
	key, _ := findCredential(set, spec.IncusClientKey)
	args := []string{incusapi.BootstrapBinary, "reconcile", "run",
		"-controller-id", d.state.Owner.String(), "-endpoint", cfg.Endpoint, "-project", set.Project.Metadata.Name,
		"-server-cert", "/ops-inputs/server.crt", "-client-cert", cert.target(), "-client-key", key.target(),
		"-url", cfg.Git.URL, "-ref", cfg.Git.Ref, "-path", cfg.Git.Path,
		"-journal", "/ops-journal/journal.db",
		"-cert-storage-dir", "/ops-certs",
		"-cert-export-dir", "/ops-cert-export",
	}
	if cfg.ACMECA != "" {
		args = append(args, "-acme-ca", cfg.ACMECA)
	}
	if cfg.ACMEEmail != "" {
		args = append(args, "-acme-email", cfg.ACMEEmail)
	}
	if set.Cluster() != nil {
		// The reconciler starts in cluster mode on the enrollment staged in
		// its handoff directory, as after the management handoff that
		// switches an existing deployment.
		args = append(args, "-cluster-config", clusterConfigPath)
	} else if cfg.ClusterMember != "" {
		args = append(args, "-cluster-member", cfg.ClusterMember)
	}
	args = append(args, controlArgs...)
	args = append(args, "-policy-epoch", d.state.Epoch.String(),
		"-launch-pool", d.layout.pool, "-wrapper-volume", wrapper, "-contract-volume", contracts, "-socket-volume", sockets,
		"-contract-dir", "/ops-contracts", "-initialize-journal", "-apply", "-allow-power",
		"-bootstrap-state-dir", handoffMount, "-bootstrap-revision", cfg.Revision, "-management-identity", d.identity,
	)
	if consumer := set.IncusOps.Spec.MetricsConsumer; consumer != nil {
		d.mount(reconciler, manifest.IncusMetricsVolume(consumer.Name), manifest.IncusMetricsMount, "false")
		args = append(args, "-incus-metrics")
	}
	if spec.GitToken != nil {
		git, _ := findCredential(set, *spec.GitToken)
		args = append(args, "-token-file", git.target())
	}
	if cfg.Git.CAFile != "" {
		args = append(args, "-ca-file", "/ops-inputs/git-ca.crt")
	}
	for _, pool := range set.StoragePools {
		args = append(args, "-pool", pool.Metadata.Name)
	}
	if cfg.BrokerControl != nil {
		args = append(args,
			"-control-url", cfg.BrokerControl.ConnectURL,
			"-control-deployment", d.state.Owner.String(),
			"-control-member", cfg.BrokerControl.Member.String(),
			"-control-tls-cert", cfg.BrokerControl.ReconcilerCertPath,
			"-control-tls-key", cfg.BrokerControl.ReconcilerKeyPath,
			"-control-server-ca", cfg.BrokerControl.CAPath,
		)
		for _, pin := range cfg.BrokerControl.BrokerPins {
			args = append(args, "-control-broker-pin", pin)
		}
	}
	// Last, where an upgrade of an earlier deployment appends it as well.
	args = append(args, "-credentials-dir", credentialTarget)
	reconciler.Config["oci.entrypoint"] = shellquote.Join(args...)

	broker := &d.layout.roles[1]
	d.mount(broker, brokerControlVolume, "/ops-broker-control", "false")
	d.mount(broker, brokerState, "/ops-state", "false")
	d.mount(broker, sockets, "/ops-socket", "false")
	d.mount(broker, certExportVolume, "/ops-cert-export", "true")
	brokerArgs := append([]string{incusapi.BootstrapBinary, "broker", "run"}, controlArgs...)
	// The broker holds no credential and ignores -credentials-dir and
	// -cert-export-dir. They and the export mounts stay so that a new
	// deployment has the same role layout as an upgraded one.
	brokerArgs = append(brokerArgs, "-state-dir", "/ops-state/private", "-socket-dir", "/ops-socket", "-credentials-dir", credentialTarget, "-cert-export-dir", "/ops-cert-export", "-epoch", d.state.Epoch.String(), "-initialize-state", "-bootstrap-identity", d.identity)
	if cfg.BrokerControl != nil {
		brokerArgs = append(brokerArgs,
			"-control-listen", cfg.BrokerControl.ListenAddress,
			"-control-deployment", d.state.Owner.String(),
			"-control-member", cfg.BrokerControl.Member.String(),
			"-control-tls-cert", cfg.BrokerControl.BrokerCertPath,
			"-control-tls-key", cfg.BrokerControl.BrokerKeyPath,
			"-control-client-ca", cfg.BrokerControl.CAPath,
		)
		for _, pin := range cfg.BrokerControl.ReconcilerPins {
			brokerArgs = append(brokerArgs, "-control-reconciler-pin", pin)
		}
	}
	broker.Config["oci.entrypoint"] = shellquote.Join(brokerArgs...)
}

// clusterConfigPath is where the reconciler reads its staged enrollment.
const clusterConfigPath = handoffMount + "/" + manifest.ClusterConfigName

// stageClusterConfig marks every declared member with its enrollment and
// writes the enrollment to the handoff volume. A member keeps an existing
// marker, which a declared enrollment must equal; an unmarked member
// receives its declared enrollment or a new one. The markers persist
// generated enrollments, so a rerun renders the same file. After
// authorization a rerun only verifies it: a later management handoff owns
// the file from then on.
func (d deployment) stageClusterConfig(ctx context.Context, cluster *manifest.ClusterSpec) error {
	enrollments := make(map[string]uuid.UUID, len(cluster.Members))
	for _, member := range cluster.Members {
		var want uuid.UUID
		if member.Enrollment != "" {
			want = uuid.MustParse(member.Enrollment)
		}
		id, err := d.writer.EnsureMemberEnrollment(ctx, member.Name, want, !d.state.Authorized)
		if err != nil {
			return fmt.Errorf("enrollment of member %s: %w", member.Name, err)
		}
		enrollments[member.Name] = id
	}
	data, err := cluster.ConfigFile(enrollments)
	if err != nil {
		return err
	}
	name := "/" + manifest.ClusterConfigName
	if !d.state.Authorized {
		return d.volumes[handoff].Publish(ctx, name, d.uid, d.gid, 0600, data)
	}
	current, err := d.volumes[handoff].Read(ctx, name, d.uid, d.gid, 0600, len(data))
	if err != nil || !slices.Equal(current, data) {
		return incusapi.ErrBootstrapResource
	}
	return nil
}

func (d deployment) mount(instance *api.InstancesPost, volume, target, readOnly string) {
	instance.Devices[volume] = map[string]string{
		"type": "disk", "pool": d.layout.pool, "source": volume, "path": target, "readonly": readOnly,
	}
}

func (d deployment) readRole(ctx context.Context, expected api.InstancesPost) (*api.Instance, error) {
	live, _, err := d.writer.GetInstance(ctx, expected.Name)
	if err != nil {
		return nil, err
	}
	if !bootstrapRoleMatches(live, expected, d.writer.Project()) {
		return nil, incusapi.ErrBootstrapResource
	}
	return live, nil
}

func bootstrapRoleMatches(live *api.Instance, expected api.InstancesPost, project string) bool {
	if live == nil || live.Name != expected.Name || (live.Project != "" && live.Project != project) ||
		live.Type != string(expected.Type) || live.Architecture != expected.Architecture ||
		live.Config["volatile.base_image"] != expected.Source.Fingerprint ||
		!slices.Equal(live.Profiles, expected.Profiles) ||
		!maps.EqualFunc(live.Devices, expected.Devices, maps.Equal[map[string]string]) {
		return false
	}
	for key, value := range expected.Config {
		// Always-owned managed keys are planned as updates and repaired by the
		// reconciler; they do not identify the handed-off role.
		if !ownership.InstanceLimit(key) && live.Config[key] != value {
			return false
		}
	}
	return true
}

func (d deployment) prepareRole(ctx context.Context, expected api.InstancesPost) error {
	live, err := d.readRole(ctx, expected)
	if api.StatusErrorCheck(err, http.StatusNotFound) && !d.state.Authorized {
		id, createErr := d.writer.CreateInstance(ctx, expected)
		if createErr != nil {
			return createErr
		}
		if err := d.waitOperation(ctx, id); err != nil {
			return err
		}
		live, err = d.readRole(ctx, expected)
	}
	if err != nil {
		return err
	}
	if live.StatusCode != api.Stopped || d.state.Authorized {
		return nil
	}
	if err := d.writer.EnsureBootstrapGuestMount(ctx, expected.Name, credentialTarget); err != nil {
		return err
	}
	for _, device := range expected.Devices {
		if target := device["path"]; strings.HasPrefix(target, "/ops-") {
			if err := d.writer.EnsureBootstrapGuestMount(ctx, expected.Name, target); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d deployment) startRole(ctx context.Context, expected api.InstancesPost) error {
	live, err := d.readRole(ctx, expected)
	if err != nil || live.StatusCode == api.Running {
		return err
	}
	if live.StatusCode != api.Stopped {
		return errors.New("management role must be stopped before bootstrap starts it")
	}
	id, err := d.writer.ChangePower(ctx, expected.Name, "start")
	if err != nil {
		return err
	}
	return d.waitOperation(ctx, id)
}

func (d deployment) waitOperation(ctx context.Context, id uuid.UUID) error {
	operation, err := d.writer.WaitOperation(ctx, id)
	if err != nil {
		return err
	}
	if operation.StatusCode != api.Success {
		return fmt.Errorf("native operation %s: %s", operation.StatusCode, operation.Err)
	}
	return nil
}
