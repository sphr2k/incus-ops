package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/instancedns"
)

func runDNS(args []string, out, stderr io.Writer) int {
	var git gitsource.Config
	var dns instancedns.Config
	flags := flag.NewFlagSet("incus-ops dns sync", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&git.URL, "url", "", "HTTPS GitOps repository URL")
	flags.StringVar(&git.Ref, "ref", "", "Full Git ref or pinned revision")
	flags.StringVar(&git.Path, "path", ".", "Manifest root relative to the repository")
	flags.StringVar(&git.Project, "project", "", "Default or expected Incus project")
	flags.StringVar(&git.TokenFile, "token-file", "", "Read-only Git token file")
	flags.StringVar(&git.CAFile, "ca-file", "", "Git server CA bundle")
	flags.StringVar(&dns.Zone, "zone", "", "Allowed Cloudflare DNS zone")
	flags.StringVar(&dns.Target, "target", "", "Shared ingress IP address or DNS name")
	flags.StringVar(&dns.Owner, "owner", "", "Stable identifier for this DNS writer")
	zoneID := flags.String("zone-id", "", "Cloudflare zone ID")
	tokenFile := flags.String("dns-token-file", "", "Private file containing the zone-scoped Cloudflare token")
	apply := flags.Bool("apply", false, "Apply changes instead of reporting the plan")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || git.URL == "" || git.Ref == "" || git.Project == "" || dns.Zone == "" || dns.Target == "" || dns.Owner == "" {
		_, _ = fmt.Fprintln(stderr, "expected Git URL, ref and Incus project, DNS zone and ingress target, and a stable DNS owner")
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if err := syncDNS(ctx, out, git, dns, *zoneID, *tokenFile, *apply); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func syncDNS(ctx context.Context, out io.Writer, git gitsource.Config, dns instancedns.Config, zoneID, tokenFile string, apply bool) error {
	token, err := readDNSToken(tokenFile)
	if err != nil {
		return err
	}
	cf, err := instancedns.NewCloudflare(zoneID, token)
	if err != nil {
		return err
	}
	source, err := gitsource.New(ctx, git)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	result, err := source.Poll(ctx)
	if err != nil {
		return err
	}
	if !result.Fresh {
		return errors.New("DNS sync requires a verified Git snapshot")
	}
	set, err := result.Snapshot.Manifests()
	if err != nil {
		return err
	}
	if err := cf.CheckZone(ctx, dns.Zone); err != nil {
		return err
	}
	changes, err := instancedns.Sync(ctx, dns, set, cf, apply)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		Revision string               `json:"revision"`
		Applied  bool                 `json:"applied"`
		Records  []instancedns.Change `json:"records"`
	}{result.Snapshot.Revision, apply, changes})
}

func readDNSToken(name string) (string, error) {
	const limit = 4096
	unreadable := errors.New("expected an absolute, private Cloudflare DNS token file")
	if !filepath.IsAbs(name) {
		return "", unreadable
	}
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return "", unreadable
	}
	file, err := os.Open(name)
	if err != nil {
		return "", unreadable
	}
	defer func() { _ = file.Close() }()
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) || actual.Mode().Perm()&0077 != 0 {
		return "", unreadable
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	token := strings.TrimSpace(string(data))
	clear(data)
	if err != nil || len(data) > limit || token == "" || strings.ContainsFunc(token, func(r rune) bool { return r < '!' || r > '~' }) {
		return "", unreadable
	}
	return token, nil
}
