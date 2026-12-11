package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// HandoffStatus verifies the owner of the live management roles, the
// authorized revision on the handoff volume and the broker acknowledgement.
func HandoffStatus(ctx context.Context, cfg Options, project, revision string) (bool, error) {
	raw, err := cfg.Checkpoints.Load(ctx)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	var state checkpoint
	if err != nil || policy.DecodeStrict(raw, &state) != nil || state.Owner == uuid.Nil || state.Epoch == uuid.Nil {
		return false, errors.New("cannot read the bootstrap checkpoint")
	}
	pin, err := readInput(cfg.ServerCert, false)
	if err != nil {
		return false, err
	}
	if state.Scope != checkpointScope(cfg, project, pin) {
		return false, errors.New("bootstrap checkpoint belongs to a different target or source")
	}
	if !state.Authorized || state.PlanOnly {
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
	client, err := incusapi.Connect(ctx, incusapi.Config{
		Endpoint: cfg.Endpoint, Project: project, ServerCertPEM: string(pin),
		ClientCertPEM: string(cert), ClientKeyPEM: string(key), ClusterMember: cfg.ClusterMember,
	})
	if err != nil {
		return false, fmt.Errorf("could not authenticate to the pinned Incus endpoint: %w", err)
	}
	defer client.Close()
	writer, err := incusapi.NewWriter(client)
	if err != nil {
		return false, err
	}
	if state.Broker == "" || state.Reconciler == "" || state.Broker == state.Reconciler {
		return false, errors.New("the bootstrap checkpoint has invalid management roles")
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
	if cfg.BrokerControl != nil {
		if err := cfg.BrokerControl.validate(state.Owner); err != nil {
			return false, err
		}
		return writer.ProbeBrokerControlTCP(ctx, state.Reconciler, uint32(uid), uint32(gid), state.Epoch, cfg.BrokerControl.probe(state.Owner))
	}
	return writer.ProbeBrokerControl(ctx, state.Reconciler, uint32(uid), uint32(gid), state.Epoch)
}
