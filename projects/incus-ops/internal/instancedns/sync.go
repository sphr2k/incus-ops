// Package instancedns reconciles explicitly published instance hostnames.
package instancedns

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

type Config struct {
	Zone, Target, Owner string
	AllowedDomains      []string
	// Projects are the deployment's projects. Records carrying one of their
	// owner comments whose hostname is no longer published are removed.
	Projects []string
	// Published are hostnames other providers publish. Owner comments do
	// not name the provider, so their records are never removed here.
	Published []string
}

type Publication struct {
	Hostname, Project, Instance string
}

type Record struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Proxied bool   `json:"proxied"`
	Comment string `json:"comment"`
}

type Records interface {
	List(context.Context, string) ([]Record, error)
	// Owned lists the zone's records carrying an owner comment.
	Owned(context.Context, string) ([]Record, error)
	Create(context.Context, Record) error
	Update(context.Context, string, Record) error
	Delete(context.Context, string) error
}

type Change struct {
	Action string `json:"action"`
	Name   string `json:"name"`
}

type desiredRecord struct {
	record        Record
	legacyComment string
}

type planned struct {
	change        Change
	before        Record
	after         Record
	legacyComment string
}

var ownerName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

func ownerComment(owner, project string) string {
	return fmt.Sprintf("incus-ops:%x", sha256.Sum256([]byte(owner+"/"+project)))
}

func legacyInstanceComment(owner, project, instance string) string {
	return fmt.Sprintf("incus-ops:%x", sha256.Sum256([]byte(owner+"/"+project+"/"+instance)))
}

func (cfg Config) records(publications []Publication) ([]desiredRecord, error) {
	if !manifest.ValidDNSName(cfg.Zone) || !ownerName.MatchString(cfg.Owner) || len(cfg.AllowedDomains) == 0 {
		return nil, errors.New("expected a canonical Cloudflare zone, allowed domains and a stable DNS owner")
	}
	for _, domain := range cfg.AllowedDomains {
		if !manifest.ValidDNSName(domain) || !manifest.DNSNameWithin(domain, cfg.Zone) {
			return nil, errors.New("allowed DNS domain is outside the configured zone")
		}
	}
	target, kind := cfg.Target, "CNAME"
	if ip, err := netip.ParseAddr(target); err == nil {
		if ip.Zone() != "" || ip.Is4In6() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			return nil, errors.New("DNS target must be an unscoped public ingress IP or hostname")
		}
		target, kind = ip.String(), "AAAA"
		if ip.Is4() {
			kind = "A"
		}
	} else if !manifest.ValidDNSName(target) {
		return nil, errors.New("invalid DNS ingress target")
	}

	seen := make(map[string]bool)
	var desired []desiredRecord
	for _, publication := range publications {
		host := publication.Hostname
		if !manifest.ValidDNSName(host) || host == target || seen[host] ||
			!slices.ContainsFunc(cfg.AllowedDomains, func(domain string) bool {
				return manifest.DNSNameWithin(host, domain)
			}) {
			return nil, fmt.Errorf("invalid or duplicate public DNS hostname %q for the configured zone", host)
		}
		seen[host] = true
		desired = append(desired, desiredRecord{
			record:        Record{Type: kind, Name: host, Content: target, TTL: 1, Comment: ownerComment(cfg.Owner, publication.Project)},
			legacyComment: legacyInstanceComment(cfg.Owner, publication.Project, publication.Instance),
		})
	}
	slices.SortFunc(desired, func(a, b desiredRecord) int { return strings.Compare(a.record.Name, b.record.Name) })
	return desired, nil
}

