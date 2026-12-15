package manifest

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/prometheus/common/model"
)

const (
	ScrapeDiscoveryMount    = "/ops-scrape-discovery"
	ScrapeDiscoveryFilename = "targets.json"
)

func ScrapeDiscoveryVolume(consumer string) string {
	name := sha256.Sum256([]byte(consumer))
	return fmt.Sprintf("ops-scrape-discovery-%x", name[:12])
}

type ScrapeTarget = Object[ScrapeTargetSpec]

type ScrapeInstanceReference struct {
	Name    string `json:"name"`
	Network string `json:"network"`
}

type ScrapeTargetSpec struct {
	InstanceRef *ScrapeInstanceReference `json:"instanceRef,omitempty"`
	Endpoint    string                   `json:"endpoint,omitempty"`
	Port        int                      `json:"port,omitempty"`
	Scheme      string                   `json:"scheme,omitempty"`
	Path        string                   `json:"path,omitempty"`
	Interval    string                   `json:"interval,omitempty"`
	Timeout     string                   `json:"timeout,omitempty"`
	Labels      map[string]string        `json:"labels,omitempty"`
}

var (
	scrapeLabelName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	scrapePath      = regexp.MustCompile(`^/[A-Za-z0-9/._~-]*$`)
)

func decodeScrapeTarget(raw []byte) (ScrapeTargetSpec, error) {
	var spec ScrapeTargetSpec
	if decodeStrict(raw, &spec) != nil {
		return ScrapeTargetSpec{}, errors.New("invalid ScrapeTarget spec")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ScrapeTargetSpec{}, errors.New("invalid ScrapeTarget spec")
	}
	_, endpoint := fields["endpoint"]
	_, instance := fields["instanceRef"]
	if endpoint == instance {
		return ScrapeTargetSpec{}, errors.New("ScrapeTarget requires exactly one endpoint or instanceRef")
	}
	if endpoint {
		for _, name := range []string{"port", "scheme", "path"} {
			if _, present := fields[name]; present {
				return ScrapeTargetSpec{}, errors.New("ScrapeTarget endpoint cannot set port, scheme or path separately")
			}
		}
	}
	err := spec.normalize()
	return spec, err
}

func (spec *ScrapeTargetSpec) normalize() error {
	if (spec.InstanceRef == nil) == (spec.Endpoint == "") {
		return errors.New("ScrapeTarget requires exactly one endpoint or instanceRef")
	}
	if ref := spec.InstanceRef; ref != nil {
		if !validName(ref.Name) || !validName(ref.Network) || spec.Port < 1 || spec.Port > 65535 {
			return errors.New("ScrapeTarget instanceRef requires an instance, network and valid port")
		}
		spec.Scheme = defaultString(spec.Scheme, "http")
		spec.Path = defaultString(spec.Path, "/metrics")
		if !scrapeScheme(spec.Scheme) || !scrapePath.MatchString(spec.Path) {
			return errors.New("ScrapeTarget requires a valid HTTP scheme and metrics path")
		}
	} else {
		if spec.Port != 0 || spec.Scheme != "" || spec.Path != "" {
			return errors.New("ScrapeTarget endpoint cannot set port, scheme or path separately")
		}
		if _, _, _, err := spec.ExternalTarget(); err != nil {
			return err
		}
	}
	spec.Interval = defaultString(spec.Interval, "60s")
	spec.Timeout = defaultString(spec.Timeout, "10s")
	interval, iErr := model.ParseDuration(spec.Interval)
	timeout, tErr := model.ParseDuration(spec.Timeout)
	if iErr != nil || tErr != nil || timeout <= 0 || interval < timeout {
		return errors.New("ScrapeTarget requires positive durations with timeout at most interval")
	}
	for name, value := range spec.Labels {
		if name == "job" || name == "instance" || strings.HasPrefix(name, "__") ||
			!scrapeLabelName.MatchString(name) || !model.LabelValue(value).IsValid() {
			return errors.New("ScrapeTarget contains a reserved or invalid label")
		}
	}
	return nil
}

