package instancedns

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/dns"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"sigs.k8s.io/external-dns/endpoint"
	externaldns "sigs.k8s.io/external-dns/incus-ops-cloudflare"
	"sigs.k8s.io/external-dns/source/annotations"
)

var errCloudflare = errors.New("cloudflare DNS operation failed")

type ExternalDNS struct {
	client   *cloudflare.Client
	provider *externaldns.CloudFlareProvider
	zoneID   string
}

func NewExternalDNS(zoneID, zoneName, token string) *ExternalDNS {
	client := cloudflare.NewClient(
		option.WithBaseURL("https://api.cloudflare.com/client/v4/"),
		option.WithAPIToken(token), option.WithHeaderDel("X-Auth-Key"), option.WithHeaderDel("X-Auth-Email"),
		option.WithMaxRetries(0),
		option.WithHTTPClient(&http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}),
	)
	return newExternalDNS(client, zoneID, zoneName)
}

func newExternalDNS(client *cloudflare.Client, zoneID, zoneName string) *ExternalDNS {
	return &ExternalDNS{client: client, provider: externaldns.NewWithClient(client, zoneID, zoneName), zoneID: zoneID}
}

func (c *ExternalDNS) CheckZone(ctx context.Context, expected string) error {
	zones, err := c.provider.Zones(ctx)
	if err != nil || len(zones) != 1 || zones[0].ID != c.zoneID || zones[0].Name != expected {
		return errCloudflare
	}
	return nil
}

func (c *ExternalDNS) List(ctx context.Context, name string) ([]Record, error) {
	page, err := c.client.DNS.Records.List(ctx, dns.RecordListParams{
		ZoneID:  cloudflare.F(c.zoneID),
		Name:    cloudflare.F(dns.RecordListParamsName{Exact: cloudflare.F(name)}),
		PerPage: cloudflare.F(5.0),
	})
	if err != nil || page == nil || len(page.Result) >= 5 {
		return nil, errCloudflare
	}
	records := make([]Record, 0, len(page.Result))
	for _, r := range page.Result {
		records = append(records, Record{ID: r.ID, Type: string(r.Type), Name: r.Name, Content: r.Content, TTL: int(r.TTL), Proxied: r.Proxied, Comment: r.Comment})
	}
	return records, nil
}

// maxOwnedRecords bounds one owner comment's inventory.
const maxOwnedRecords = 100

func (c *ExternalDNS) Owned(ctx context.Context, comment string) ([]Record, error) {
	page, err := c.client.DNS.Records.List(ctx, dns.RecordListParams{
		ZoneID:  cloudflare.F(c.zoneID),
		Comment: cloudflare.F(dns.RecordListParamsComment{Exact: cloudflare.F(comment)}),
		PerPage: cloudflare.F(float64(maxOwnedRecords)),
	})
	if err != nil || page == nil || len(page.Result) >= maxOwnedRecords {
		return nil, errCloudflare
	}
	records := make([]Record, 0, len(page.Result))
	for _, r := range page.Result {
		records = append(records, Record{ID: r.ID, Type: string(r.Type), Name: r.Name, Content: r.Content, TTL: int(r.TTL), Proxied: r.Proxied, Comment: r.Comment})
	}
	return records, nil
}

func (c *ExternalDNS) Delete(ctx context.Context, id string) error {
	if id == "" {
		return errCloudflare
	}
	if _, err := c.client.DNS.Records.Delete(ctx, id, dns.RecordDeleteParams{ZoneID: cloudflare.F(c.zoneID)}); err != nil {
		return errCloudflare
	}
	return nil
}

func (c *ExternalDNS) Create(ctx context.Context, record Record) error {
	return c.Update(ctx, "", record)
}

func (c *ExternalDNS) Update(ctx context.Context, id string, record Record) error {
	desired := endpoint.NewEndpointWithTTL(record.Name, record.Type, endpoint.TTL(record.TTL), record.Content).
		WithProviderSpecific(annotations.CloudflareRecordCommentProperty, record.Comment)
	if err := c.provider.WriteRecord(ctx, c.zoneID, id, desired); err != nil {
		return errCloudflare
	}
	return nil
}
