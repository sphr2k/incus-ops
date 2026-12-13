package gitsource

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/sideband"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/memory"
)

const (
	maxAdvertisementBytes = 2 << 20
	maxPackResponseBytes  = 32 << 20
)

var errGitResponseLimit = errors.New("received Git HTTP response exceeds size limit")

type fetchedRevision struct {
	revision string
	commit   *object.Commit
	store    *memory.Storage
}

func (source *Source) fetch(ctx context.Context, verifiedRevision string) (fetchedRevision, error) {
	var result fetchedRevision
	var auth transport.AuthMethod
	if source.config.TokenFile != "" {
		token, err := readToken(source.config.TokenFile)
		if err != nil {
			return result, err
		}
		auth = &githttp.BasicAuth{Username: "x-access-token", Password: token}
	}

	roots, err := readRoots(source.config.CAFile)
	if err != nil {
		return result, err
	}
	httpTransport := &http.Transport{
		TLSClientConfig:        &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:      true,
		MaxResponseHeaderBytes: 64 << 10,
	}
	defer httpTransport.CloseIdleConnections()
	client := githttp.NewClientWithOptions(&http.Client{Transport: gitHTTP{httpTransport}},
		&githttp.ClientOptions{RedirectPolicy: githttp.NoFollowRedirects})

	canonical, err := url.Parse(source.config.URL)
	if err != nil {
		return result, errors.New("invalid Git repository URL")
	}
	endpoint, err := transport.NewEndpoint(source.config.URL)
	if err != nil {
		return result, errors.New("invalid Git repository URL")
	}
	endpoint.Path = strings.TrimRight(canonical.EscapedPath(), "/")
	session, err := client.NewUploadPackSession(endpoint, auth)
	if err != nil {
		return result, gitError(ctx, "unable to open Git HTTPS session")
	}
	defer func() { _ = session.Close() }()

	refs, err := session.AdvertisedReferencesContext(ctx)
	if err != nil {
		return result, gitError(ctx, "Git fetch failed; check repository access and ref")
	}
	hash, pinned := refs.References[source.config.Ref], objectID.MatchString(source.config.Ref)
	if pinned {
		hash = plumbing.NewHash(source.config.Ref)
	}
	if hash.IsZero() {
		return result, errors.New("requested Git ref was not advertised")
	}
	if !pinned && hash.String() == verifiedRevision {
		return fetchedRevision{revision: verifiedRevision}, nil
	}

	pack, err := requestPack(ctx, session, refs, hash)
	if err != nil {
		return result, err
	}
	result.store, err = parsePack(ctx, pack)
	if err != nil {
		return fetchedRevision{}, gitError(ctx, "invalid Git pack or Git pack exceeds resource limits")
	}
	result.commit, err = peelCommit(result.store, hash)
	if err != nil || pinned && result.commit.Hash != hash {
		return fetchedRevision{}, errors.New("fetched Git ref does not resolve to the requested commit")
	}
	result.revision = result.commit.Hash.String()
	return result, nil
}

func requestPack(ctx context.Context, session transport.UploadPackSession, refs *packp.AdvRefs, hash plumbing.Hash) ([]byte, error) {
	request := packp.NewUploadPackRequestFromCapabilities(refs.Capabilities)
	request.Capabilities.Delete(capability.ThinPack)
	request.Wants = append(request.Wants, hash)
	response, err := session.UploadPack(ctx, request)
	if err != nil {
		return nil, gitError(ctx, "Git fetch failed; check repository access and ref")
	}
	defer func() { _ = response.Close() }()

	var data io.Reader = response
	switch {
	case request.Capabilities.Supports(capability.Sideband64k):
		data = sideband.NewDemuxer(sideband.Sideband64k, response)
	case request.Capabilities.Supports(capability.Sideband):
		data = sideband.NewDemuxer(sideband.Sideband, response)
	}
	pack, err := io.ReadAll(io.LimitReader(data, maxPackResponseBytes+1))
	if err != nil || len(pack) > maxPackResponseBytes {
		return nil, gitError(ctx, "unable to read Git pack within size limit")
	}
	return pack, nil
}

