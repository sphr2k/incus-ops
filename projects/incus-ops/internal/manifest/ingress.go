package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const (
	gatewayGroup   = "gateway.networking.k8s.io"
	envoyGroup     = "gateway.envoyproxy.io"
	gatewayVersion = gatewayGroup + "/v1"
	envoyVersion   = envoyGroup + "/v1alpha1"
)

type Ingress Object[IngressSpec]

type IngressSpec struct {
	ManifestMappingRef NamedReference     `json:"manifestMappingRef"`
	ListenerRef        IngressListenerRef `json:"listenerRef"`
	HTTP               *IngressHTTP       `json:"http,omitempty"`
	TCP                *IngressTransport  `json:"tcp,omitempty"`
	UDP                *IngressTransport  `json:"udp,omitempty"`
	TLSPassthrough     *IngressTLS        `json:"tlsPassthrough,omitempty"`
}

type IngressListenerRef struct {
	Namespace   string `json:"namespace"`
	Name        string `json:"name"`
	SectionName string `json:"sectionName"`
}

type IngressTransport struct {
	BackendRef  *IngressBackendRef  `json:"backendRef,omitempty"`
	InstanceRef *IngressInstanceRef `json:"instanceRef,omitempty"`
}

type IngressTLS struct {
	Hostname string `json:"hostname"`
	IngressTransport
}

type IngressHTTP struct {
	Hostname     string                        `json:"hostname"`
	Routes       map[string]IngressHTTPRoute   `json:"routes"`
	AuthProfiles map[string]IngressAuthProfile `json:"authProfiles,omitempty"`
}

type IngressHTTPRoute struct {
	Auth              string              `json:"auth"`
	BackendRef        *IngressBackendRef  `json:"backendRef,omitempty"`
	InstanceRef       *IngressInstanceRef `json:"instanceRef,omitempty"`
	Rules             []map[string]any    `json:"rules,omitempty"`
	RequestTimeout    string              `json:"requestTimeout,omitempty"`
	TimeoutPolicyName string              `json:"timeoutPolicyName,omitempty"`
}

type IngressInstanceRef struct {
	Name      string `json:"name"`
	Port      int    `json:"port"`
	DNSDomain string `json:"dnsDomain,omitempty"`
}

type IngressBackendRef struct {
	Name string `json:"name"`
	Port int    `json:"port,omitempty"`
}

type IngressAuthProfile struct {
	OIDC   *IngressOIDC   `json:"oidc,omitempty"`
	JWT    *IngressJWT    `json:"jwt,omitempty"`
	APIKey *IngressAPIKey `json:"apiKey,omitempty"`
	MTLS   *IngressMTLS   `json:"mtls,omitempty"`
	// SecurityPolicyRef delegates the profile to a native SecurityPolicy in the
	// same bundle instead of emitting one. The bundle check proves that the
	// policy targets exactly the routes selecting this profile.
	SecurityPolicyRef *IngressPolicyName `json:"securityPolicyRef,omitempty"`
}

type IngressPolicyName struct {
	Name string `json:"name"`
}

type IngressOIDC struct {
	Issuer                string                   `json:"issuer"`
	AuthorizationEndpoint string                   `json:"authorizationEndpoint"`
	TokenEndpoint         string                   `json:"tokenEndpoint"`
	ClientID              string                   `json:"clientID"`
	ClientSecretRef       NamedReference           `json:"clientSecretRef"`
	CallbackPath          string                   `json:"callbackPath,omitempty"`
	Scopes                []string                 `json:"scopes,omitempty"`
	RefreshToken          *bool                    `json:"refreshToken,omitempty"`
	SameSite              string                   `json:"sameSite,omitempty"`
	LogoutPath            string                   `json:"logoutPath,omitempty"`
	PostLogoutRedirect    string                   `json:"postLogoutRedirect,omitempty"`
	DenyRedirect          *IngressOIDCDenyRedirect `json:"denyRedirect,omitempty"`
	ForwardTo             []IngressTokenBinding    `json:"forwardTo,omitempty"`
	// BackendRef sends token requests to a local Backend instead of resolving
	// the public token endpoint. The endpoint URLs remain the provider's.
	BackendRef  *IngressBackendRef  `json:"backendRef,omitempty"`
	InstanceRef *IngressInstanceRef `json:"instanceRef,omitempty"`
}

