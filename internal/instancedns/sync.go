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
	Create(context.Context, Record) error
	Update(context.Context, string, Record) error
}

type Change struct {
	Action string `json:"action"`
	Name   string `json:"name"`
}

type planned struct {
	change Change
	before Record
	after  Record
}

var ownerName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

func (cfg Config) records(set manifest.Set) ([]Record, error) {
	if !manifest.ValidDNSName(cfg.Zone) || !ownerName.MatchString(cfg.Owner) {
		return nil, errors.New("expected a canonical Cloudflare zone and a stable DNS owner name")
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
	var desired []Record
	for _, instance := range set.Instances {
		if instance.Spec.PublicDNS == nil {
			continue
		}
		host := instance.Spec.PublicDNS.Hostname
		if !strings.HasSuffix(host, "."+cfg.Zone) || host == target || seen[host] {
			return nil, fmt.Errorf("invalid or duplicate public DNS hostname %q for the configured zone", host)
		}
		seen[host] = true
		desired = append(desired, Record{Type: kind, Name: host, Content: target, TTL: 1,
			Comment: fmt.Sprintf("incus-ops:%x", sha256.Sum256([]byte(cfg.Owner+"/"+instance.Metadata.Project+"/"+instance.Metadata.Name)))})
	}
	slices.SortFunc(desired, func(a, b Record) int { return strings.Compare(a.Name, b.Name) })
	return desired, nil
}

// Sync plans the whole batch before writing. Retain records when instances opt
// out. Apply requires a single DNS writer for the configured owner and names.
func Sync(ctx context.Context, cfg Config, set manifest.Set, api Records, apply bool) ([]Change, error) {
	desired, err := cfg.records(set)
	if err != nil {
		return nil, err
	}
	plan := make([]planned, 0, len(desired))
	changes := make([]Change, 0, len(desired))
	for _, record := range desired {
		before, err := api.List(ctx, record.Name)
		if err != nil {
			return nil, err
		}
		step := planned{change: Change{Action: "create", Name: record.Name}, after: record}
		switch len(before) {
		case 0:
		case 1:
			step.before = before[0]
			if step.before.ID == "" || step.before.Name != record.Name || step.before.Comment != record.Comment {
				return nil, fmt.Errorf("public DNS record %q is already owned externally", record.Name)
			}
			step.change.Action = "update"
			step.after.ID = step.before.ID
			if step.before == step.after {
				step.change.Action = "unchanged"
			}
		default:
			return nil, fmt.Errorf("public DNS record %q has conflicting entries", record.Name)
		}
		plan = append(plan, step)
		changes = append(changes, step.change)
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
	return changes, nil
}
