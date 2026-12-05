package enrollment

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/k0sproject/rig/v2/cmd"
	rigssh "github.com/k0sproject/rig/v2/protocol/ssh"
	"github.com/k0sproject/rig/v2/sh"
	"github.com/k0sproject/rig/v2/sshconfig"
	"github.com/lxc/incus/v7/shared/api"
)

const maxLocalResponse = 1 << 20

type localAPI interface {
	request(context.Context, string, string, string, any, any) (string, error)
}

type rigAPI struct {
	client *cmd.Executor
}

func connectRig(ctx context.Context, cfg Options) (rigAPI, func(), error) {
	info, err := os.Stat(cfg.KnownHosts)
	if err != nil || !info.Mode().IsRegular() {
		return rigAPI{}, nil, errors.New("an explicit readable known_hosts file is required")
	}
	ssh := rigssh.Config{
		Address: cfg.SSHHost, User: cfg.SSHUser, Port: cfg.SSHPort, IgnoreSSHConfig: true,
		SSHConfigOptions: sshconfig.OptionArguments{
			"StrictHostKeyChecking": "yes", "UserKnownHostsFile": cfg.KnownHosts,
			"GlobalKnownHostsFile": "/dev/null", "BatchMode": "yes",
		},
	}
	if cfg.SSHKey != "" {
		if !filepath.IsAbs(cfg.SSHKey) {
			return rigAPI{}, nil, errors.New("the SSH key path must be absolute")
		}
		ssh.KeyPath = &cfg.SSHKey
	}
	conn, err := rigssh.NewConnection(ssh)
	if err != nil {
		return rigAPI{}, nil, errors.New("cannot configure the Rig SSH transport")
	}
	if err := conn.Connect(ctx); err != nil {
		conn.Disconnect()
		return rigAPI{}, nil, errors.New("could not authenticate to the SSH host with Rig")
	}
	stop := context.AfterFunc(ctx, conn.Disconnect)
	return rigAPI{cmd.NewExecutor(conn)}, func() { stop(); conn.Disconnect() }, nil
}

// The Kairos image ships curl. It relays the typed Incus request to the
// existing root-only Unix socket, including the native conditional headers.
func (r rigAPI) request(ctx context.Context, method, path, etag string, input, output any) (string, error) {
	args := []string{"-n", "--", "curl", "--disable", "--silent", "--show-error", "--include", "--raw", "--max-time", "12",
		"--unix-socket", "/var/lib/incus/unix.socket", "--request", method}
	var response boundedResponse
	options := []cmd.ExecOption{cmd.Stdout(&response)}
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			return "", err
		}
		args = append(args, "--header", "Content-Type: application/json", "--data-binary", "@-")
		options = append(options, cmd.StdinString(string(raw)))
	}
	if etag != "" {
		args = append(args, "--header", "If-Match: "+etag)
	}
	args = append(args, "http://incus"+path)
	if err := r.client.ExecContext(ctx, sh.Command("sudo", args...), options...); err != nil {
		return "", errors.New("could not query the local Incus socket through Rig and sudo")
	}
	return readLocalResponse(&response.Buffer, method, output)
}

type boundedResponse struct{ bytes.Buffer }

func (w *boundedResponse) Write(data []byte) (int, error) {
	if w.Len()+len(data) > maxLocalResponse {
		return 0, errors.New("local Incus response exceeded limit")
	}
	return w.Buffer.Write(data)
}

func readLocalResponse(raw io.Reader, method string, output any) (string, error) {
	response, err := http.ReadResponse(bufio.NewReader(raw), &http.Request{Method: method})
	if err != nil {
		return "", errors.New("invalid response from the local Incus socket")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", api.StatusErrorf(response.StatusCode, "local Incus request rejected")
	}
	var result api.Response
	if json.NewDecoder(io.LimitReader(response.Body, maxLocalResponse)).Decode(&result) != nil || result.Type != api.SyncResponse {
		return "", errors.New("invalid local Incus response envelope")
	}
	if output != nil && json.Unmarshal(result.Metadata, output) != nil {
		return "", errors.New("invalid local Incus response metadata")
	}
	return response.Header.Get("ETag"), nil
}