// Sync plans the whole batch before writing. A record this owner wrote for one
// of the configured projects is removed once its hostname is no longer
// published. Apply requires a single DNS writer for the configured owner and
// names.
func Sync(ctx context.Context, cfg Config, publications []Publication, api Records, apply bool) ([]Change, error) {
	desired, err := cfg.records(publications)
	if err != nil {
		return nil, err
	}
	plan := make([]planned, 0, len(desired))
	changes := make([]Change, 0, len(desired))
	for _, item := range desired {
		record := item.record
		before, err := api.List(ctx, record.Name)
		if err != nil {
			return nil, err
		}
		step := planned{change: Change{Action: "create", Name: record.Name}, after: record, legacyComment: item.legacyComment}
		before, err = competingRecords(record, item.legacyComment, before)
		if err != nil {
			return nil, err
		}
		if len(before) == 1 {
			step.before = before[0]
			step.change.Action = "update"
			step.after.ID = step.before.ID
			if step.before == step.after {
				step.change.Action = "unchanged"
			}
		}
		plan = append(plan, step)
		changes = append(changes, step.change)
	}
	stale, err := cfg.stale(ctx, desired, api)
	if err != nil {
		return nil, err
	}
	for _, record := range stale {
		changes = append(changes, Change{Action: "delete", Name: record.Name})
	}
	if !apply {
		return changes, nil
	}
	for _, step := range plan {
		if step.change.Action == "unchanged" {
			continue
		}
		live, err := api.List(ctx, step.after.Name)
		if err != nil {
			return nil, err
		}
		live, err = competingRecords(step.after, step.legacyComment, live)
		if err != nil {
			return nil, err
		}
		if step.change.Action == "create" && len(live) == 0 {
			err = api.Create(ctx, step.after)
		} else if step.change.Action == "update" && len(live) == 1 && live[0] == step.before {
			record := step.after
			record.ID = ""
			err = api.Update(ctx, step.before.ID, record)
		} else {
			return nil, fmt.Errorf("public DNS record %q changed since planning", step.after.Name)
		}
		if err != nil {
			return nil, err
		}
	}
	for _, record := range stale {
		live, err := api.List(ctx, record.Name)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(live, record) {
			return nil, fmt.Errorf("public DNS record %q changed since planning", record.Name)
		}
		if err := api.Delete(ctx, record.ID); err != nil {
			return nil, err
		}
	}
	return changes, nil
}

// stale returns the records carrying a configured project's owner comment
// whose hostname is no longer published. Only address and alias records
// within the allowed domains are candidates; anything else stays.
func (cfg Config) stale(ctx context.Context, desired []desiredRecord, api Records) ([]Record, error) {
	published := make(map[string]bool, len(desired)+len(cfg.Published))
	for _, item := range desired {
		published[item.record.Name] = true
	}
	for _, name := range cfg.Published {
		published[name] = true
	}
	var stale []Record
	projects := slices.Clone(cfg.Projects)
	slices.Sort(projects)
	for _, project := range slices.Compact(projects) {
		comment := ownerComment(cfg.Owner, project)
		owned, err := api.Owned(ctx, comment)
		if err != nil {
			return nil, err
		}
		for _, record := range owned {
			if record.ID == "" || record.Comment != comment || published[record.Name] ||
				(record.Type != "A" && record.Type != "AAAA" && record.Type != "CNAME") ||
				!slices.ContainsFunc(cfg.AllowedDomains, func(domain string) bool {
					return manifest.DNSNameWithin(record.Name, domain)
				}) {
				continue
			}
			stale = append(stale, record)
		}
	}
	slices.SortFunc(stale, func(a, b Record) int {
		return strings.Compare(a.Name+"/"+a.Type+"/"+a.ID, b.Name+"/"+b.Type+"/"+b.ID)
	})
	return stale, nil
}

// The other address family can coexist at this name. A CNAME claims the whole
// hostname, so type replacement requires a single record owned by this writer.
// Ownership is the owner/project comment. The publishing instance's own legacy
// instance comment is accepted once and rewritten to that owner/project comment.
func competingRecords(desired Record, legacyComment string, live []Record) ([]Record, error) {
	var matching []Record
	for _, record := range live {
		if record.ID == "" || record.Name != desired.Name {
			return nil, fmt.Errorf("invalid Cloudflare inventory for %q", desired.Name)
		}
		if (record.Type == "A" && desired.Type == "AAAA") || (record.Type == "AAAA" && desired.Type == "A") {
			continue
		}
		owned := record.Comment == desired.Comment || (legacyComment != "" && record.Comment == legacyComment)
		if len(matching) > 0 || !owned {
			return nil, fmt.Errorf("public DNS record %q has conflicting or externally owned entries", desired.Name)
		}
		matching = append(matching, record)
	}
	return matching, nil
}
