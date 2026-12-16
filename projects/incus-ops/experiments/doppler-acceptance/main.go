package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/initwrap"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const workload = "proof-oci"

// renovate: image-tag=1.37.0-glibc
const image = "library/busybox@sha256:66a6306db78bf2dbf3487f293aa8d6990d8e506fdffab9cc43fe422becf886e4"

const sourceRef = "refs/heads/main"
const fixtureKey = "INCUS_OPS_PROOF_VALUE"
const fixtureValue = "synthetic-incus-ops-live-proof"
const missingKey = "INCUS_OPS_PROOF_ABSENT"
const fixtureConfigPath = "/fixture-config.txt"
const fixtureConfig = "git-projected-config"
const fixtureSecretPath = policy.SecretDirectory + "/proof"

func main() {
	if len(os.Args) == 6 && os.Args[1] == "probe-rpc" {
		check(probeRPC(os.Args[2], os.Args[3], os.Args[4], os.Args[5]))
		return
	}
	if len(os.Args) == 3 {
		switch os.Args[1] {
		case "probe-provider":
			check(probeProvider(os.Args[2]))
			return
		case "probe-metrics":
			check(probeMetrics(os.Args[2]))
			return
		}
	}
	endpoint := flag.String("endpoint", "", "existing private HTTPS endpoint of the local test host")
	runtimeBinary := flag.String("runtime-binary", "", "Linux/amd64 management runtime executable")
	initBinary := flag.String("init-binary", "", "Linux/amd64 workload init executable")
	tokenFile := flag.String("token-file", "", "private, read-only service token file for a disposable Doppler config")
	localFile := flag.Bool("local-file", false, "inject a synthetic value from a declared localFile provider")
	recovery := flag.String("recovery", "", "disposable VM only: restart or opt-out; requires -local-file")
	flag.Parse()
	target, err := url.Parse(*endpoint)
	if flag.NArg() != 0 || (*recovery != "" && (!*localFile || (*recovery != "restart" && *recovery != "opt-out"))) || err != nil || target.Scheme != "https" || target.Hostname() == "" || target.User != nil || target.RawQuery != "" || target.Fragment != "" || (target.Path != "" && target.Path != "/") || *runtimeBinary == "" || *initBinary == "" || (*localFile && *tokenFile != "") {
		flag.Usage()
		os.Exit(2)
	}
	check(run(target.String(), *runtimeBinary, *initBinary, *tokenFile, *localFile, *recovery))
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func readFixtureToken(path string) ([]byte, error) {
	invalid := errors.New("fixture credential must be a private regular service-token file")
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Mode().Perm()&0o077 != 0 {
		return nil, invalid
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, invalid
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !os.SameFile(before, info) || info.Mode().Perm()&0o077 != 0 {
		return nil, invalid
	}
	data, err := io.ReadAll(io.LimitReader(file, 1025))
	defer clear(data)
	token := bytes.TrimSpace(data)
	if err != nil || len(data) > 1024 || !material.ValidDopplerServiceToken(string(token)) {
		return nil, invalid
	}
	return bytes.Clone(token), nil
}

func probeProvider(mode string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	token, err := readFixtureToken("/ops-provider/token")
	if err != nil {
		return err
	}
	defer clear(token)
	provider := material.NewDopplerReader()
	values, err := provider.Resolve(ctx, "", "", string(token), []string{fixtureKey})
	if mode == "deny" {
		if !errors.Is(err, material.ErrSourceDenied) || len(values) != 0 {
			return errors.New("expected authorization denial from provider")
		}
		return nil
	}
	if err != nil || len(values) != 1 || values[fixtureKey] != fixtureValue {
		return errors.New("selected fixture mapping was not returned")
	}
	values, err = provider.Resolve(ctx, "", "", string(token), []string{missingKey})
	if !errors.Is(err, material.ErrSourceMissing) || len(values) != 0 {
		return errors.New("expected configured fixture key to be absent")
	}
	return nil
}

func run(endpoint, runtimePath, initPath, tokenFile string, localFile bool, recovery string) (result error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	positive := tokenFile != ""
	credential := []byte("dp.st." + strings.ReplaceAll(uuid.NewString(), "-", "") + "deadbeef")
	if positive {
		token, err := readFixtureToken(tokenFile)
		if err != nil {
			return err
		}
		credential = token
	}
	defer clear(credential)
	admin, err := incus.ConnectIncusUnix("", nil)
	if err != nil {
		return err
	}
	defer admin.Disconnect()
	server, _, err := admin.GetServer()
	if err != nil {
		return err
	}
	if server.Environment.ServerVersion != "7.7" || server.Environment.ServerClustered {
		return errors.New("expected standalone Incus 7.7")
	}
	if recovery == "" && (server.Environment.OSVersion != "13" || !strings.Contains(server.Environment.OSName, "Debian")) {
		return errors.New("expected Debian 13 for the original acceptance fixture")
	}
	if recovery != "" && server.Environment.ServerName != "issue17-incus" {
		return errors.New("recovery fixture requires the dedicated disposable issue17-incus VM")
	}
	fmt.Printf("Native Incus %s, Linux %s (%s), dir storage.\n",
		server.Environment.ServerVersion, server.Environment.KernelVersion, server.Environment.KernelArchitecture)
	pin, err := os.ReadFile("/var/lib/incus/server.crt")
	if err != nil {
		return err
	}
	caBundle, err := os.ReadFile("/etc/ssl/certs/ca-certificates.crt")
	if err != nil {
		return err
	}

	id := strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	project := "ops-provider-" + id
	pool := project
	ctl, epoch := uuid.New(), uuid.New()
	defer func() { result = errors.Join(result, missingOK(admin.DeleteStoragePool(pool))) }()
	defer func() { result = errors.Join(result, missingOK(admin.DeleteProject(project))) }()
	if err := prepareFixtureBase(ctx, admin, endpoint, project, pool, pin, ctl); err != nil {
		return fmt.Errorf("single-identity Project and pool preparation: %w", err)
	}
	fmt.Println("Verified one native writer prepares both the Project and server-wide pool and can reapply them.")
	native := nativeFixture{InstanceServer: admin.UseProject(project), pool: pool}
	network := "dop" + id
	if err := admin.CreateNetwork(api.NetworksPost{Name: network, Type: "bridge", NetworkPut: api.NetworkPut{
		Config: map[string]string{"ipv4.address": "auto", "ipv4.nat": "true", "ipv6.address": "none"},
	}}); err != nil {
		return err
	}
	defer func() { result = errors.Join(result, admin.DeleteNetwork(network)) }()
	bridge, _, err := admin.GetNetwork(network)
	if err != nil {
		return err
	}
	subnet, err := netip.ParsePrefix(bridge.Config["ipv4.address"])
	if err != nil {
		return err
	}
	cert, key, fingerprint, err := clientIdentity(admin, project)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, admin.DeleteCertificate(fingerprint)) }()
	volumes := []string{"ops-bins", "ops-journal", "ops-reconcile-keys", "fixture-broker-keys", "ops-broker-control", "ops-broker-state", "ops-sockets", "ops-launch-contracts", "ops-launch-wrapper"}
	for _, name := range volumes {
		if err := native.createVolume(name); err != nil {
			return err
		}
		defer func() { result = errors.Join(result, native.deleteVolume(name)) }()
	}
	if err := native.writeVolume("ops-broker-control", "", nil, 0700, "directory"); err != nil {
		return fmt.Errorf("prepare broker control volume: %w", err)
	}
	defer func() { result = errors.Join(result, native.deleteVolume("app-data")) }()
	defer func() { result = errors.Join(result, native.deleteProjectedFiles(ctl.String())) }()
	defer func() {
		imgs, err := native.GetImages()
		result = errors.Join(result, err)
		for _, img := range imgs {
			result = errors.Join(result, wait(native.DeleteImage(img.Fingerprint)))
		}
	}()
	defer func() {
		for _, name := range []string{"ops-reconcile", "ops-broker", workload} {
			value, _, err := native.GetInstance(name)
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				continue
			}
			if err != nil {
				result = errors.Join(result, err)
				continue
			}
			if value.StatusCode != api.Stopped {
				result = errors.Join(result, wait(native.UpdateInstanceState(name, api.InstanceStatePut{Action: "stop", Force: true, Timeout: 5}, "")))
			}
			result = errors.Join(result, wait(native.DeleteInstance(name)))
		}
	}()
	source, err := startGitRecoveryFixture(subnet.Addr().String(), pool, localFile, recovery)
	if err != nil {
		return err
	}
	defer source.close()
	self, err := os.Executable()
	if err != nil {
		return err
	}
	for _, file := range []struct{ path, volume, destination string }{
		{runtimePath, "ops-bins", "/runtime"},
		{self, "ops-bins", "/probe"},
		{initPath, "ops-launch-wrapper", "/incus-ops"},
	} {
		f, err := os.Open(file.path)
		if err != nil {
			return err
		}
		err = native.CreateStorageVolumeFile(pool, "custom", file.volume, file.destination, incus.InstanceFileArgs{Content: f, Type: "file", Mode: 0755})
		_ = f.Close()
		if err != nil {
			return err
		}
	}
	for name, data := range map[string][]byte{"server.crt": pin, "client.crt": cert, "client.key": key, "git-ca.crt": source.ca, "git-token": []byte(source.token)} {
		if err := native.writeVolume("ops-reconcile-keys", name, data, 0600, "file"); err != nil {
			return err
		}
	}
	if err := native.writeVolume("fixture-broker-keys", "token", credential, 0600, "file"); err != nil {
		return err
	}
	if localFile {
		if err := native.writeVolume("fixture-broker-keys", "private", nil, 0700, "directory"); err != nil {
			return err
		}
		if err := native.writeVolume("fixture-broker-keys", "private/"+fixtureKey, []byte(fixtureValue), 0400, "file"); err != nil {
			return err
		}
	}
	if err := native.writeVolume("fixture-broker-keys", "ca.crt", caBundle, 0644, "file"); err != nil {
		return fmt.Errorf("install fixture TLS roots: %w", err)
	}
	if err := native.writeVolume("ops-broker-state", "private", nil, 0700, "directory"); err != nil {
		return err
	}
	role := managementRoles{native: native, project: project, network: network, endpoint: endpoint, gitURL: source.url, controller: ctl, epoch: epoch, localFile: localFile}

	if err := role.start("reconcile"); err != nil {
		return err
	}
	if recovery == "opt-out" {
		if err := await(ctx, 35*time.Second, func() bool {
			return instanceFileMatches(native, workload, "/tmp/fixture-ready", "ready")
		}); err != nil {
			return explain(native, "one-shot application start", err)
		}
		return proveRecovery(ctx, native, recovery)
	}
	if err := await(ctx, 40*time.Second, func() bool {
		value, _, err := native.GetInstance(workload)
		return err == nil && value.StatusCode == api.Stopped && value.Config["boot.autostart"] == "false" && value.ExpandedDevices["ops-socket"] == nil
	}); err != nil {
		return explain(native, "initial stopped staging", err)
	}
	fmt.Println("A real authenticated Git revision staged the native OCI instance with boot disabled and no binding mount.")
	if err := role.start("broker"); err != nil {
		return fmt.Errorf("real broker bootstrap: %w", err)
	}
	if err := await(ctx, 45*time.Second, func() bool {
		value, _, err := native.GetInstance(workload)
		return err == nil && value.StatusCode == api.Running && value.ExpandedDevices["ops-socket"]["readonly"] == "true" &&
			strings.HasPrefix(value.ExpandedDevices["ops-socket"]["source"], "ops-sockets/") &&
			strings.Contains(value.ExpandedConfig["oci.entrypoint"], "incus-ops init")
	}); err != nil {
		return explain(native, "acknowledged binding attachment", err)
	}
	contract, err := verifyBoundLaunch(native, project, epoch, localFile)
	if err != nil {
		return err
	}
	fmt.Println("Verified exact broker ACK, launch contract and isolated read-only socket for the staged binding.")

	if err := await(ctx, 10*time.Second, func() bool {
		return instanceFileMatches(native, workload, fixtureConfigPath, fixtureConfig)
	}); err != nil {
		return explain(native, "projected configuration file inside the native OCI container", err)
	}
	fmt.Println("Read the expected configuration bytes through the native single-file mount.")

	mode, outcome := "deny", "provider_unavailable"
	if positive || localFile {
		mode, outcome = "allow", "success"
	}
	if !localFile {
		if err := runGuest(native, "ops-broker", []string{"/ops-bins/probe", "probe-provider", mode}); err != nil {
			return explain(native, "direct provider result in the broker container", err)
		}
	}
	if err := await(ctx, 20*time.Second, func() bool {
		return runGuest(native, "ops-broker", []string{"/ops-bins/probe", "probe-metrics", outcome}) == nil
	}); err != nil {
		return explain(native, "wrapper requests observed by the release broker", err)
	}

	if positive || localFile {
		if err := await(ctx, 20*time.Second, func() bool { return instanceFileMatches(native, workload, "/tmp/fixture-ready", "ready") }); err != nil {
			return explain(native, "application injection", err)
		}
		if err := proveDrift(ctx, native, source.revision); err != nil {
			return err
		}
		fmt.Println("The live binding supplied the expected mapping. Init launched the app and drift correction preserved foreign config and retained data.")
	} else {
		_, err := instanceFile(native, workload, "/tmp/fixture-ready")
		if !api.StatusErrorCheck(err, http.StatusNotFound) {
			return errors.New("application marker present or unreadable despite provider denial")
		}
		fmt.Println("Real Doppler denied the invalid fixture token over TLS. The release broker recorded provider_unavailable for wrapper requests and the application did not execute.")
	}
	value, _, err := native.GetInstance(workload)
	if err != nil {
		return err
	}
	nativeConfig, err := json.Marshal(value.ExpandedConfig)
	if err != nil {
		return err
	}
	data := [][]byte{nativeConfig, contract}
	for _, name := range []string{"ops-reconcile", "ops-broker"} {
		log, err := instanceFile(native, name, "/tmp/proof-status.log")
		if err != nil {
			return err
		}
		data = append(data, log)
	}

	for _, file := range [][2]string{{"ops-journal", "journal.db"}, {"ops-broker-state", "private/high-water.json"}} {
		value, err := native.readVolume(file[0], file[1], 16<<20)
		if err != nil {
			return err
		}
		data = append(data, value)
	}
	for _, part := range data {
		if bytes.Contains(part, credential) || bytes.Contains(part, []byte(fixtureValue)) || bytes.Contains(part, []byte(source.token)) {
			return errors.New("test value or credential present in a checked non-credential artifact")
		}
	}
	if recovery != "" {
		if err := proveRecovery(ctx, native, recovery); err != nil {
			return err
		}
	}
	fmt.Printf("Checked native config, contract, role logs, journal and broker state for leakage. Git fixture revision %s.\n", source.revision)
	return nil
}

