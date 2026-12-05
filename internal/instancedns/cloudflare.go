package instancedns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

const cfEndpoint = "https://api.cloudflare.com/client/v4"
const maxAPIResponse = 1 << 20

var resourceID = regexp.MustCompile(`^[a-f0-9]{32}$`)

type Cloudflare struct {
	baseURL string
	token   string
	zoneID  string
	http    *http.Client
}

func NewCloudflare(zoneID, token string) (*Cloudflare, error) {
	if !resourceID.MatchString(zoneID) || token == "" {
		return nil, errors.New("Cloudflare requires a zone ID and DNS token")
	}
	return &Cloudflare{baseURL: cfEndpoint, token: token, zoneID: zoneID, http: &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c *Cloudflare) CheckZone(ctx context.Context, expected string) error {
	var zone struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := c.call(ctx, http.MethodGet, "/zones/"+c.zoneID, nil, &zone); err != nil {
		return err
	}
	if zone.ID != c.zoneID || zone.Name != expected {
		return errors.New("Cloudflare zone ID does not match the configured zone")
	}
	return nil
}

func (c *Cloudflare) List(ctx context.Context, name string) ([]Record, error) {
	path := c.recordsPath() + "?" + url.Values{"name.exact": {name}, "per_page": {"3"}}.Encode()
	var records []Record
	if err := c.call(ctx, http.MethodGet, path, nil, &records); err != nil {
		return nil, err
	}
	if records == nil {
		return nil, errors.New("Cloudflare did not return a record list")
	}
	return records, nil
}

func (c *Cloudflare) Create(ctx context.Context, record Record) error {
	return c.call(ctx, http.MethodPost, c.recordsPath(), &record, nil)
}

func (c *Cloudflare) Update(ctx context.Context, id string, record Record) error {
	if !resourceID.MatchString(id) {
		return errors.New("invalid Cloudflare record ID")
	}
	return c.call(ctx, http.MethodPut, c.recordsPath()+"/"+id, &record, nil)
}

func (c *Cloudflare) recordsPath() string { return "/zones/" + c.zoneID + "/dns_records" }

func (c *Cloudflare) call(ctx context.Context, method, path string, body *Record, target any) error {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return errors.New("cannot construct Cloudflare request")
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	request.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(request)
	if err != nil {
		return errors.New("Cloudflare request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("Cloudflare request returned HTTP %d", resp.StatusCode)
	}
	var response struct {
		Success bool            `json:"success"`
		Result  json.RawMessage `json:"result"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponse+1))
	if err != nil || len(raw) > maxAPIResponse || json.Unmarshal(raw, &response) != nil || !response.Success {
		return errors.New("Cloudflare did not confirm the requested operation")
	}
	if target != nil && json.Unmarshal(response.Result, target) != nil {
		return errors.New("unexpected Cloudflare response")
	}
	return nil
}
