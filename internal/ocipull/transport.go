package ocipull

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/sphr2k/incus-ops/internal/policy"
)

type scopedTransport struct {
	inner       http.RoundTripper
	origin      string
	repository  string
	policy      NetworkPolicy
	transferred atomic.Int64
}

func (t *scopedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	target := req.URL
	if target.Scheme != "https" || target.User != nil || target.Opaque != "" ||
		target.Fragment != "" || strings.ContainsAny(target.Path, "\\") ||
		(req.Method != http.MethodGet && req.Method != http.MethodHead) {
		return nil, ErrPull
	}
	origin := "https://" + strings.ToLower(target.Host)
	path := target.EscapedPath()
	auth := req.Header.Get("Authorization")
	allowed := false
	limit := int64(maxMetadataBytes)
	if origin == t.origin && target.RawQuery == "" {
		base := "/v2/" + t.repository
		switch {
		case path == "/v2/" && auth == "":
			allowed = true
		case digestPath(path, base+"/manifests/"):
			allowed = true
		case digestPath(path, base+"/blobs/"):
			allowed = true
			limit = maxLayoutBytes
		}
	}
	if !allowed && slices.Contains(t.policy.TokenEndpoints, origin+path) {
		scope := target.Query()["scope"]
		allowed = len(scope) == 1 && scope[0] == "repository:"+t.repository+":pull" &&
			(auth == "" || strings.HasPrefix(auth, "Basic "))
	}
	if !allowed && auth == "" && origin != t.origin && slices.Contains(t.policy.BlobOrigins, origin) {
		allowed = true
		limit = maxLayoutBytes
	}
	if !allowed {
		return nil, ErrPull
	}
	response, err := t.inner.RoundTrip(req)
	if err != nil {
		return nil, ErrPull
	}
	if response.ContentLength > limit {
		_ = response.Body.Close()
		return nil, ErrPull
	}
	// A redirected blob must not initiate an auth exchange with a third party.
	if origin != t.origin && limit == maxLayoutBytes && response.Header.Get("WWW-Authenticate") != "" {
		_ = response.Body.Close()
		return nil, ErrPull
	}
	response.Body = &boundedBody{body: response.Body, limit: limit, transferred: &t.transferred}
	return response, nil
}

func digestPath(path, prefix string) bool {
	suffix, present := strings.CutPrefix(path, prefix+"sha256:")
	return present && policy.ValidDigest(suffix)
}

type boundedBody struct {
	body        io.ReadCloser
	limit       int64
	transferred *atomic.Int64
}

func (r *boundedBody) Read(buffer []byte) (int, error) {
	if int64(len(buffer)) > r.limit+1 {
		buffer = buffer[:r.limit+1]
	}
	count, err := r.body.Read(buffer)
	r.limit -= int64(count)
	if r.transferred.Add(int64(count)) > maxLayoutBytes || r.limit < 0 {
		return 0, ErrPull
	}
	return count, err
}

func (r *boundedBody) Close() error {
	return r.body.Close()
}
