package incusapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// ProjectMetrics reads Incus metrics over the pinned API connection and keeps
// only samples labelled with the configured project. Incus also returns
// server-wide series for project-specific requests.
func (c *Client) ProjectMetrics(ctx context.Context) ([]byte, error) {
	const maxResponse = 4 << 20
	if !c.server.HasExtension("metrics") {
		return nil, errors.New("server does not support Incus metrics")
	}
	info, err := c.server.GetConnectionInfo()
	if err != nil {
		return nil, err
	}
	endpoint, err := url.JoinPath(info.URL, "1.0", "metrics")
	if err != nil {
		return nil, err
	}
	query := url.Values{"project": {c.project}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.server.DoHTTP(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("failed to read Incus metrics")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse {
		return nil, errors.New("could not read bounded Incus metrics response")
	}
	return projectMetrics(body, c.project)
}

func projectMetrics(body []byte, project string) ([]byte, error) {
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(families))
	for name := range families {
		names = append(names, name)
	}
	sort.Strings(names)
	var result bytes.Buffer
	for _, name := range names {
		family := families[name]
		keep := family.Metric[:0]
		for _, sample := range family.Metric {
			for _, label := range sample.Label {
				if label.GetName() == "project" && label.GetValue() == project {
					keep = append(keep, sample)
					break
				}
			}
		}
		if len(keep) == 0 {
			continue
		}
		family.Metric = keep
		if _, err := expfmt.MetricFamilyToText(&result, family); err != nil {
			return nil, err
		}
	}
	return result.Bytes(), nil
}
