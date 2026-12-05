package main

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
)

type managementRoles struct {
	native            nativeFixture
	project, network  string
	endpoint, gitURL  string
	controller, epoch uuid.UUID
	localFile         bool
}

func (r managementRoles) start(role string) error {
	pool := r.native.pool
	mounts := map[string]map[string]string{
		"root":    {"type": "disk", "pool": pool, "path": "/"},
		"network": {"type": "nic", "network": r.network, "name": "eth0"},
	}
	mount := func(volume, path, readOnly string) {
		mounts[volume] = map[string]string{"type": "disk", "pool": pool, "source": volume, "path": path, "readonly": readOnly}
	}
	mount("ops-bins", "/ops-bins", "true")
	config := map[string]string{"boot.autostart": "false", "security.idmap.isolated": "true"}
	args := []string{"/ops-bins/candidate", role, "run"}
	switch role {
	case "broker":
		mount("ops-policy", "/ops-policy", "true")
		mount("ops-broker-ack", "/ops-ack", "false")
		mount("ops-broker-state", "/ops-state", "false")
		mount("ops-sockets", "/ops-socket", "false")
		providerPath := "/ops-provider"
		providerArgs := []string{"-token-file", providerPath + "/token"}
		if r.localFile {
			providerPath = "/ops-credentials/ops-broker-keys"
			providerArgs = []string{"-credentials-dir", "/ops-credentials"}
		}
		mount("ops-broker-keys", providerPath, "true")
		config["environment.SSL_CERT_FILE"] = providerPath + "/ca.crt"
		args = append(args,
			"-policy-dir", "/ops-policy", "-ack-dir", "/ops-ack", "-state-dir", "/ops-state/private",
			"-socket-dir", "/ops-socket", "-epoch", r.epoch.String(),
			"-metrics-listen", "127.0.0.1:19090", "-initialize-state")
		args = append(args, providerArgs...)
	case "reconcile":
		mount("ops-policy", "/ops-policy", "false")
		mount("ops-broker-ack", "/ops-ack", "true")
		mount("ops-journal", "/ops-journal", "false")
		mount("ops-reconcile-keys", "/ops-keys", "true")
		mount("ops-launch-contracts", "/ops-contracts", "false")
		args = append(args,
			"-controller-id", r.controller.String(), "-endpoint", r.endpoint, "-project", r.project,
			"-server-cert", "/ops-keys/server.crt", "-client-cert", "/ops-keys/client.crt", "-client-key", "/ops-keys/client.key",
			"-url", r.gitURL, "-ref", sourceRef, "-ca-file", "/ops-keys/git-ca.crt", "-token-file", "/ops-keys/git-token", "-poll-interval", "2s",
			"-pool", pool, "-journal", "/ops-journal/journal.db", "-policy-dir", "/ops-policy", "-ack-dir", "/ops-ack", "-policy-epoch", r.epoch.String(),
			"-launch-pool", pool, "-wrapper-volume", "ops-launch-wrapper", "-contract-volume", "ops-launch-contracts", "-socket-volume", "ops-sockets",
			"-contract-dir", "/ops-contracts", "-initialize-journal", "-apply", "-allow-power")
	default:
		return fmt.Errorf("invalid fixture role %q", role)
	}
	args = append([]string{"/bin/sh", "-ec", `exec "$@" >/tmp/proof-status.log 2>&1`, "--"}, args...)
	config["oci.entrypoint"] = shellquote.Join(args...)
	name := "ops-" + role
	req := api.InstancesPost{
		Name: name, Type: api.InstanceTypeContainer,
		InstancePut: api.InstancePut{Profiles: []string{}, Config: config, Devices: mounts},
		Source:      api.InstanceSource{Type: "image", Protocol: "oci", Server: "https://registry-1.docker.io", Alias: image},
	}
	if err := wait(r.native.CreateInstance(req)); err != nil {
		return fmt.Errorf("create %s: %w", role, err)
	}
	if role == "broker" && r.localFile {
		if err := r.native.CreateInstanceFile(name, "/ops-credentials", incus.InstanceFileArgs{
			Content: strings.NewReader(""), Mode: 0755, Type: "directory",
		}); err != nil {
			return err
		}
	}
	for _, device := range mounts {
		if device["type"] != "disk" || device["path"] == "/" {
			continue
		}
		file := incus.InstanceFileArgs{Content: strings.NewReader(""), Mode: 0755, Type: "directory"}
		if err := r.native.CreateInstanceFile(name, device["path"], file); err != nil {
			return fmt.Errorf("prepare %s mount: %w", role, err)
		}
	}
	if err := power(r.native, name, "start"); err != nil {
		return fmt.Errorf("start %s: %w", role, err)
	}
	return nil
}
