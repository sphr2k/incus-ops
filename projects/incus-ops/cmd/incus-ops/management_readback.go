package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const actionsIssuer = "https://token.actions.githubusercontent.com"

var repositoryIDPattern = regexp.MustCompile(`^[1-9][0-9]*$`)

type workflowClaims struct {
	RepositoryID string `json:"repository_id"`
	WorkflowRef  string `json:"workflow_ref"`
	Ref          string `json:"ref"`
	Event        string `json:"event_name"`
	Runner       string `json:"runner_environment"`
}

func (c workflowClaims) permits(repositoryID, workflowRef string) bool {
	return c.RepositoryID == repositoryID && c.WorkflowRef == workflowRef &&
		c.Ref == "refs/heads/main" && c.Runner == "github-hosted" &&
		slices.Contains([]string{"workflow_run", "workflow_dispatch", "schedule"}, c.Event)
}

func runManagementReadback(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("incus-ops management-readback", flag.ContinueOnError)
	flags.SetOutput(stderr)
	address := flags.String("listen", ":8080", "Internal HTTP listener behind a TLS terminator")
	audience := flags.String("audience", "", "GitHub Actions OIDC audience")
	repositoryID := flags.String("repository-id", "", "Allowed immutable GitHub repository ID")
	workflow := flags.String("workflow-ref", "", "Allowed GitHub Actions workflow ref on main")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || !repositoryIDPattern.MatchString(*repositoryID) || *audience == "" ||
		!strings.Contains(*workflow, "/.github/workflows/") || !strings.HasSuffix(*workflow, "@refs/heads/main") {
		_, _ = fmt.Fprintln(stderr, "readback requires an audience, repository ID and exact workflow ref on main")
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	keyCtx := oidc.ClientContext(ctx, &http.Client{Timeout: 4 * time.Second})
	keys := oidc.NewRemoteKeySet(keyCtx, actionsIssuer+"/.well-known/jwks")
	verifier := oidc.NewVerifier(actionsIssuer, keys, &oidc.Config{ClientID: *audience, SupportedSigningAlgs: []string{oidc.RS256}})
	source := &http.Client{
		Timeout: 6 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", manifest.ManagementReadbackSocket)
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer source.CloseIdleConnections()

	server := &http.Server{
		Addr: *address, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 12 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10,
		Handler: managementReadbackHandler(verifier, source, *repositoryID, *workflow),
	}
	cancelClose := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer cancelClose()
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		_, _ = fmt.Fprintln(stderr, "management readback listener unavailable")
		return 1
	}
	return 0
}

func managementReadbackHandler(verifier *oidc.IDTokenVerifier, source *http.Client, repositoryID, workflow string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.RequestURI != "/management" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		auth := r.Header.Values("Authorization")
		if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		token, err := verifier.Verify(r.Context(), strings.TrimPrefix(auth[0], "Bearer "))
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var claims workflowClaims
		if token.Claims(&claims) != nil || !claims.permits(repositoryID, workflow) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "http://localhost/management", nil)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		resp, err := source.Do(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		var status struct {
			Identity string `json:"identity"`
		}
		if resp.StatusCode != http.StatusOK ||
			json.NewDecoder(io.LimitReader(resp.Body, 256)).Decode(&status) != nil ||
			!policy.ValidDigest(status.Identity) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(status)
	})
}