func missingOK(err error) error {
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func prepareFixtureBase(ctx context.Context, admin incus.InstanceServer, endpoint, project, pool string,
	pin []byte, owner uuid.UUID,
) (result error) {
	cert, key, fingerprint, err := clientIdentity(admin, "")
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, admin.DeleteCertificate(fingerprint)) }()
	client, err := incusapi.Connect(ctx, incusapi.Config{
		Endpoint: endpoint, Project: project, ServerCertPEM: string(pin),
		ClientCertPEM: string(cert), ClientKeyPEM: string(key),
	})
	if err != nil {
		return err
	}
	defer client.Close()
	// The reconciler binds its journal to the cluster ID and never creates it
	// when it initializes a journal.
	if _, err := client.EnsureClusterID(ctx, uuid.New()); err != nil {
		return err
	}
	writer, err := incusapi.NewWriter(client)
	if err != nil {
		return err
	}
	// The fixture provisions project and pool with its admin client, as
	// OpenTofu does in a deployment; incus-ops only verifies them.
	want := api.ProjectPut{Config: api.ConfigMap{
		"features.profiles": "true", "features.images": "true", "features.storage.volumes": "true",
	}}
	if err := admin.CreateProject(api.ProjectsPost{Name: project, ProjectPut: want}); err != nil {
		return err
	}
	if err := admin.CreateStoragePool(api.StoragePoolsPost{Name: pool, Driver: "dir"}); err != nil {
		return err
	}
	if !writer.ProjectExists(ctx, project) {
		return incusapi.ErrManagedProject
	}
	live, _, err := writer.GetPool(ctx, pool)
	if err != nil || !incusapi.PoolManaged(live, pool) {
		return incusapi.ErrManagedPool
	}
	return nil
}