type IngressOIDCDenyRedirect struct {
	Headers []IngressOIDCHeaderMatch `json:"headers"`
}

type IngressOIDCHeaderMatch struct {
	Name  string `json:"name"`
	Type  string `json:"type,omitempty"`
	Value string `json:"value"`
}

type IngressTokenBinding struct {
	Route      string            `json:"route"`
	BackendRef IngressBackendRef `json:"backendRef"`
}

type IngressJWT struct {
	ProviderName   string                         `json:"providerName,omitempty"`
	Issuer         string                         `json:"issuer"`
	Audiences      []string                       `json:"audiences"`
	JWKSURI        string                         `json:"jwksURI"`
	TokenHeader    string                         `json:"tokenHeader"`
	ClaimRuleName  string                         `json:"claimRuleName,omitempty"`
	RequiredClaims map[string][]IngressClaimValue `json:"requiredClaims,omitempty"`
	// BackendRef fetches the JWKS from a local Backend instead of resolving
	// the public JWKS URI.
	BackendRef  *IngressBackendRef  `json:"backendRef,omitempty"`
	InstanceRef *IngressInstanceRef `json:"instanceRef,omitempty"`
}

type IngressClaimValue struct {
	Value     *string                `json:"value,omitempty"`
	ValueFrom *IngressClaimValueFrom `json:"valueFrom,omitempty"`
}

type IngressClaimValueFrom struct {
	SecretRef DirectSecretRef `json:"secretRef"`
}

type IngressAPIKey struct {
	CredentialRefs []NamedReference `json:"credentialRefs"`
	Headers        []string         `json:"headers"`
}

type IngressMTLS struct {
	RuleName string `json:"ruleName,omitempty"`
}

type IngressPolicyReference struct {
	Name   string `json:"name"`
	Policy string `json:"policy"`
}

type nativeObject struct {
	doc  ForeignDocument
	spec map[string]any
}

type compiledIngress struct {
	docs    []nativeObject
	private map[string]nativeObject
	// policyRefs maps an auth profile to the native SecurityPolicy it references.
	policyRefs map[string]string
}

var (
	dnsLabel        = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	headerToken     = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")
	gatewayDuration = regexp.MustCompile(`^(?:[0-9]{1,5}(?:ms|h|m|s)){1,4}$`)
)

