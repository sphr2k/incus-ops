// Package clusterfake serves a small in-memory Incus cluster for tests: one
// HTTPS server per member, all with the same pinned certificate, which also
// authenticates the client. It covers what member-scoped launch staging
// uses: member records, custom volumes with their file API and SFTP,
// instances with their files, and images. Every request records the server
// that received it, so tests can prove that a member's writes went to that
// member's own address.
package clusterfake

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/pkg/sftp"
)

// EnrollmentKey is the operator-provisioned enrollment marker that member
// records carry, as incusapi expects it.
const EnrollmentKey = "user.incus-ops.enrollment"

// MemberSpec declares one member. The first member is the pinned endpoint.
type MemberSpec struct {
	Name, Architecture string
}

// File is a file or directory in a volume or an instance.
type File struct {
	Directory bool
	Symlink   bool
	UID, GID  int64
	Mode      int
	Data      []byte
}

// Request is one request a member server received.
type Request struct {
	Server, Method, Path, Target, File string
}

// Instance is an instance on a member with its readable files.
type Instance struct {
	api.Instance
	Files map[string]File
}

// Cluster is the fake. Its methods are safe for concurrent use.
type Cluster struct {
	Project         string
	Endpoint        string
	CertPEM, KeyPEM string
	mu              sync.Mutex
	members         []*member
	requests        []Request
	operations      map[string]api.Operation
	// onStart runs after an instance starts, outside the lock, as the
	// guest's own first actions would.
	onStart func(member, name string)
}

type member struct {
	spec       MemberSpec
	url        string
	enrollment uuid.UUID
	volumes    map[string]*volume
	instances  map[string]*Instance
	images     map[string]api.Image
	// imports are the images a pull of a registry alias yields here.
	imports map[string]Release
	// offline members refuse every request.
	offline bool
}

// Release is what importing one OCI registry alias yields on a member: the
// image, its OCI process, and the files an instance created from it has.
type Release struct {
	Image   api.Image
	Process Process
	Files   map[string]File
}

// Process is the OCI process of an image.
type Process struct {
	Args     []string
	UID, GID uint32
}

type volume struct {
	created time.Time
	config  map[string]string
	usedBy  []string
	files   map[string]*File
}

// New starts one server per member and stops them when the test ends.
func New(t testing.TB, project string, specs ...MemberSpec) *Cluster {
	t.Helper()
	if len(specs) == 0 {
		t.Fatal("clusterfake needs at least one member")
	}
	c := &Cluster{Project: project, operations: make(map[string]api.Operation)}
	var certificates []tls.Certificate
	for _, spec := range specs {
		m := &member{spec: spec, enrollment: uuid.New(), volumes: make(map[string]*volume),
			instances: make(map[string]*Instance), images: make(map[string]api.Image), imports: make(map[string]Release)}
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { c.serve(m, w, r) }))
		server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, Certificates: certificates}
		server.StartTLS()
		t.Cleanup(server.Close)
		certificates = server.TLS.Certificates
		m.url = server.URL
		c.members = append(c.members, m)
	}
	cert := certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	c.Endpoint = c.members[0].url
	c.CertPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))
	c.KeyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))
	return c
}

// Names returns the member names in declaration order.
func (c *Cluster) Names() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	names := make([]string, 0, len(c.members))
	for _, m := range c.members {
		names = append(names, m.spec.Name)
	}
	return names
}

// Enrollment returns the enrollment ID in a member's record.
func (c *Cluster) Enrollment(name string) uuid.UUID {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.member(name).enrollment
}

// URL returns a member's own address.
func (c *Cluster) URL(name string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.member(name).url
}

// Requests returns the requests since the last call.
func (c *Cluster) Requests() []Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	requests := c.requests
	c.requests = nil
	return requests
}

// AddVolume creates a custom volume with an empty root directory.
func (c *Cluster) AddVolume(memberName, pool, name string, config map[string]string, root File, usedBy ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	root.Directory = true
	c.member(memberName).volumes[pool+"/"+name] = &volume{config: clone(config), usedBy: usedBy, files: map[string]*File{"/": &root}}
}

