package certs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/dns"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/libdns/libdns"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

var ErrChallengeOutOfScope = errors.New("ACME DNS-01 challenge record is outside authorized zone/domain scope")

// TokenSource retrieves a short-lived broker-authorized DNS credential for ACME DNS-01.
type TokenSource func(ctx context.Context) (string, error)

// CloudflareDNS01Provider implements libdns.RecordAppender and libdns.RecordDeleter
// strictly scoped to _acme-challenge TXT records inside one authorized Cloudflare zone.
// It never modifies A/AAAA/CNAME or external-dns ownership TXT records.
type CloudflareDNS01Provider struct {
	ZoneID         string
	Zone           string
	AllowedDomains []string
	Token          TokenSource
	BaseURL        string // Optional override for testing
}

func (p *CloudflareDNS01Provider) validateRecord(zone string, rec libdns.Record) (fqdn, value string, err error) {
	rr := rec.RR()
	if rr.Type != "TXT" {
		return "", "", ErrChallengeOutOfScope
	}
	cleanZone := strings.TrimSuffix(strings.ToLower(zone), ".")
	if cleanZone != strings.ToLower(p.Zone) {
		return "", "", ErrChallengeOutOfScope
	}
	name := strings.TrimSuffix(strings.ToLower(rr.Name), ".")
	if name == "" || !strings.HasPrefix(name, "_acme-challenge") {
		return "", "", ErrChallengeOutOfScope
	}
	if strings.HasSuffix(name, "."+cleanZone) {
		fqdn = name
	} else {
		fqdn = name + "." + cleanZone
	}
	// Strip "_acme-challenge." prefix to check the target domain against AllowedDomains.
	targetDomain, ok := strings.CutPrefix(fqdn, "_acme-challenge.")
	if !ok || !manifest.DNSNameWithin(targetDomain, p.Zone) ||
		!slices.ContainsFunc(p.AllowedDomains, func(d string) bool {
			return manifest.DNSNameWithin(targetDomain, d)
		}) {
		return "", "", ErrChallengeOutOfScope
	}
	return fqdn, rr.Data, nil
}

func (p *CloudflareDNS01Provider) client(ctx context.Context) (*cloudflare.Client, error) {
	if p.Token == nil {
		return nil, errors.New("DNS-01 token source unavailable")
	}
	token, err := p.Token(ctx)
	if err != nil {
		return nil, err
	}
	opts := []option.RequestOption{option.WithAPIToken(token)}
	if p.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(p.BaseURL))
	}
	return cloudflare.NewClient(opts...), nil
}

func (p *CloudflareDNS01Provider) AppendRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	client, err := p.client(ctx)
	if err != nil {
		return nil, err
	}
	var created []libdns.Record
	for _, rec := range recs {
		fqdn, val, err := p.validateRecord(zone, rec)
		if err != nil {
			return created, err
		}
		quoted := fmt.Sprintf("%q", strings.Trim(val, `"`))
		_, err = client.DNS.Records.New(ctx, dns.RecordNewParams{
			ZoneID: cloudflare.F(p.ZoneID),
			Body: dns.TXTRecordParam{
				Name:    cloudflare.F(fqdn),
				Type:    cloudflare.F(dns.TXTRecordTypeTXT),
				Content: cloudflare.F(quoted),
				TTL:     cloudflare.F(dns.TTL(60)),
			},
		})
		if err != nil {
			return created, err
		}
		created = append(created, rec)
	}
	return created, nil
}

func (p *CloudflareDNS01Provider) DeleteRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	client, err := p.client(ctx)
	if err != nil {
		return nil, err
	}
	var deleted []libdns.Record
	for _, rec := range recs {
		fqdn, val, err := p.validateRecord(zone, rec)
		if err != nil {
			return deleted, err
		}
		want := strings.Trim(val, `"`)
		page, err := client.DNS.Records.List(ctx, dns.RecordListParams{
			ZoneID: cloudflare.F(p.ZoneID),
			Name:   cloudflare.F(dns.RecordListParamsName{Exact: cloudflare.F(fqdn)}),
			Type:   cloudflare.F(dns.RecordListParamsTypeTXT),
		})
		if err != nil {
			return deleted, err
		}
		for _, item := range page.Result {
			if strings.Trim(item.Content, `"`) != want {
				continue
			}
			if _, err := client.DNS.Records.Delete(ctx, item.ID, dns.RecordDeleteParams{
				ZoneID: cloudflare.F(p.ZoneID),
			}); err != nil {
				return deleted, err
			}
		}
		deleted = append(deleted, rec)
	}
	return deleted, nil
}
