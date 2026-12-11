package manifest

import (
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lxc/incus/v7/shared/api"
)

type BootstrapPlan struct {
	Reconciler Instance
	Broker     Instance
	Pools      []string
	Networks   []Network
}

func (set Set) validateIncusOps() error {
	err := set.validateSourceSecrets()
	if err != nil || set.IncusOps == nil {
		return err
	}
	return set.validateManagementRoles()
}

// PlanBootstrap adds startup requirements to an already decoded Git snapshot.
func (set Set) PlanBootstrap(authenticatedGit bool) (BootstrapPlan, error) {
	plan, err := set.managementInstances()
	if err != nil {
		return BootstrapPlan{}, err
	}
	if plan.Reconciler.Spec.PowerState != "Running" || plan.Broker.Spec.PowerState != "Running" {
		return BootstrapPlan{}, errors.New("bootstrap requires Running power state for reconciler and broker")
	}
	if authenticatedGit {
		files, err := set.ManagementCredentialFiles()
		if err != nil {
			return BootstrapPlan{}, err
		}
		if files.GitToken == nil {
			return BootstrapPlan{}, errors.New("authenticated Git requires a management Git token")
		}
	}
	plan.Networks = set.managementNetworks(plan)
	plan.Pools, err = set.managementPools(plan)
	return plan, err
}

func (set Set) managementInstances() (BootstrapPlan, error) {
	var plan BootstrapPlan
	if set.Project == nil || set.IncusOps == nil || set.IncusOps.Metadata.Project != set.Project.Metadata.Name {
		return plan, errors.New("bootstrap requires one Project and one IncusOps in the same scope")
	}
	spec := set.IncusOps.Spec
	for _, instance := range set.Instances {
		if instance.Metadata.Project != set.Project.Metadata.Name {
			continue
		}
		switch instance.Metadata.Name {
		case spec.ReconcilerRef.Name:
			plan.Reconciler = instance
		case spec.BrokerRef.Name:
			plan.Broker = instance
		}
	}
	if plan.Reconciler.Metadata.Name == "" || plan.Broker.Metadata.Name == "" {
		return plan, errors.New("management role reference must select a declared same-project Instance")
	}
	return plan, nil
}

func (set Set) validateManagementRoles() error {
	plan, err := set.managementInstances()
	if err != nil {
		return err
	}
	if set.Project.Spec.Incus.Config["features.storage.volumes"] != "true" {
		return errors.New("management credentials require project-local storage volumes")
	}
	for _, role := range []Instance{plan.Reconciler, plan.Broker} {
		if len(role.Spec.DNS) != 0 {
			return errors.New("management roles cannot opt into public DNS")
		}

		if role.Spec.Incus.Type != api.InstanceTypeContainer || role.Spec.Source == nil {
			return errors.New("management roles must be OCI containers with an inline source")
		}
		image, _ := role.Spec.ImportImage()
		if image.Source.OCI == nil || image.Source.OCI.PullAuth != nil {
			return errors.New("management role image must be available as a public OCI Image during bootstrap")
		}
		if len(role.Spec.ConfigurationRefs) != 0 {
			return errors.New("management roles cannot reference workload Configurations")
		}
	}
	if ref := set.IncusOps.Spec.MetricsConsumer; ref != nil {
		if err := set.validateMetricsConsumer(ref.Name); err != nil {
			return err
		}
	}
	if ref := set.IncusOps.Spec.StatusConsumer; ref != nil {
		if err := set.ValidateStatusConsumer(ref.Name); err != nil {
			return err
		}
	}
	_, err = set.managementPools(plan)
	return err
}

func (set Set) validateMetricsConsumer(name string) error {
	for _, instance := range set.Instances {
		if instance.Metadata.Name != name || instance.Metadata.Project != set.IncusOps.Metadata.Project {
			continue
		}
		if instance.Spec.Incus.Type != api.InstanceTypeContainer {
			return errors.New("metrics consumer must be a container Instance")
		}
		if instance.Spec.Incus.Devices != nil {
			for _, device := range *instance.Spec.Incus.Devices {
				if path := device["path"]; path == IncusMetricsMount || strings.HasPrefix(path, IncusMetricsMount+"/") {
					return errors.New("metrics mount conflicts with an Instance disk")
				}
			}
		}
		for _, ref := range instance.Spec.ConfigurationRefs {
			for _, cfg := range set.Configurations {
				if cfg.Metadata.Project == instance.Metadata.Project && cfg.Metadata.Name == ref.Name {
					for target := range cfg.Spec.Files {
						if pathsOverlap(target, IncusMetricsMount) {
							return errors.New("metrics mount conflicts with a Configuration file")
						}
					}
				}
			}
		}
		return nil
	}
	return errors.New("metrics consumer reference must select a declared same-project Instance")
}

