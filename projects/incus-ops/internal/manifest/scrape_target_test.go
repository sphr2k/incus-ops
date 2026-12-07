package manifest

import (
	"strings"
	"testing"
)

func decodeScrape(t *testing.T, spec string) (Set, error) {
	t.Helper()
	return Decode("fixture", strings.NewReader(`{
      "apiVersion":"incus-ops.io/v1alpha1","kind":"ScrapeTarget",
      "metadata":{"name":"application"},"spec":`+spec+`
    }`))
}

func TestScrapeTargetSnapshot(t *testing.T) {
	set, err := decodeScrape(t, `{"instanceRef":{"name":"application","network":"private"},"port":9090}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeSnapshot(raw)
	if err != nil || len(got.ScrapeTargets) != 1 {
		t.Fatalf("decode: %+v, %v", got, err)
	}
	spec := got.ScrapeTargets[0].Spec
	if spec.Interval != "60s" || spec.Timeout != "10s" || spec.Scheme != "http" || spec.Path != "/metrics" {
		t.Fatalf("unexpected defaults: %+v", spec)
	}
}

func TestScrapeTargetStrictValidation(t *testing.T) {
	for name, spec := range map[string]string{
		"both":          `{"endpoint":"https://example.invalid", "instanceRef":{"name":"app","network":"net"},"port":1}`,
		"zero port":     `{"endpoint":"https://example.invalid", "port":0}`,
		"null ref":      `{"endpoint":"https://example.invalid", "instanceRef":null}`,
		"endpoint port": `{"endpoint":"https://example.invalid", "port":443}`,
		"query":         `{"endpoint":"https://example.invalid/?token=synthetic"}`,
		"userinfo":      `{"endpoint":"https://user:synthetic@example.invalid"}`,
		"fragment":      `{"endpoint":"https://example.invalid/#fragment"}`,
		"scheme":        `{"endpoint":"ftp://example.invalid"}`,
		"port":          `{"endpoint":"https://example.invalid:65536"}`,
		"relative":      `{"endpoint":"/metrics"}`,
		"missing nic":   `{"instanceRef":{"name":"app"},"port":9090}`,
		"cross project": `{"instanceRef":{"name":"app","network":"net","project":"other"},"port":9090}`,
		"duration":      `{"endpoint":"https://example.invalid", "interval":"10s","timeout":"11s"}`,
		"malformed":     `{"endpoint":"https://example.invalid", "timeout":"later"}`,
		"zero timeout":  `{"endpoint":"https://example.invalid", "timeout":"0s"}`,
		"reserved":      `{"endpoint":"https://example.invalid","labels":{"__param_auth":"value"}}`,
		"instance":      `{"endpoint":"https://example.invalid","labels":{"instance":"value"}}`,
		"job":           `{"endpoint":"https://example.invalid","labels":{"job":"value"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeScrape(t, spec); err == nil {
				t.Fatal("invalid ScrapeTarget accepted")
			}
		})
	}
}