// Volume returns a volume's configuration.
func (c *Cluster) Volume(memberName, pool, name string) (map[string]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := c.member(memberName).volumes[pool+"/"+name]
	if v == nil {
		return nil, false
	}
	return clone(v.config), true
}

// VolumeFile returns a copy of a file or directory in a volume.
func (c *Cluster) VolumeFile(memberName, pool, name, file string) (File, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := c.member(memberName).volumes[pool+"/"+name]
	if v == nil || v.files[file] == nil {
		return File{}, false
	}
	copied := *v.files[file]
	copied.Data = slices.Clone(copied.Data)
	return copied, true
}

// SetVolumeFile replaces a file or directory in a volume.
func (c *Cluster) SetVolumeFile(memberName, pool, name, file string, value File) {
	c.mu.Lock()
	defer c.mu.Unlock()
	value.Data = slices.Clone(value.Data)
	c.member(memberName).volumes[pool+"/"+name].files[file] = &value
}

// RemoveVolumeFile deletes a file from a volume, as a lost or replaced
// volume would.
func (c *Cluster) RemoveVolumeFile(memberName, pool, name, file string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.member(memberName).volumes[pool+"/"+name].files, file)
}

// AddInstance places an instance on a member; its Location is set.
func (c *Cluster) AddInstance(memberName string, instance Instance) {
	c.mu.Lock()
	defer c.mu.Unlock()
	instance.Location = memberName
	c.member(memberName).instances[instance.Name] = &instance
}

// AddImage stores an image on a member.
func (c *Cluster) AddImage(memberName string, image api.Image) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.member(memberName).images[image.Fingerprint] = image
}

// AddRelease makes a pull of alias on a member yield release, as a registry
// index yields the member's architecture.
func (c *Cluster) AddRelease(memberName, alias string, release Release) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.member(memberName).imports[alias] = release
}

// Instance returns a copy of an instance on a member.
func (c *Cluster) Instance(memberName, name string) (Instance, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	instance := c.member(memberName).instances[name]
	if instance == nil {
		return Instance{}, false
	}
	copied := *instance
	copied.Config, copied.ExpandedConfig = clone(instance.Config), clone(instance.ExpandedConfig)
	return copied, true
}

// SetInstanceConfig sets one configuration key of an instance, as Incus
// would after an operation outside the reconciler.
func (c *Cluster) SetInstanceConfig(memberName, name, key, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	instance := c.member(memberName).instances[name]
	instance.Config[key], instance.ExpandedConfig[key] = value, value
}

// SetInstanceState sets an instance's power state, as a crash or a host
// restart would.
func (c *Cluster) SetInstanceState(memberName, name string, status api.StatusCode) {
	c.mu.Lock()
	defer c.mu.Unlock()
	instance := c.member(memberName).instances[name]
	instance.StatusCode, instance.Status = status, status.String()
}

// OnStart registers fn to run after every instance start, as a guest that
// writes files at its start would.
func (c *Cluster) OnStart(fn func(member, name string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onStart = fn
}

// DeleteInstance removes an instance outside the reconciler, as an operator
// would; its volumes stay.
func (c *Cluster) DeleteInstance(memberName, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.member(memberName).instances, name)
}

// VolumeFiles returns a copy of every file in a volume by path.
func (c *Cluster) VolumeFiles(memberName, pool, name string) map[string]File {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := c.member(memberName).volumes[pool+"/"+name]
	out := map[string]File{}
	if v == nil {
		return out
	}
	for name, file := range v.files {
		copied := *file
		copied.Data = slices.Clone(file.Data)
		out[name] = copied
	}
	return out
}