func exactHostname(name string) bool {
	if len(name) > 253 || net.ParseIP(name) != nil {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func (ing Ingress) id() MetadataKey {
	return MetadataKey{ing.Metadata.Project, ing.Metadata.Name}
}

func (ing Ingress) mapping() MetadataKey {
	return MetadataKey{ing.Metadata.Project, ing.Spec.ManifestMappingRef.Name}
}

func (ing Ingress) native(version, kind, name string, spec map[string]any) (nativeObject, error) {
	labels := make(map[string]any, len(ing.Metadata.Labels))
	for key, value := range ing.Metadata.Labels {
		labels[key] = value
	}
	doc, err := extractForeignDocument(map[string]any{
		"apiVersion": version,
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": ing.Spec.ListenerRef.Namespace, "labels": labels},
		"spec":       spec,
	})
	// Keep the underlying spec separate for bundle and credential checks.
	return nativeObject{doc: doc, spec: spec}, err
}

func (ing Ingress) compile(isolateCookies bool) (compiledIngress, error) {
	spec := ing.Spec
	ref := spec.ListenerRef
	if !validName(spec.ManifestMappingRef.Name) || !dnsLabel.MatchString(ref.Namespace) ||
		!exactHostname(ref.Name) || !dnsLabel.MatchString(ref.SectionName) {
		return compiledIngress{}, errors.New("Ingress requires a mapping and an explicit Gateway namespace, name and listener")
	}
	variants := 0
	for _, selected := range []bool{spec.HTTP != nil, spec.TCP != nil, spec.UDP != nil, spec.TLSPassthrough != nil} {
		if selected {
			variants++
		}
	}
	if variants != 1 {
		return compiledIngress{}, errors.New("Ingress requires exactly one of http, tcp, udp or tlsPassthrough")
	}
	out := compiledIngress{private: make(map[string]nativeObject), policyRefs: make(map[string]string)}
	if spec.HTTP == nil {
		obj, err := ing.compileTransport()
		if err != nil {
			return out, err
		}
		out.docs = append(out.docs, obj)
		return out, nil
	}
	http := spec.HTTP
	if !exactHostname(http.Hostname) || len(http.Routes) == 0 {
		return out, errors.New("Ingress HTTP requires an exact hostname and at least one route")
	}
	targets := make(map[string][]map[string]any)
	routeRules := make(map[string][]map[string]any)
	// Envoy enables token forwarding for the whole OIDC policy. Routes that
	// share the policy but are not granted a destination get the credential
	// removed again before proxying.
	forwarding := make(map[string]map[IngressBackendRef]bool)
	for _, name := range slices.Sorted(maps.Keys(http.AuthProfiles)) {
		profile := http.AuthProfiles[name]
		if profile.OIDC == nil || len(profile.OIDC.ForwardTo) == 0 {
			continue
		}
		for route, spec := range http.Routes {
			if spec.Auth == name {
				forwarding[route] = make(map[IngressBackendRef]bool)
			}
		}
		for _, binding := range profile.OIDC.ForwardTo {
			if granted, ok := forwarding[binding.Route]; ok {
				granted[binding.BackendRef] = true
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(http.Routes)) {
		route := http.Routes[name]
		if !exactHostname(name) || route.Auth == "" {
			return out, errors.New("Ingress routes need a valid name and explicit auth")
		}
		if route.Auth != "None" {
			if _, ok := http.AuthProfiles[route.Auth]; !ok {
				return out, errors.New("Ingress route selects an unknown auth profile")
			}
			targets[route.Auth] = append(targets[route.Auth], ingressTarget("HTTPRoute", name))
		}
		rules, err := route.nativeRules(ref.Namespace)
		if err != nil {
			return out, err
		}
		if isolateCookies {
			rules, err = stripIngressRequestHeader(rules, "Cookie", nil)
			if err != nil {
				return out, err
			}
		}
		if granted, ok := forwarding[name]; ok {
			rules, err = stripIngressRequestHeader(rules, "Authorization", func(rule map[string]any) bool {
				local, refs, err := tokenRuleDestinations(rule)
				if err != nil || local {
					return false // checkTokenDestinations rejects what it cannot prove.
				}
				return slices.ContainsFunc(refs, func(ref IngressBackendRef) bool { return !granted[ref] })
			})
			if err != nil {
				return out, err
			}
		}
		routeRules[name] = rules
		native, err := ing.native(gatewayVersion, "HTTPRoute", name, map[string]any{
			"parentRefs": []map[string]any{{"name": ref.Name, "sectionName": ref.SectionName}},
			"hostnames":  []string{http.Hostname}, "rules": rules,
		})
		if err != nil {
			return out, err
		}
		out.docs = append(out.docs, native)
		if route.RequestTimeout != "" {
			policyName := defaultString(route.TimeoutPolicyName, name+"-timeout")
			if !exactHostname(policyName) || !gatewayDuration.MatchString(route.RequestTimeout) {
				return out, errors.New("Ingress request timeout requires a valid Gateway API duration and policy name")
			}
			traffic, err := ing.native(envoyVersion, "BackendTrafficPolicy", policyName, map[string]any{
				"targetRefs": []map[string]any{ingressTarget("HTTPRoute", name)},
				"timeout":    map[string]any{"http": map[string]any{"requestTimeout": route.RequestTimeout}},
			})
			if err != nil {
				return out, err
			}
			out.docs = append(out.docs, traffic)
		} else if route.TimeoutPolicyName != "" {
			return out, errors.New("Ingress timeoutPolicyName requires requestTimeout")
		}
	}

	callbacks := make(map[string]bool)
	for _, name := range slices.Sorted(maps.Keys(http.AuthProfiles)) {
		profile := http.AuthProfiles[name]
		if !exactHostname(name) || len(targets[name]) == 0 {
			return out, errors.New("Ingress auth profiles need a valid name and a referencing route")
		}
		if ref := profile.SecurityPolicyRef; ref != nil {
			if profile.OIDC != nil || profile.JWT != nil || profile.APIKey != nil || profile.MTLS != nil ||
				!exactHostname(ref.Name) || slices.Contains(slices.Collect(maps.Values(out.policyRefs)), ref.Name) {
				return out, errors.New("Ingress securityPolicyRef excludes other profile kinds and needs a unique policy name")
			}
			out.policyRefs[name] = ref.Name
			continue
		}
		if profile.OIDC != nil {
			callback := defaultString(profile.OIDC.CallbackPath, "/oauth2/callback")
			if callbacks[callback] {
				return out, errors.New("Ingress OIDC profiles require distinct callback paths")
			}
			callbacks[callback] = true
		}
		body, private, err := profile.nativeSpec(name, http.Hostname, targets[name], routeRules)
		if err != nil {
			return out, err
		}
		native, err := ing.native(envoyVersion, "SecurityPolicy", name, body)
		if err != nil {
			return out, err
		}
		if private {
			out.private[name] = native
		} else {
			out.docs = append(out.docs, native)
		}
	}
	return out, nil
}

func (spec IngressSpec) routeScope() (kind, protocol, host string) {
	switch {
	case spec.HTTP != nil:
		return "HTTPRoute", "HTTP", spec.HTTP.Hostname
	case spec.TCP != nil:
		return "TCPRoute", "TCP", ""
	case spec.UDP != nil:
		return "UDPRoute", "UDP", ""
	default:
		return "TLSRoute", "TLS", spec.TLSPassthrough.Hostname
	}
}

func (spec IngressSpec) transportBackend() *IngressBackendRef {
	switch {
	case spec.TCP != nil:
		return spec.TCP.BackendRef
	case spec.UDP != nil:
		return spec.UDP.BackendRef
	default:
		return spec.TLSPassthrough.BackendRef
	}
}

func (ing Ingress) compileTransport() (nativeObject, error) {
	kind, protocol, host := ing.Spec.routeScope()
	backend := ing.Spec.transportBackend()
	if !exactHostname(ing.Metadata.Name) || backend == nil || !backend.valid() || (protocol == "TLS" && !exactHostname(host)) {
		return nativeObject{}, errors.New("Ingress transport requires a valid route name, backendRef and exact SNI hostname for TLS")
	}
	ref := ing.Spec.ListenerRef
	body := map[string]any{
		"parentRefs": []map[string]any{{"name": ref.Name, "sectionName": ref.SectionName}},
		"rules":      []map[string]any{{"backendRefs": []map[string]any{backend.nativeRef()}}},
	}
	if host != "" {
		body["hostnames"] = []string{host}
	}
	return ing.native(gatewayVersion, kind, ing.Metadata.Name, body)
}

func ingressTarget(kind, name string) map[string]any {
	return map[string]any{"group": gatewayGroup, "kind": kind, "name": name}
}

func (ref IngressBackendRef) valid() bool {
	return exactHostname(ref.Name) && ref.Port >= 0 && ref.Port <= 65535
}

func (ref IngressBackendRef) nativeRef() map[string]any {
	out := map[string]any{"group": envoyGroup, "kind": "Backend", "name": ref.Name}
	if ref.Port != 0 {
		out["port"] = ref.Port
	}
	return out
}

func (route IngressHTTPRoute) nativeRules(namespace string) ([]map[string]any, error) {
	if (route.BackendRef == nil) == (len(route.Rules) == 0) {
		return nil, errors.New("Ingress route requires either backendRef or nonempty native rules")
	}
	if route.BackendRef != nil {
		if !route.BackendRef.valid() {
			return nil, errors.New("invalid Ingress backendRef")
		}
		return []map[string]any{{
			"matches":     []map[string]any{{"path": map[string]any{"type": "PathPrefix", "value": "/"}}},
			"backendRefs": []any{route.BackendRef.nativeRef()},
		}}, nil
	}
	// Routing fields keep their Gateway API shape. Namespace checks also
	// cover extension references and mirrors nested in rule/backend filters.
	var checkNamespace func(any) bool
	checkNamespace = func(value any) bool {
		switch v := value.(type) {
		case map[string]any:
			for field, child := range v {
				if field == "namespace" && child != namespace || !checkNamespace(child) {
					return false
				}
			}
		case []any:
			for _, child := range v {
				if !checkNamespace(child) {
					return false
				}
			}
		}
		return true
	}
	for _, rule := range route.Rules {
		if len(rule) == 0 || !checkNamespace(rule) {
			return nil, errors.New("Ingress rules must be nonempty and use same-namespace references")
		}
	}
	return route.Rules, nil
}

// OAuth2 session cookies are scoped to the hostname. Even a route with
// auth None receives them from a logged-in browser unless the Gateway removes
// them before proxying. Envoy Gateway v1.10.0 exposes whole-header removal.
// The same mechanism removes the forwarded access token from rules whose
// destinations are not granted. selected limits the change to some rules.
func stripIngressRequestHeader(rules []map[string]any, header string, selected func(map[string]any) bool) ([]map[string]any, error) {
	out := slices.Clone(rules)
	for index, rule := range rules {
		if selected != nil && !selected(rule) {
			continue
		}
		filters := slices.Clone(nativeMaps(rule["filters"]))
		if raw, present := rule["filters"]; present {
			items, ok := raw.([]any)
			if !ok || len(items) != len(filters) {
				return nil, errors.New("invalid native filter list on an Ingress OIDC host")
			}
		}
		updated := false
		for i, filter := range filters {
			if filter["type"] != "RequestHeaderModifier" {
				continue
			}
			modifier, ok := filter["requestHeaderModifier"].(map[string]any)
			if !ok || updated {
				return nil, errors.New("invalid or duplicate request-header modifier on an Ingress OIDC host")
			}
			for _, action := range []string{"add", "set"} {
				for _, field := range nativeMaps(modifier[action]) {
					if strings.EqualFold(nativeString(field, "name"), header) {
						return nil, fmt.Errorf("Ingress OIDC host cannot add or set an upstream %s header", header)
					}
				}
			}
			remove, _ := modifier["remove"].([]any)
			if !slices.ContainsFunc(remove, func(value any) bool {
				name, _ := value.(string)
				return strings.EqualFold(name, header)
			}) {
				modifier = maps.Clone(modifier)
				modifier["remove"] = append(slices.Clone(remove), header)
				filter = maps.Clone(filter)
				filter["requestHeaderModifier"] = modifier
				filters[i] = filter
			}
			updated = true
		}
		if !updated {
			filters = append(filters, map[string]any{"type": "RequestHeaderModifier",
				"requestHeaderModifier": map[string]any{"remove": []any{header}}})
		}
		// Native rule data is also stored in the normalized source snapshot.
		// Lowering must not mutate it.
		out[index] = maps.Clone(rule)
		raw := make([]any, len(filters))
		for i, filter := range filters {
			raw[i] = filter
		}
		out[index]["filters"] = raw
	}
	return out, nil
}

func (p IngressAuthProfile) nativeSpec(name, host string, targets []map[string]any, rules map[string][]map[string]any) (map[string]any, bool, error) {
	count := 0
	for _, selected := range []bool{p.OIDC != nil, p.JWT != nil, p.APIKey != nil, p.MTLS != nil} {
		if selected {
			count++
		}
	}
	if count != 1 {
		return nil, false, errors.New("Ingress auth profile requires exactly one of oidc, jwt, apiKey or mtls")
	}
	body := map[string]any{"targetRefs": targets}
	switch {
	case p.OIDC != nil:
		oidc, err := p.OIDC.nativeSpec(host, targets, rules)
		body["oidc"] = oidc
		return body, false, err
	case p.JWT != nil:
		private, err := p.JWT.addNativeSpec(name, body)
		return body, private, err
	case p.APIKey != nil:
		if len(p.APIKey.CredentialRefs) == 0 || !validIngressHeaders(p.APIKey.Headers) {
			return nil, false, errors.New("Ingress API-key auth requires credential refs and explicit header names")
		}
		for _, ref := range p.APIKey.CredentialRefs {
			if !exactHostname(ref.Name) {
				return nil, false, errors.New("invalid Ingress API-key credential ref")
			}
		}
		body["apiKeyAuth"] = map[string]any{"credentialRefs": p.APIKey.CredentialRefs,
			"extractFrom": []map[string]any{{"headers": p.APIKey.Headers}}}
	case p.MTLS != nil:
		ruleName := defaultString(p.MTLS.RuleName, "require-verified-mtls")
		if !exactHostname(ruleName) {
			return nil, false, errors.New("invalid Ingress mTLS rule name")
		}
		body["authorization"] = ingressAllowRule(ruleName, "cel", "connection.mtls == true")
	}
	return body, false, nil
}

func ingressHTTPSURL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && parsed.Scheme == "https" && parsed.Hostname() != "" &&
		parsed.User == nil && parsed.Fragment == ""
}

func localURLPath(path string) bool {
	parsed, err := url.Parse(path)
	return err == nil && strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") &&
		parsed.EscapedPath() == path
}

func (oidc IngressOIDC) nativeSpec(host string, targets []map[string]any, rules map[string][]map[string]any) (map[string]any, error) {
	if !ingressHTTPSURL(oidc.Issuer) || !ingressHTTPSURL(oidc.AuthorizationEndpoint) || !ingressHTTPSURL(oidc.TokenEndpoint) ||
		oidc.ClientID == "" || !exactHostname(oidc.ClientSecretRef.Name) {
		return nil, errors.New("Ingress OIDC requires HTTPS issuer and endpoints, clientID and consumer Secret")
	}
	callback := defaultString(oidc.CallbackPath, "/oauth2/callback")
	if !localURLPath(callback) || (oidc.LogoutPath != "" && (!localURLPath(oidc.LogoutPath) || oidc.LogoutPath == callback)) {
		return nil, errors.New("Ingress OIDC callback and logout require distinct local URL paths")
	}
	provider := map[string]any{"issuer": oidc.Issuer, "authorizationEndpoint": oidc.AuthorizationEndpoint,
		"tokenEndpoint": oidc.TokenEndpoint}
	if oidc.BackendRef != nil {
		if !oidc.BackendRef.valid() {
			return nil, errors.New("Ingress OIDC backendRef is invalid")
		}
		provider["backendRefs"] = []any{oidc.BackendRef.nativeRef()}
	}
	body := map[string]any{
		"provider": provider,
		"clientID": oidc.ClientID, "clientSecret": oidc.ClientSecretRef, "redirectURL": "https://" + host + callback,
	}
	if len(oidc.Scopes) > 0 {
		body["scopes"] = oidc.Scopes
	}
	if oidc.RefreshToken != nil {
		body["refreshToken"] = *oidc.RefreshToken
	}
	if oidc.DenyRedirect != nil {
		if len(oidc.DenyRedirect.Headers) == 0 {
			return nil, errors.New("Ingress OIDC denyRedirect requires headers")
		}
		for _, header := range oidc.DenyRedirect.Headers {
			if !headerToken.MatchString(header.Name) || header.Value == "" {
				return nil, errors.New("invalid Ingress OIDC denyRedirect header")
			}
			switch header.Type {
			case "", "Exact", "Prefix", "Suffix":
			case "RegularExpression":
				if _, err := regexp.Compile(header.Value); err != nil {
					return nil, errors.New("invalid Ingress OIDC denyRedirect regular expression")
				}
			default:
				return nil, errors.New("invalid Ingress OIDC denyRedirect match type")
			}
		}
		body["denyRedirect"] = oidc.DenyRedirect
	}
	if oidc.SameSite != "" {
		switch oidc.SameSite {
		case "Strict", "Lax", "None":
			body["cookieConfig"] = map[string]any{"sameSite": oidc.SameSite}
		default:
			return nil, errors.New("invalid Ingress OIDC SameSite value")
		}
	}
	if oidc.LogoutPath != "" {
		body["logoutPath"] = oidc.LogoutPath
	}
	if oidc.PostLogoutRedirect != "" {
		if oidc.LogoutPath == "" || !ingressHTTPSURL(oidc.PostLogoutRedirect) {
			return nil, errors.New("Ingress OIDC post-logout redirect requires a logout path and HTTPS URI")
		}
		body["postLogoutRedirect"] = map[string]any{"uri": oidc.PostLogoutRedirect}
	}
	if len(oidc.ForwardTo) > 0 {
		if err := oidc.checkTokenDestinations(targets, rules); err != nil {
			return nil, err
		}
		body["forwardAccessToken"] = true
	}
	return body, nil
}

func (oidc IngressOIDC) checkTokenDestinations(targets []map[string]any, rules map[string][]map[string]any) error {
	destinations := make(map[IngressTokenBinding]bool)
	for _, target := range targets {
		route := target["name"].(string)
		for _, rule := range rules[route] {
			_, refs, err := tokenRuleDestinations(rule)
			if err != nil {
				return err
			}
			for _, ref := range refs {
				destinations[IngressTokenBinding{Route: route, BackendRef: ref}] = true
			}
		}
	}
	// Grants may cover a subset. Rules that reach other destinations lose the
	// forwarded token (see stripIngressRequestHeader).
	for _, binding := range oidc.ForwardTo {
		if !destinations[binding] {
			return errors.New("Ingress token forwarding grants must match the policy's route and backend destinations exactly")
		}
	}
	return nil
}

// tokenRuleDestinations lists the native Backend destinations of a rule. A
// local rule answers with a redirect and never contacts an upstream.
func tokenRuleDestinations(rule map[string]any) (local bool, refs []IngressBackendRef, err error) {
	if !tokenSafeFilters(rule, true) {
		return false, nil, errors.New("Ingress token forwarding cannot prove destinations through a route filter")
	}
	rawBackends, _ := rule["backendRefs"].([]any)
	if hasRequestRedirect(rule) {
		if len(rawBackends) != 0 {
			return false, nil, errors.New("Ingress token forwarding cannot prove destinations through a route filter")
		}
		return true, nil, nil
	}
	if len(rawBackends) == 0 {
		return false, nil, errors.New("Ingress token forwarding requires explicit native Backend destinations on every rule")
	}
	for _, value := range rawBackends {
		backend, ok := value.(map[string]any)
		if !ok || !tokenSafeFilters(backend, false) || backend["group"] != envoyGroup || backend["kind"] != "Backend" {
			return false, nil, errors.New("Ingress token forwarding requires explicit native Backend destinations")
		}
		name, _ := backend["name"].(string)
		var port int
		if value, ok := backend["port"]; ok {
			raw, _ := json.Marshal(value)
			if json.Unmarshal(raw, &port) != nil {
				return false, nil, errors.New("invalid Ingress token forwarding backend port")
			}
		}
		ref := IngressBackendRef{Name: name, Port: port}
		if !ref.valid() {
			return false, nil, errors.New("invalid Ingress token forwarding backend")
		}
		refs = append(refs, ref)
	}
	return false, refs, nil
}

func hasRequestRedirect(rule map[string]any) bool {
	filters, _ := rule["filters"].([]any)
	return slices.ContainsFunc(filters, func(value any) bool {
		filter, _ := value.(map[string]any)
		return filter["type"] == "RequestRedirect"
	})
}

func tokenSafeFilters(node map[string]any, allowRedirect bool) bool {
	raw, present := node["filters"]
	if !present {
		return true
	}
	filters, ok := raw.([]any)
	if !ok {
		return false
	}
	for _, value := range filters {
		filter, ok := value.(map[string]any)
		if !ok {
			return false
		}
		switch filter["type"] {
		case "RequestRedirect":
			if !allowRedirect {
				return false
			}
		case "RequestHeaderModifier", "ResponseHeaderModifier", "URLRewrite":
			if _, found := filter["requestMirror"]; found {
				return false
			}
			if _, found := filter["extensionRef"]; found {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func validIngressHeaders(headers []string) bool {
	if len(headers) == 0 {
		return false
	}
	names := make(map[string]bool)
	for _, header := range headers {
		name := strings.ToLower(header)
		if !headerToken.MatchString(header) || names[name] {
			return false
		}
		names[name] = true
	}
	return true
}

func ingressAllowRule(name, field string, value any) map[string]any {
	return map[string]any{"defaultAction": "Deny", "rules": []map[string]any{
		{"name": name, "action": "Allow", field: value},
	}}
}

func (jwt IngressJWT) addNativeSpec(name string, body map[string]any) (bool, error) {
	provider := defaultString(jwt.ProviderName, name)
	if !ingressHTTPSURL(jwt.Issuer) || !ingressHTTPSURL(jwt.JWKSURI) || !exactHostname(provider) ||
		len(jwt.Audiences) == 0 || !validIngressHeaders([]string{jwt.TokenHeader}) {
		return false, errors.New("Ingress JWT requires HTTPS issuer and JWKS, audiences and an explicit token header")
	}
	for _, audience := range jwt.Audiences {
		if audience == "" {
			return false, errors.New("Ingress JWT audiences must be nonempty")
		}
	}
	remote := map[string]any{"uri": jwt.JWKSURI}
	if jwt.BackendRef != nil {
		if !jwt.BackendRef.valid() {
			return false, errors.New("Ingress JWT backendRef is invalid")
		}
		remote["backendRefs"] = []any{jwt.BackendRef.nativeRef()}
	}
	body["jwt"] = map[string]any{"providers": []map[string]any{{
		"name": provider, "issuer": jwt.Issuer, "audiences": jwt.Audiences,
		"remoteJWKS":  remote,
		"extractFrom": map[string]any{"headers": []map[string]any{{"name": jwt.TokenHeader}}},
	}}}
	if len(jwt.RequiredClaims) == 0 {
		return false, nil
	}
	ruleName := defaultString(jwt.ClaimRuleName, "allow-verified-claims")
	if !exactHostname(ruleName) {
		return false, errors.New("invalid Ingress JWT claim rule name")
	}
	private := false
	var claims []map[string]any
	for _, name := range slices.Sorted(maps.Keys(jwt.RequiredClaims)) {
		var values []any
		for _, value := range jwt.RequiredClaims[name] {
			switch {
			case value.Value != nil && *value.Value != "" && value.ValueFrom == nil:
				values = append(values, *value.Value)
			case value.Value == nil && value.ValueFrom != nil && value.ValueFrom.SecretRef.valid():
				private = true
				values = append(values, map[string]any{"valueFrom": value.ValueFrom})
			default:
				return false, errors.New("Ingress JWT claim requires one nonempty literal or a valid secretRef")
			}
		}
		if strings.TrimSpace(name) == "" || len(values) == 0 {
			return false, errors.New("Ingress JWT claims require a name and at least one allowed value")
		}
		claims = append(claims, map[string]any{"name": name, "values": values})
	}
	body["authorization"] = ingressAllowRule(ruleName, "principal", map[string]any{
		"jwt": map[string]any{"provider": provider, "claims": claims},
	})
	return private, nil
}

func (ing Ingress) error(err error) error {
	return invalidDeclaration(IngressKind, ing.Metadata, fmt.Errorf("Ingress %s/%s: %w", ing.Metadata.Project, ing.Metadata.Name, err))
}