func verifyBoundLaunch(native nativeFixture, project string, epoch uuid.UUID, localFile bool) ([]byte, error) {
	raw, err := native.readVolume("ops-broker-state", "private/high-water.json", 16<<20)
	if err != nil {
		return nil, err
	}
	var persisted struct {
		Policy []byte `json:"policy"`
	}
	if err := json.Unmarshal(raw, &persisted); err != nil {
		return nil, errors.New("broker state did not contain persisted policy")
	}
	snapshot, err := policy.DecodeBundle(persisted.Policy)
	if err != nil || len(snapshot.Bundle.Bindings) != 1 || snapshot.Revision.Epoch != epoch {
		return nil, errors.New("expected exactly one current launch binding")
	}
	binding := snapshot.Bundle.Bindings[0]
	expectedKey := fixtureKey
	if localFile {
		expected := policy.Projection{Key: fixtureKey, Source: policy.ProviderSource{
			LocalFile: &policy.LocalSource{Volume: "fixture-broker-keys", Directory: "private"},
		}}
		expectedKey = expected.Selector()
		if _, ok := binding.Outputs[expectedKey]; !ok || len(binding.Outputs) != 1 {
			return nil, errors.New("expected only the selected localFile projection")
		}
	}
	if binding.Project != project || binding.Instance != workload || binding.Provider != policy.Doppler ||
		len(binding.Env) != 1 || binding.Env["APP_KEY"] != expectedKey ||
		len(binding.Files) != 1 || binding.Files[fixtureSecretPath] != expectedKey {
		return nil, errors.New("published policy does not match the fixture mapping")
	}
	if err := runGuest(native, "ops-reconcile", []string{
		"/ops-bins/probe", "probe-rpc", epoch.String(), fmt.Sprint(snapshot.Revision.Generation), snapshot.Revision.Hash, binding.ID,
	}); err != nil {
		return nil, errors.New("real broker did not acknowledge the exact published binding over RPC")
	}
	instance, _, err := native.GetInstance(workload)
	if err != nil {
		return nil, err
	}
	devices := instance.ExpandedDevices
	socket := devices["ops-socket"]
	secrets := devices["ops-secret-files"]
	if len(devices) != 7 || devices["root"]["path"] != "/" || devices["data"]["source"] != "app-data" ||
		devices["ops-init"]["source"] != "ops-launch-wrapper" || devices["ops-init"]["readonly"] != "true" ||
		devices["ops-launch"]["readonly"] != "true" || socket["type"] != "disk" ||
		socket["source"] != "ops-sockets/"+binding.ID || socket["pool"] != native.pool || socket["readonly"] != "true" ||
		secrets["type"] != "disk" || secrets["source"] != "tmpfs:" ||
		secrets["path"] != policy.SecretDirectory || secrets["initial.mode"] != "0700" {
		return nil, errors.New("workload mounts do not isolate the acknowledged launch binding")
	}
	mounted := false
	for name, dev := range devices {
		if strings.HasPrefix(name, "ops-file-") && dev["type"] == "disk" && dev["pool"] == native.pool &&
			dev["path"] == fixtureConfigPath && dev["readonly"] == "true" &&
			strings.HasPrefix(dev["source"], "ops-file-") && strings.HasSuffix(dev["source"], "/content") {
			mounted = true
		}
	}
	if !mounted {
		return nil, errors.New("expected an isolated read-only configuration file mount")
	}
	contractBytes, err := native.launchContract(instance)
	if err != nil {
		return nil, err
	}
	contract, err := initwrap.DecodeContract(contractBytes)
	if err != nil || contract.BindingID != binding.ID || contract.MinGeneration != snapshot.Revision.Generation ||
		contract.Socket != socket["path"]+"/"+policy.SocketFile || len(contract.ExpectedEnv) != 1 ||
		contract.ExpectedEnv[0] != "APP_KEY" || len(contract.ExpectedFiles) != 1 ||
		contract.ExpectedFiles[0] != fixtureSecretPath {
		return nil, errors.New("launch contract does not match the acknowledged policy and socket")
	}
	return contractBytes, nil
}