// VolumeNames lists the volumes of a member as pool/name.
func (c *Cluster) VolumeNames(memberName string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var names []string
	for name := range c.member(memberName).volumes {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// SetOffline makes a member refuse every request, and its record report it
// offline.
func (c *Cluster) SetOffline(memberName string, offline bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.member(memberName).offline = offline
}

func (c *Cluster) member(name string) *member {
	for _, m := range c.members {
		if m.spec.Name == name {
			return m
		}
	}
	panic("clusterfake: unknown member " + name)
}

func clone(config map[string]string) map[string]string {
	out := make(map[string]string, len(config))
	for key, value := range config {
		out[key] = value
	}
	return out
}

func (c *Cluster) serve(server *member, w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	c.mu.Lock()
	c.requests = append(c.requests, Request{Server: server.spec.Name, Method: r.Method, Path: r.URL.Path, Target: query.Get("target"), File: query.Get("path")})
	// Incus forwards a targeted request to the target member.
	at := server
	if target := query.Get("target"); target != "" {
		at = nil
		for _, m := range c.members {
			if m.spec.Name == target {
				at = m
			}
		}
	}
	offline := server.offline || (at != nil && at.offline)
	c.mu.Unlock()
	if at == nil {
		replyError(w, http.StatusNotFound)
		return
	}
	if offline && !strings.HasPrefix(r.URL.Path, "/1.0/cluster/") {
		replyError(w, http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path == "/1.0" {
		c.serveServer(server, w)
		return
	}
	pool := strings.HasPrefix(r.URL.Path, "/1.0/storage-pools/") && strings.Count(r.URL.Path, "/") == 3
	if r.URL.Path != "/1.0/projects/"+c.Project && !strings.HasPrefix(r.URL.Path, "/1.0/cluster/") && !pool && query.Get("project") != c.Project {
		replyError(w, http.StatusBadRequest)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/1.0/"), "/")
	switch {
	case r.URL.Path == "/1.0/projects/"+c.Project:
		reply(w, api.Project{Name: c.Project, ProjectPut: api.ProjectPut{Config: map[string]string{"features.storage.volumes": "true", "features.images": "true"}}})
	case len(parts) == 3 && parts[0] == "cluster" && parts[1] == "members":
		c.serveMember(w, parts[2])
	case len(parts) == 2 && parts[0] == "storage-pools" && r.Method == http.MethodGet:
		// Every pool is a local dir pool on every member.
		reply(w, api.StoragePool{Name: parts[1], Driver: "dir", Status: "Created", Locations: c.Names()})
	case len(parts) == 1 && parts[0] == "instances" && r.Method == http.MethodPost:
		c.createInstance(at, w, r)
	case len(parts) == 1 && parts[0] == "instances":
		c.serveInstances(w)
	case len(parts) >= 2 && parts[0] == "instances":
		c.serveInstance(w, r, parts[1], parts[2:])
	case len(parts) == 1 && parts[0] == "images" && r.Method == http.MethodPost:
		c.importImage(at, w, r)
	case len(parts) == 2 && parts[0] == "images":
		c.serveImage(at, w, parts[1])
	case len(parts) == 3 && parts[0] == "images" && parts[2] == "export":
		c.exportImage(at, w, parts[1])
	case r.URL.Path == "/1.0/certificates/"+strings.Repeat("a", 64):
		reply(w, map[string]any{"type": "client", "fingerprint": strings.Repeat("a", 64), "restricted": false})
	case r.URL.Path == "/1.0/operations":
		reply(w, map[string][]api.Operation{})
	case len(parts) == 2 && parts[0] == "operations":
		c.mu.Lock()
		op, ok := c.operations[parts[1]]
		c.mu.Unlock()
		if !ok {
			replyError(w, http.StatusNotFound)
			return
		}
		reply(w, op)
	case len(parts) >= 4 && parts[0] == "storage-pools" && parts[2] == "volumes" && parts[3] == "custom":
		c.serveVolumes(at, w, r, parts[1], parts[4:])
	default:
		replyError(w, http.StatusNotFound)
	}
}

func (c *Cluster) serveServer(server *member, w http.ResponseWriter) {
	extensions := []string{"storage", "projects", "clustering", "instances", "file_storage_volume", "custom_volume_sftp", "disk_volume_subpath"}
	w.Header().Set("ETag", "\"cluster-config\"")
	reply(w, map[string]any{"auth": "trusted", "auth_user_method": "tls", "auth_user_name": strings.Repeat("a", 64), "config": map[string]string{}, "public": false, "api_extensions": extensions,
		"environment": map[string]any{"server_clustered": true, "server_name": server.spec.Name, "architectures": []string{server.spec.Architecture}}})
}

func (c *Cluster) serveMember(w http.ResponseWriter, name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.members {
		if m.spec.Name == name {
			status := "Online"
			if m.offline {
				status = "Offline"
			}
			reply(w, api.ClusterMember{ServerName: name, URL: m.url, Status: status, Architecture: m.spec.Architecture,
				ClusterMemberPut: api.ClusterMemberPut{Config: map[string]string{EnrollmentKey: m.enrollment.String()}}})
			return
		}
	}
	replyError(w, http.StatusNotFound)
}

func (c *Cluster) serveInstances(w http.ResponseWriter) {
	c.mu.Lock()
	defer c.mu.Unlock()
	instances := []api.Instance{}
	for _, m := range c.members {
		for _, instance := range m.instances {
			instances = append(instances, instance.Instance)
		}
	}
	reply(w, instances)
}

// serveInstance answers wherever the instance lives, as Incus forwards
// instance requests to the instance's member.
func (c *Cluster) serveInstance(w http.ResponseWriter, r *http.Request, name string, rest []string) {
	c.mu.Lock()
	var instance *Instance
	for _, m := range c.members {
		if found := m.instances[name]; found != nil {
			instance = found
		}
	}
	var copied Instance
	if instance != nil {
		copied = *instance
	}
	c.mu.Unlock()
	switch {
	case instance == nil:
		replyError(w, http.StatusNotFound)
	case len(rest) == 0 && r.Method == http.MethodGet:
		w.Header().Set("ETag", instanceETag(copied.Instance))
		reply(w, copied.Instance)
	case len(rest) == 0 && r.Method == http.MethodDelete:
		c.mu.Lock()
		for _, m := range c.members {
			if m.instances[name] == instance {
				delete(m.instances, name)
			}
		}
		c.mu.Unlock()
		c.accept(w, nil)
	case len(rest) == 0 && r.Method == http.MethodPut:
		var put api.InstancePut
		if err := json.NewDecoder(r.Body).Decode(&put); err != nil {
			replyError(w, http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		if match := r.Header.Get("If-Match"); match != "" && match != instanceETag(instance.Instance) {
			c.mu.Unlock()
			replyError(w, http.StatusPreconditionFailed)
			return
		}
		instance.Config, instance.Devices, instance.Profiles = clone(put.Config), cloneDevices(put.Devices), slices.Clone(put.Profiles)
		instance.ExpandedConfig, instance.ExpandedDevices = clone(put.Config), cloneDevices(put.Devices)
		c.mu.Unlock()
		c.accept(w, nil)
	case len(rest) == 1 && rest[0] == "state" && r.Method == http.MethodPut:
		var state api.InstanceStatePut
		if err := json.NewDecoder(r.Body).Decode(&state); err != nil {
			replyError(w, http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		switch state.Action {
		case "start":
			instance.StatusCode, instance.Status = api.Running, "Running"
			// Incus records the start marker in the instance's onStart hook.
			instance.Config["volatile.last_state.power"] = "RUNNING"
		case "stop":
			instance.StatusCode, instance.Status = api.Stopped, "Stopped"
			instance.Config["volatile.last_state.power"] = "STOPPED"
		}
		instance.ExpandedConfig["volatile.last_state.power"] = instance.Config["volatile.last_state.power"]
		onStart, location := c.onStart, instance.Location
		c.mu.Unlock()
		if state.Action == "start" && onStart != nil {
			onStart(location, name)
		}
		c.accept(w, nil)
	case len(rest) == 1 && rest[0] == "files" && r.Method == http.MethodGet:
		file, ok := copied.Files[r.URL.Query().Get("path")]
		if !ok {
			replyError(w, http.StatusNotFound)
			return
		}
		writeFile(w, &file)
	case len(rest) == 1 && rest[0] == "files" && r.Method == http.MethodPost:
		uid, gid, mode, kind, _ := api.ParseFileHeaders(r.Header)
		data, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		if instance.Files == nil {
			instance.Files = make(map[string]File)
		}
		instance.Files[r.URL.Query().Get("path")] = File{Directory: kind == "directory", UID: max(uid, 0), GID: max(gid, 0), Mode: mode, Data: data}
		c.mu.Unlock()
		reply(w, nil)
	default:
		replyError(w, http.StatusNotFound)
	}
}

func instanceETag(instance api.Instance) string {
	data, _ := json.Marshal(instance)
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

func cloneDevices(devices map[string]map[string]string) map[string]map[string]string {
	out := make(map[string]map[string]string, len(devices))
	for name, device := range devices {
		out[name] = clone(device)
	}
	return out
}

// accept answers with a finished asynchronous operation.
func (c *Cluster) accept(w http.ResponseWriter, metadata map[string]any) {
	id := uuid.NewString()
	op := api.Operation{ID: id, Class: "task", StatusCode: api.Success, Status: "Success", Metadata: metadata}
	c.mu.Lock()
	c.operations[id] = op
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	running := op
	running.StatusCode, running.Status = api.Running, "Running"
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "async", "status_code": 100, "operation": "/1.0/operations/" + id, "metadata": running})
}

// createInstance creates a stopped instance on at from a local image or an
// imported OCI alias.
func (c *Cluster) createInstance(at *member, w http.ResponseWriter, r *http.Request) {
	var post api.InstancesPost
	if err := json.NewDecoder(r.Body).Decode(&post); err != nil || post.Name == "" {
		replyError(w, http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	for _, m := range c.members {
		if m.instances[post.Name] != nil {
			c.mu.Unlock()
			replyError(w, http.StatusConflict)
			return
		}
	}
	config := clone(post.Config)
	config["volatile.uuid"] = uuid.NewString()
	files := map[string]File{}
	if fingerprint := post.Source.Fingerprint; fingerprint != "" {
		image, ok := at.images[fingerprint]
		if !ok {
			c.mu.Unlock()
			replyError(w, http.StatusNotFound)
			return
		}
		config["volatile.base_image"] = fingerprint
		if image.Properties["type"] == "oci" {
			config["image.type"] = "oci"
		}
		for _, release := range at.imports {
			if release.Image.Fingerprint == fingerprint {
				for name, file := range release.Files {
					file.Data = slices.Clone(file.Data)
					files[name] = file
				}
			}
		}
	} else if post.Source.Protocol == "oci" {
		// A pull while creating: a registered alias records its image and
		// the OCI defaults Incus writes into the instance.
		config["image.type"] = "oci"
		if release, ok := at.imports[post.Source.Alias]; ok {
			at.images[release.Image.Fingerprint] = release.Image
			config["volatile.base_image"] = release.Image.Fingerprint
			for key, value := range map[string]string{"oci.entrypoint": shellquote.Join(release.Process.Args...),
				"oci.uid": strconv.FormatUint(uint64(release.Process.UID), 10), "oci.gid": strconv.FormatUint(uint64(release.Process.GID), 10)} {
				if _, set := config[key]; !set {
					config[key] = value
				}
			}
		}
	}
	instance := &Instance{Instance: api.Instance{Name: post.Name, Project: c.Project, Type: string(post.Type), Location: at.spec.Name,
		StatusCode: api.Stopped, Status: "Stopped",
		InstancePut: api.InstancePut{Architecture: at.spec.Architecture, Config: config, Devices: cloneDevices(post.Devices),
			Profiles: slices.Clone(post.Profiles)},
		ExpandedConfig: clone(config), ExpandedDevices: cloneDevices(post.Devices)}, Files: files}
	at.instances[post.Name] = instance
	c.mu.Unlock()
	c.accept(w, nil)
}

// importImage pulls a registered OCI alias on at.
func (c *Cluster) importImage(at *member, w http.ResponseWriter, r *http.Request) {
	var post api.ImagesPost
	if err := json.NewDecoder(r.Body).Decode(&post); err != nil || post.Source == nil {
		replyError(w, http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	release, ok := at.imports[post.Source.Alias]
	if ok {
		at.images[release.Image.Fingerprint] = release.Image
	}
	c.mu.Unlock()
	if !ok {
		replyError(w, http.StatusNotFound)
		return
	}
	c.accept(w, map[string]any{"fingerprint": release.Image.Fingerprint})
}

// exportImage serves an OCI image's metadata part, which holds its process.
func (c *Cluster) exportImage(at *member, w http.ResponseWriter, fingerprint string) {
	c.mu.Lock()
	var process *Process
	for _, release := range at.imports {
		if release.Image.Fingerprint == fingerprint {
			process = &release.Process
		}
	}
	_, imported := at.images[fingerprint]
	c.mu.Unlock()
	if process == nil || !imported {
		replyError(w, http.StatusNotFound)
		return
	}
	config, _ := json.Marshal(map[string]any{"process": map[string]any{"args": process.Args, "cwd": "/",
		"user": map[string]any{"uid": process.UID, "gid": process.GID}}})
	var archive bytes.Buffer
	zipped := gzip.NewWriter(&archive)
	tarball := tar.NewWriter(zipped)
	_ = tarball.WriteHeader(&tar.Header{Name: "config.json", Mode: 0644, Size: int64(len(config)), Typeflag: tar.TypeReg})
	_, _ = tarball.Write(config)
	_ = tarball.Close()
	_ = zipped.Close()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, _ := form.CreateFormFile("metadata", "metadata.tar.gz")
	_, _ = part.Write(archive.Bytes())
	_ = form.Close()
	w.Header().Set("X-Incus-Type", "oci")
	w.Header().Set("Content-Type", form.FormDataContentType())
	_, _ = w.Write(body.Bytes())
}

func (c *Cluster) serveImage(at *member, w http.ResponseWriter, fingerprint string) {
	c.mu.Lock()
	image, ok := at.images[fingerprint]
	c.mu.Unlock()
	if !ok {
		replyError(w, http.StatusNotFound)
		return
	}
	reply(w, image)
}

func (c *Cluster) serveVolumes(at *member, w http.ResponseWriter, r *http.Request, pool string, rest []string) {
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		c.mu.Lock()
		volumes := []api.StorageVolume{}
		for _, m := range c.members {
			if r.URL.Query().Get("target") != "" && m != at {
				continue
			}
			for key, v := range m.volumes {
				if name, found := strings.CutPrefix(key, pool+"/"); found {
					volumes = append(volumes, c.volumeRecord(m, name, v))
				}
			}
		}
		c.mu.Unlock()
		reply(w, volumes)
	case len(rest) == 0 && r.Method == http.MethodPost:
		var post api.StorageVolumesPost
		if err := json.NewDecoder(r.Body).Decode(&post); err != nil || post.Type != "custom" {
			replyError(w, http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if at.volumes[pool+"/"+post.Name] != nil {
			replyError(w, http.StatusConflict)
			return
		}
		at.volumes[pool+"/"+post.Name] = &volume{created: time.Now().UTC(), config: clone(post.Config), files: map[string]*File{"/": {Directory: true, Mode: 0711}}}
		reply(w, nil)
	case len(rest) >= 1:
		c.mu.Lock()
		v := at.volumes[pool+"/"+rest[0]]
		var record api.StorageVolume
		if v != nil {
			record = c.volumeRecord(at, rest[0], v)
		}
		c.mu.Unlock()
		switch {
		case v == nil:
			replyError(w, http.StatusNotFound)
		case len(rest) == 1 && r.Method == http.MethodGet:
			w.Header().Set("ETag", `"volume"`)
			reply(w, record)
		case len(rest) == 2 && rest[1] == "files":
			c.serveVolumeFile(v, w, r)
		case len(rest) == 2 && rest[1] == "sftp" && r.Header.Get("Upgrade") == "sftp":
			c.serveSFTP(v, w)
		default:
			replyError(w, http.StatusNotFound)
		}
	default:
		replyError(w, http.StatusNotFound)
	}
}

func (c *Cluster) volumeRecord(m *member, name string, v *volume) api.StorageVolume {
	return api.StorageVolume{Name: name, CreatedAt: v.created, Type: "custom", ContentType: "filesystem", Project: c.Project, Location: m.spec.Name,
		UsedBy: slices.Clone(v.usedBy), StorageVolumePut: api.StorageVolumePut{Config: clone(v.config)}}
}

func (c *Cluster) serveVolumeFile(v *volume, w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("path")
	if !path.IsAbs(name) || path.Clean(name) != name {
		replyError(w, http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		file := v.files[name]
		if file == nil {
			replyError(w, http.StatusNotFound)
			return
		}
		writeFile(w, file)
	case http.MethodPost:
		uid, gid, mode, kind, _ := api.ParseFileHeaders(r.Header)
		parent := v.files[path.Dir(name)]
		if parent == nil || !parent.Directory {
			replyError(w, http.StatusNotFound)
			return
		}
		data, _ := io.ReadAll(r.Body)
		if existing := v.files[name]; existing != nil && existing.Directory != (kind == "directory") {
			replyError(w, http.StatusConflict)
			return
		}
		v.files[name] = &File{Directory: kind == "directory", UID: max(uid, 0), GID: max(gid, 0), Mode: mode, Data: data}
		reply(w, nil)
	default:
		replyError(w, http.StatusMethodNotAllowed)
	}
}

func writeFile(w http.ResponseWriter, file *File) {
	kind := "file"
	switch {
	case file.Directory:
		kind = "directory"
	case file.Symlink:
		kind = "symlink"
	}
	w.Header().Set("X-Incus-uid", strconv.FormatInt(file.UID, 10))
	w.Header().Set("X-Incus-gid", strconv.FormatInt(file.GID, 10))
	w.Header().Set("X-Incus-mode", fmt.Sprintf("%04o", file.Mode))
	w.Header().Set("X-Incus-type", kind)
	if file.Directory {
		reply(w, []string{})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(file.Data)
}

type upgraded struct {
	io.Reader
	io.WriteCloser
}

func (c *Cluster) serveSFTP(v *volume, w http.ResponseWriter) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		replyError(w, http.StatusInternalServerError)
		return
	}
	conn, buffered, err := hijacker.Hijack()
	if err != nil {
		return
	}
	if _, err := conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: sftp\r\nConnection: Upgrade\r\n\r\n")); err != nil {
		_ = conn.Close()
		return
	}
	handler := &volumeFS{c: c, v: v}
	server := sftp.NewRequestServer(upgraded{Reader: buffered.Reader, WriteCloser: conn},
		sftp.Handlers{FileGet: handler, FilePut: handler, FileCmd: handler, FileList: handler})
	go func() {
		_ = server.Serve()
		_ = server.Close()
	}()
}

// volumeFS serves one volume's files over SFTP with ownership and modes.
type volumeFS struct {
	c *Cluster
	v *volume
}

func (f *volumeFS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	file := f.v.files[r.Filepath]
	if file == nil || file.Directory {
		return nil, os.ErrNotExist
	}
	return bytes.NewReader(slices.Clone(file.Data)), nil
}

func (f *volumeFS) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	if parent := f.v.files[path.Dir(r.Filepath)]; parent == nil || !parent.Directory {
		return nil, os.ErrNotExist
	}
	existing := f.v.files[r.Filepath]
	flags := r.Pflags()
	switch {
	case existing != nil && (existing.Directory || flags.Excl):
		return nil, os.ErrExist
	case existing == nil && !flags.Creat:
		return nil, os.ErrNotExist
	case existing == nil:
		existing = &File{Mode: 0644}
		f.v.files[r.Filepath] = existing
	}
	if flags.Trunc {
		existing.Data = nil
	}
	return &fileWriter{c: f.c, v: f.v, name: r.Filepath}, nil
}

type fileWriter struct {
	c    *Cluster
	v    *volume
	name string
}

func (w *fileWriter) WriteAt(data []byte, offset int64) (int, error) {
	w.c.mu.Lock()
	defer w.c.mu.Unlock()
	file := w.v.files[w.name]
	if file == nil {
		return 0, os.ErrNotExist
	}
	if end := int(offset) + len(data); end > len(file.Data) {
		file.Data = append(file.Data, make([]byte, end-len(file.Data))...)
	}
	copy(file.Data[offset:], data)
	return len(data), nil
}

func (f *volumeFS) Filecmd(r *sftp.Request) error {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	file := f.v.files[r.Filepath]
	switch r.Method {
	case "Setstat":
		if file == nil {
			return os.ErrNotExist
		}
		attrs, flags := r.Attributes(), r.AttrFlags()
		if flags.Permissions {
			file.Mode = int(attrs.Mode & 07777)
		}
		if flags.UidGid {
			file.UID, file.GID = int64(attrs.UID), int64(attrs.GID)
		}
		if flags.Size {
			file.Data = file.Data[:min(len(file.Data), int(attrs.Size))]
		}
		return nil
	case "Rename", "PosixRename":
		if file == nil || file.Directory {
			return os.ErrNotExist
		}
		if target := f.v.files[r.Target]; target != nil && target.Directory {
			return os.ErrExist
		}
		f.v.files[r.Target] = file
		delete(f.v.files, r.Filepath)
		return nil
	case "Remove":
		if file == nil || file.Directory {
			return os.ErrNotExist
		}
		delete(f.v.files, r.Filepath)
		return nil
	case "Mkdir":
		if file != nil {
			return os.ErrExist
		}
		f.v.files[r.Filepath] = &File{Directory: true, Mode: 0755}
		return nil
	}
	return sftp.ErrSSHFxOpUnsupported
}

func (f *volumeFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	f.c.mu.Lock()
	defer f.c.mu.Unlock()
	file := f.v.files[r.Filepath]
	if file == nil {
		return nil, os.ErrNotExist
	}
	if r.Method != "Stat" && r.Method != "Lstat" {
		return nil, sftp.ErrSSHFxOpUnsupported
	}
	return listerAt{info{name: path.Base(r.Filepath), file: *file}}, nil
}

type listerAt []os.FileInfo

func (l listerAt) ListAt(out []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(out, l[offset:])
	if n+int(offset) >= len(l) {
		return n, io.EOF
	}
	return n, nil
}

type info struct {
	name string
	file File
}

func (i info) Name() string       { return i.name }
func (i info) Size() int64        { return int64(len(i.file.Data)) }
func (i info) ModTime() time.Time { return time.Time{} }
func (i info) IsDir() bool        { return i.file.Directory }
func (i info) Sys() any {
	return &sftp.FileStat{UID: uint32(i.file.UID), GID: uint32(i.file.GID)}
}
func (i info) Mode() fs.FileMode {
	mode := fs.FileMode(i.file.Mode) & fs.ModePerm
	if i.file.Directory {
		mode |= fs.ModeDir
	}
	return mode
}

func reply(w http.ResponseWriter, metadata any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200, "metadata": metadata})
}

func replyError(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error_code": status, "error": http.StatusText(status)})
}