func scrapeScheme(s string) bool { return s == "http" || s == "https" }

// ExternalTarget returns a file-SD address and the associated request labels.
// Reject query strings entirely so tokens cannot enter the accepted snapshot
// through target parameters. Scraper configuration owns authentication.
func (spec ScrapeTargetSpec) ExternalTarget() (address, scheme, path string, err error) {
	invalid := errors.New("ScrapeTarget endpoint must be a plain absolute HTTP URL without credentials, query or fragment")
	u, parseErr := url.Parse(spec.Endpoint)
	if parseErr != nil || !scrapeScheme(u.Scheme) || u.Opaque != "" || u.User != nil ||
		strings.ContainsAny(spec.Endpoint, "?#%") || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return "", "", "", invalid
	}
	host := strings.ToLower(u.Hostname())
	if ip, ipErr := netip.ParseAddr(host); ipErr == nil {
		host = ip.String()
	} else if strings.HasPrefix(u.Host, "[") || !ValidDNSName(host) {
		return "", "", "", invalid
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	number, portErr := strconv.Atoi(port)
	path = defaultString(u.Path, "/metrics")
	if portErr != nil || number < 1 || number > 65535 || !scrapePath.MatchString(path) {
		return "", "", "", invalid
	}
	return net.JoinHostPort(host, strconv.Itoa(number)), u.Scheme, path, nil
}

func (set Set) validateScrapeTargets() error {
	seen := make(map[Identity]bool)
	for _, target := range set.ScrapeTargets {
		id := Identity{Kind: ScrapeTargetKind, Project: target.Metadata.Project, Name: target.Metadata.Name}
		if seen[id] {
			return errors.New("duplicate ScrapeTarget identity")
		}
		seen[id] = true
		if set.IncusOps != nil && target.Metadata.Project != set.IncusOps.Metadata.Project {
			return errors.New("ScrapeTarget must belong to the configured project")
		}
	}
	if set.IncusOps == nil {
		return nil
	}
	for _, ref := range set.IncusOps.Spec.ScrapeConsumers {
		found := false
		for _, instance := range set.Instances {
			if instance.Metadata.Project == set.IncusOps.Metadata.Project && instance.Metadata.Name == ref.Name &&
				instance.Spec.Incus.Type == api.InstanceTypeContainer && !ManagementName(instance.Metadata.Name) {
				if err := set.validateScrapeMount(instance); err != nil {
					return err
				}
				found = true
				break
			}
		}
		if !found {
			return errors.New("scrape discovery consumer must select a declared container in the same project")
		}
	}
	return nil
}

func (spec IncusOpsSpec) AuthorizesScrapeConsumer(name string) bool {
	return slices.Contains(spec.ScrapeConsumers, NamedReference{Name: name})
}

func (set Set) validateScrapeMount(instance Instance) error {
	collides := func(path string) bool {
		return path != "" && path != "/" && (path == ScrapeDiscoveryMount ||
			strings.HasPrefix(path, ScrapeDiscoveryMount+"/") || strings.HasPrefix(ScrapeDiscoveryMount, path+"/"))
	}
	if devices := instance.Spec.Incus.Devices; devices != nil {
		for _, device := range *devices {
			if collides(device["path"]) {
				return errors.New("scrape discovery mount conflicts with an Instance disk")
			}
		}
	}
	for _, ref := range instance.Spec.ConfigurationRefs {
		for _, cfg := range set.Configurations {
			if cfg.Metadata.Project == instance.Metadata.Project && cfg.Metadata.Name == ref.Name {
				for target := range cfg.Spec.Files {
					if collides(target) {
						return errors.New("scrape discovery mount conflicts with a Configuration file")
					}
				}
			}
		}
	}
	return nil
}