func proveDrift(ctx context.Context, native nativeFixture, revision string) error {
	if err := await(ctx, 20*time.Second, func() bool {
		raw, err := instanceFile(native, "ops-reconcile", "/tmp/proof-status.log")
		if err != nil {
			return false
		}
		var ready bool
		for line := range bytes.SplitSeq(raw, []byte("\n")) {
			var status struct {
				Kind, ID, Revision string
				Ready              bool
			}
			if json.Unmarshal(line, &status) == nil && status.Kind == "action" && strings.HasSuffix(status.ID, "/"+workload) {
				ready = status.Revision == revision && status.Ready
			}
		}
		return ready
	}); err != nil {
		return explain(native, "wait for settled launch before testing drift", err)
	}
	if err := native.writeVolume("app-data", "sentinel", []byte("retained-test-data"), 0644, "file"); err != nil {
		return err
	}
	current, tag, err := native.GetInstance(workload)
	if err != nil {
		return err
	}
	state, _, err := native.GetInstanceState(workload)
	if err != nil || state.Pid < 1 {
		return errors.New("expected a running workload before testing drift")
	}
	put := current.Writable()
	put.Config["limits.cpu"] = "2"
	put.Config["user.foreign"] = "external-test-value"
	if err := wait(native.UpdateInstance(workload, put, tag)); err != nil {
		return err
	}
	if err := await(ctx, 20*time.Second, func() bool {
		value, _, err := native.GetInstance(workload)
		return err == nil && value.Config["limits.cpu"] == "1" && value.Config["user.foreign"] == "external-test-value" &&
			instanceFileMatches(native, workload, "/keep/sentinel", "retained-test-data")
	}); err != nil {
		return explain(native, "reconcile managed drift with retained data", err)
	}
	after, _, err := native.GetInstanceState(workload)
	if err != nil || after.Pid != state.Pid {
		return errors.New("workload process changed during drift correction")
	}
	return nil
}

