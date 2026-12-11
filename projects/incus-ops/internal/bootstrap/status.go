package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// HandoffStatus verifies the owner of the live management roles, the
// authorized revision on the handoff volume and the broker acknowledgement.
func HandoffStatus(ctx context.Context, cfg Options, project, revision string) (_ bool, err error) {
	raw, err := cfg.Checkpoints.Load(ctx)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errors.New("cannot read the bootstrap checkpoint")
	}
	state, err := decodeCheckpoint(raw)
	if err != nil {
		return false, errors.New("cannot read the bootstrap checkpoint")
	}
	pin, err := readInput(cfg.ServerCert, false)
	if err != nil {
		return false, err
	}
	scope, err := newScopeInputs(cfg, project, pin)
	if err != nil {
		return false, err
	}
	state, upgrade, scopeErr := matchScope(state, scope)
	var mismatch *ScopeMismatchError
	if scopeErr != nil && !errors.As(scopeErr, &mismatch) {
		return false, scopeErr
	}
	// A changed scope input of a handed-off target rebinds only after the
	// live roles prove below that this checkpoint owns the target.
	rebind := mismatch != nil
	defer func() {
		if rebind && err != nil && !errors.Is(err, scopeErr) {
			err = fmt.Errorf("%w; cannot rebind: %w", scopeErr, err)
		}
	}()
	if !state.Authorized || state.PlanOnly {
		// Plan reservations own no Incus resources; Apply supersedes them.
		return false, nil
	}
	if !gitRevision.MatchString(revision) || state.Revision != revision {
		return false, errors.New("the checkpoint does not match the reviewed bootstrap revision")
	}
	cert, err := readInput(cfg.ClientCert, false)
	if err != nil {
		return false, err
	}
	key, err := readInput(cfg.ClientKey, true)
	if err != nil {
		return false, err
	}
	defer clear(key)
	if state.Broker == "" || state.Reconciler == "" || state.Broker == state.Reconciler {
		return false, errors.New("the bootstrap checkpoint has invalid management roles")
	}
	connection := incusapi.Config{
		Endpoint: cfg.Endpoint, Project: project, ServerCertPEM: string(pin),
		ClientCertPEM: string(cert), ClientKeyPEM: string(key), ClusterMember: cfg.ClusterMember,
	}
	client, err := incusapi.Connect(ctx, connection)
	if err != nil {
		return false, fmt.Errorf("could not authenticate to the pinned Incus endpoint: %w", err)
	}
	// A deployment bootstrapped before its server joined a cluster has no
	// configured member, while its reconciler now runs member-scoped. Read
	// the reconciler's member and verify the handoff there.
	verify := cfg
	if client.Clustered() && cfg.ClusterMember == "" {
		role, _, err := client.GetInstance(ctx, state.Reconciler)
		client.Close()
		if err != nil || role == nil || role.Location == "" {
			return false, errors.New("cannot locate the reconciler on the Incus cluster")
		}
		connection.ClusterMember, verify.ClusterMember = role.Location, role.Location
		if client, err = incusapi.Connect(ctx, connection); err != nil {
			return false, fmt.Errorf("could not authenticate to the reconciler's Incus cluster member: %w", err)
		}
	}
	defer client.Close()
	writer, err := incusapi.NewWriter(client)
	if err != nil {
		return false, err
	}
	var pool, managementIdentity string
	var uid, gid uint64
	for _, name := range []string{state.Broker, state.Reconciler} {
		role, _, err := writer.GetInstance(ctx, name)
		if err != nil || role == nil || role.Config[incusapi.BootstrapOwnerKey] != state.Owner.String() {
			return false, errors.New("cannot verify the bootstrap owner of both management roles")
		}
		identity := role.Config[incusapi.BootstrapIdentityKey]
		if !policy.ValidDigest(identity) || (managementIdentity != "" && managementIdentity != identity) {
			return false, errors.New("the live management identities do not match")
		}
		managementIdentity = identity
		if name == state.Reconciler {
			for _, device := range role.Devices {
				if device["type"] == "disk" && device["source"] == manifest.HandoffVolume {
					pool = device["pool"]
				}
			}
			if (rebind || upgrade) && !reconcilerSourceMatches(role.Config["oci.entrypoint"], verify, project, state.Owner) {
				return false, errors.New("the running reconciler uses a different project or Git source")
			}
			uid, _ = strconv.ParseUint(role.Config["oci.uid"], 10, 32)
			gid, _ = strconv.ParseUint(role.Config["oci.gid"], 10, 32)
		}
	}
	if pool == "" || uid == 0 || gid == 0 {
		return false, errors.New("cannot verify the handoff mount and management user")
	}
	volume, err := writer.RetainedBootstrapVolume(ctx, pool, manifest.HandoffVolume, state.Owner)
	if err != nil {
		return false, err
	}
	marker, err := volume.Read(ctx, "/"+HandoffFile, uint32(uid), uint32(gid), 0600, 128)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		if rebind {
			return false, errors.New("the handoff marker is missing")
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// A management promotion updates the marker for its new image and
	// revision. The checkpoint still binds the original bootstrap review.
	recordedRevision, identity, ok := strings.Cut(string(marker), "\n")
	if !ok || !gitRevision.MatchString(recordedRevision) || identity != managementIdentity+"\n" {
		return false, errors.New("the live handoff marker does not match the running management roles")
	}
	var done bool
	if cfg.BrokerControl != nil {
		if err := cfg.BrokerControl.validate(state.Owner); err != nil {
			return false, err
		}
		done, err = writer.ProbeBrokerControlTCP(ctx, state.Reconciler, uint32(uid), uint32(gid), state.Epoch, cfg.BrokerControl.probe(state.Owner))
	} else {
		done, err = writer.ProbeBrokerControl(ctx, state.Reconciler, uint32(uid), uint32(gid), state.Epoch)
	}
	if err != nil || !done {
		if rebind && err == nil {
			return false, errors.New("the live handoff did not verify")
		}
		return done, err
	}
	if rebind || upgrade {
		// The live roles carry this checkpoint's owner and the verified
		// handoff, so the checkpoint belongs to the target behind the current
		// inputs. Binding keeps the original bootstrap review. A failed
		// upgrade write keeps the matching version 1 scope for the next run.
		state.Scope, state.Target = "", scope.target
		if err := saveStoredCheckpoint(ctx, cfg.Checkpoints, state); err != nil && rebind {
			return false, err
		}
	}
	return true, nil
}

// reconcilerSourceMatches checks the project, Git source and controller that
// bootstrap wrote into the reconciler entrypoint.
func reconcilerSourceMatches(entrypoint string, cfg Options, project string, owner uuid.UUID) bool {
	args, err := shellquote.Split(entrypoint)
	if err != nil {
		return false
	}
	want := map[string]string{"-project": project, "-url": cfg.Git.URL, "-ref": cfg.Git.Ref,
		"-path": cfg.Git.Path, "-controller-id": owner.String(), "-cluster-member": cfg.ClusterMember}
	if slices.Contains(args, "-cluster-config") && !slices.Contains(args, "-cluster-member") {
		// A cluster-mode reconciler reads its enrollment from a file; the
		// role was found on the configured member.
		delete(want, "-cluster-member")
	}
	seen := map[string]int{}
	for i, arg := range args {
		if _, ok := want[arg]; ok {
			seen[arg]++
			if i+1 >= len(args) || args[i+1] != want[arg] {
				return false
			}
		}
	}
	for flag, value := range want {
		if expected := min(len(value), 1); seen[flag] != expected {
			return false
		}
	}
	return true
}