func peelCommit(store *memory.Storage, hash plumbing.Hash) (*object.Commit, error) {
	for range 32 {
		entry, err := object.GetObject(store, hash)
		if err != nil {
			return nil, err
		}
		switch entry := entry.(type) {
		case *object.Commit:
			return entry, nil
		case *object.Tag:
			hash = entry.Target
		default:
			return nil, errors.New("not a commit or tag")
		}
	}
	return nil, errors.New("too many nested Git tags")
}

func (revision fetchedRevision) history(ctx context.Context) ([]string, error) {
	pending := []plumbing.Hash{revision.commit.Hash}
	seen := map[plumbing.Hash]bool{revision.commit.Hash: true}
	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hash := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		commit, err := object.GetCommit(revision.store, hash)
		if err != nil {
			return nil, errors.New("unable to verify complete Git history")
		}
		if _, err := revision.store.EncodedObject(plumbing.TreeObject, commit.TreeHash); err != nil {
			return nil, errors.New("unable to verify complete Git history")
		}
		for _, parent := range commit.ParentHashes {
			if !seen[parent] {
				if len(seen) == maxPackObjects {
					return nil, errors.New("repository history exceeds Git object limit")
				}
				seen[parent] = true
				pending = append(pending, parent)
			}
		}
	}
	ancestors := make([]string, 0, len(seen))
	for hash := range maps.Keys(seen) {
		ancestors = append(ancestors, hash.String())
	}
	slices.Sort(ancestors)
	return ancestors, nil
}

func readConfigFile(name string, limit int64, purpose string) ([]byte, error) {
	info, err := os.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a readable regular file", purpose)
	}
	file, err := os.Open(name)
	if err != nil {
		return nil, fmt.Errorf("unable to open %s", purpose)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, fmt.Errorf("unable to read %s within size limit", purpose)
	}
	return data, nil
}

func readToken(name string) (string, error) {
	data, err := readConfigFile(name, 4096, "Git token file")
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" || strings.ContainsFunc(token, func(r rune) bool { return r < '!' || r > '~' }) {
		return "", errors.New("source token file must contain one token")
	}
	return token, nil
}

func readRoots(name string) (*x509.CertPool, error) {
	if name == "" {
		return nil, nil
	}
	data, err := readConfigFile(name, 1<<20, "Git CA file")
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(data) {
		return nil, errors.New("configured Git CA file contains no valid certificates")
	}
	return roots, nil
}

// Only our HTTPS transport can carry credentials, and every response body is bounded
// before it reaches go-git's reference, packet or error decoders.
type gitHTTP struct{ *http.Transport }

func (t gitHTTP) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" {
		return nil, errors.New("only HTTPS is permitted for Git requests")
	}
	response, err := t.Transport.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	limit := int64(maxAdvertisementBytes)
	if request.Method == http.MethodPost && response.StatusCode == http.StatusOK {
		limit = maxPackResponseBytes
	}
	if response.ContentLength > limit {
		_ = response.Body.Close()
		return nil, errGitResponseLimit
	}
	response.Body = &boundedBody{body: response.Body, limit: limit + 1}
	return response, nil
}

type boundedBody struct {
	body  io.ReadCloser
	limit int64
}

func (body *boundedBody) Read(buf []byte) (int, error) {
	if body.limit <= 0 {
		return 0, errGitResponseLimit
	}
	n, err := body.body.Read(buf[:min(int64(len(buf)), body.limit)])
	body.limit -= int64(n)
	if body.limit == 0 {
		return n - 1, errGitResponseLimit
	}
	return n, err
}

func (body *boundedBody) Close() error { return body.body.Close() }

func gitError(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", message, err)
	}
	return errors.New(message)
}