func runGuest(native incus.InstanceServer, name string, command []string) error {
	op, err := native.ExecInstance(name, api.InstanceExecPost{Command: command, Cwd: "/", Environment: map[string]string{"SSL_CERT_FILE": "/ops-provider/ca.crt"}}, nil)
	if err := wait(op, err); err != nil {
		return err
	}
	if status, ok := op.Get().Metadata["return"].(float64); !ok || status != 0 {
		code, _ := op.Get().Metadata["return"]
		return fmt.Errorf("guest check exited with status %v", code)
	}
	return nil
}

func probeMetrics(outcome string) error {
	client := http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Get("http://127.0.0.1:19090/metrics")
	if err != nil {
		return errors.New("fixture broker metrics unavailable")
	}
	data, err := readFixtureFile(response.Body, 65536)
	if err != nil || response.StatusCode != http.StatusOK {
		return errors.New("fixture broker metrics unreadable")
	}
	prefix := `incus_ops_broker_requests_total{outcome="` + outcome + `"} `
	for line := range strings.SplitSeq(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, prefix); ok && value != "0" {
			return nil
		}
	}
	return errors.New("fixture broker outcome has not been observed")
}

func explain(native incus.InstanceServer, stage string, cause error) error {
	raw, _ := instanceFile(native, "ops-reconcile", "/tmp/proof-status.log")
	var reason string
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var status struct{ Reason string }
		if json.Unmarshal(line, &status) == nil && status.Reason != "" {
			reason = status.Reason
		}
	}
	return fmt.Errorf("%s (last reconciler reason %s): %w", stage, reason, cause)
}

func probeRPC(epoch, generation, hash, binding string) error {
	id, err := uuid.Parse(epoch)
	number, numberErr := strconv.ParseUint(generation, 10, 64)
	revision := policy.Revision{Epoch: id, Generation: number, Hash: hash}
	if err != nil || numberErr != nil || !revision.Valid() || !policy.ValidBindingID(binding) {
		return errors.New("invalid RPC probe inputs")
	}
	client, err := brokercontrol.NewClient("/ops-broker-control/" + brokercontrol.SocketName)
	if err != nil {
		return err
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status, err := client.GetStatus(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	ack, err := brokercontrol.Ack(status, revision, now, 20*time.Second)
	if err != nil || len(ack.Ready) != 1 || ack.Confirm(revision, binding, now, 20*time.Second) != nil {
		return errors.New("RPC status did not acknowledge the fixture binding")
	}
	encoded, err := json.Marshal(status)
	if err != nil || bytes.Contains(encoded, []byte(fixtureValue)) {
		return errors.New("RPC status did not preserve the no-secret contract")
	}
	return nil
}