// ValidateStatusConsumer prevents the generated read-only attachment from
// masking a declared disk or file and excludes both management roles.
func (set Set) ValidateStatusConsumer(name string) error {
	for _, instance := range set.Instances {
		if instance.Metadata.Name != name || set.IncusOps == nil || instance.Metadata.Project != set.IncusOps.Metadata.Project {
			continue
		}
		if instance.Spec.Incus.Type != api.InstanceTypeContainer || ManagementName(name) ||
			name == set.IncusOps.Spec.ReconcilerRef.Name || name == set.IncusOps.Spec.BrokerRef.Name {
			break
		}
		collides := func(path string) bool {
			return path != "" && path != "/" && (path == DeploymentStatusMount ||
				strings.HasPrefix(path, DeploymentStatusMount+"/") || strings.HasPrefix(DeploymentStatusMount, path+"/"))
		}
		if instance.Spec.Incus.Devices != nil {
			for _, device := range *instance.Spec.Incus.Devices {
				if collides(device["path"]) {
					return errors.New("deployment status mount conflicts with an Instance disk")
				}
			}
		}
		for _, ref := range instance.Spec.ConfigurationRefs {
			for _, cfg := range set.Configurations {
				if cfg.Metadata.Project == instance.Metadata.Project && cfg.Metadata.Name == ref.Name {
					for target := range cfg.Spec.Files {
						if collides(target) {
							return errors.New("deployment status mount conflicts with a Configuration file")
						}
					}
				}
			}
		}
		return nil
	}
	return errors.New("deployment status consumer must select a declared same-project container")
}

func (set Set) managementPools(plan BootstrapPlan) ([]string, error) {
	var pending []Identity
	pools := make(map[string]bool)
	addVolumeRefs := func(project, member string, refs []Reference) error {
		for _, ref := range refs {
			id, err := ref.identity(project)
			if err != nil || id.Kind != StorageVolumeKind || id.Project != project {
				return errors.New("bootstrap dependencies must be declared same-project StorageVolumes")
			}
			if id.Member == "" {
				id.Member = member
			}
			pending = append(pending, id)
		}
		return nil
	}
	for _, role := range []Instance{plan.Reconciler, plan.Broker} {
		roots := 0
		if role.Spec.Incus.Devices != nil {
			for _, device := range *role.Spec.Incus.Devices {
				pool := device["pool"]
				pools[pool] = true
				if device["path"] == "/" {
					roots++
				} else {
					pending = append(pending, Identity{Kind: StorageVolumeKind, Project: role.Metadata.Project, Pool: pool, Name: device["source"], Member: placementMember(role.Spec.Placement)})
				}
			}
		}
		if roots != 1 {
			return nil, errors.New("each management Instance requires one explicit root storage pool")
		}
		if err := addVolumeRefs(role.Metadata.Project, placementMember(role.Spec.Placement), role.Spec.DependsOn); err != nil {
			return nil, err
		}
	}
	volumes := make(map[Identity]StorageVolumeSpec, len(set.StorageVolumes))
	for _, volume := range set.StorageVolumes {
		volumes[Identity{Kind: StorageVolumeKind, Project: volume.Metadata.Project, Pool: volume.Spec.Pool, Name: volume.Metadata.Name, Member: placementMember(volume.Spec.Placement)}] = volume.Spec
	}
	seen := make(map[Identity]bool)
	for len(pending) > 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen[id] {
			continue
		}
		seen[id] = true
		spec, found := volumes[id]
		if !found {
			return nil, errors.New("management volume must be declared in the same snapshot")
		}
		pools[id.Pool] = true
		if err := addVolumeRefs(id.Project, id.Member, spec.DependsOn); err != nil {
			return nil, err
		}
	}
	for _, pool := range set.StoragePools {
		if pools[pool.Metadata.Name] {
			pools[pool.Metadata.Name] = false
		}
	}
	for _, missing := range pools {
		if missing {
			return nil, errors.New("management storage pool must be declared in the same snapshot")
		}
	}
	return slices.Sorted(maps.Keys(pools)), nil
}

func (set Set) managementNetworks(plan BootstrapPlan) []Network {
	index := set.NetworkIndex()
	var ordered []Network
	seen := make(map[string]bool)
	for _, role := range []Instance{plan.Reconciler, plan.Broker} {
		if role.Spec.NetworkRef == nil {
			continue
		}
		network := index[role.Spec.NetworkRef.Name]
		if uplink := network.Spec.UplinkRef; uplink != nil && !seen[uplink.Name] {
			ordered = append(ordered, index[uplink.Name])
			seen[uplink.Name] = true
		}
		if !seen[network.Metadata.Name] {
			ordered = append(ordered, network)
			seen[network.Metadata.Name] = true
		}
	}
	return ordered
}
