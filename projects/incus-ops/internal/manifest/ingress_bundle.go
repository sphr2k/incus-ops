package manifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

type ingressBundle struct {
	pendingAssets bool
	mappings      map[MetadataKey]bool
	native        []nativeObject
	ingresses     []Ingress
}

type ingressBundleKey struct {
	config MetadataKey
	target string
}

type ingressPolicyKey struct {
	ingress MetadataKey
	policy  string
}

func (set Set) compileIngressBundles(mapped map[MetadataKey][]ForeignDocument, allowUnboundAssets bool, networks map[MetadataKey][]IngressNetworkRequirement) ([]Configuration, error) {
	if len(set.Ingresses) == 0 {
		for _, config := range set.Configurations {
			if err := walkTreeEntries(config.Spec, func(entry TreeEntry) error {
				if entry.IngressPolicyRef != nil {
					return errors.New("ingressPolicyRef requires a declared Ingress")
				}
				return nil
			}); err != nil {
				return nil, invalidDeclaration(ConfigurationKind, config.Metadata, err)
			}
		}
		return set.Configurations, nil
	}
	mappings := make(map[MetadataKey]ManifestMappingSpec, len(set.ManifestMappings))
	for _, mapping := range set.ManifestMappings {
		mappings[MetadataKey{mapping.Metadata.Project, mapping.Metadata.Name}] = mapping.Spec
	}
	// The browser uses the same cookie scope across listener ports and gateways.
	oidcHosts := make(map[string]bool)
	for _, ingress := range set.Ingresses {
		if http := ingress.Spec.HTTP; http != nil {
			for _, profile := range http.AuthProfiles {
				if profile.OIDC != nil {
					oidcHosts[http.Hostname] = true
				}
			}
		}
	}

	// Locate the outer Configuration tree for each existing mapping. References
	// are already checked to occur once by validateManifestMappings.
	locations := make(map[MetadataKey]ingressBundleKey)
	bundles := make(map[ingressBundleKey]*ingressBundle)
	for _, config := range set.Configurations {
		project := config.Metadata.Project
		for target, file := range config.Spec.Files {
			key := ingressBundleKey{MetadataKey{project, config.Metadata.Name}, target}
			bundle := &ingressBundle{mappings: make(map[MetadataKey]bool)}
			bundles[key] = bundle
			for _, entry := range file.Tree {
				visitIngressTree(entry, func(entry TreeEntry) {
					if allowUnboundAssets && entry.ValueFrom != nil && entry.ValueFrom.GitPath != "" {
						_, bound := set.Assets[entry.ValueFrom.GitPath]
						bundle.pendingAssets = bundle.pendingAssets || !bound
					}
					if entry.ManifestMappingRef != nil {
						mapping := MetadataKey{project, entry.ManifestMappingRef.Name}
						locations[mapping] = key
						bundle.mappings[mapping] = true
					}
				})
			}
		}
	}
	compiled := make(map[MetadataKey]compiledIngress, len(set.Ingresses))
	for _, ingress := range set.Ingresses {
		if _, exists := compiled[ingress.id()]; exists || ManagementName(ingress.Metadata.Name) {
			return nil, errors.New("duplicate or reserved Ingress identity")
		}
		if _, exists := mappings[ingress.mapping()]; !exists {
			return nil, ingress.error(errors.New("manifestMappingRef must select a same-project ManifestMapping"))
		}
		key, ok := locations[ingress.mapping()]
		if !ok {
			return nil, ingress.error(errors.New("Ingress requires a ManifestMapping projected into a Configuration tree"))
		}
		ingress, backends, err := set.bindIngressInstances(ingress, key.config, networks)
		if err != nil {
			return nil, ingress.error(err)
		}
		isolateCookies := ingress.Spec.HTTP != nil && oidcHosts[ingress.Spec.HTTP.Hostname]
		output, err := ingress.compile(isolateCookies)
		if err != nil {
			return nil, ingress.error(err)
		}
		output.docs = append(output.docs, backends...)
		compiled[ingress.id()] = output
		bundles[key].ingresses = append(bundles[key].ingresses, ingress)
		for _, obj := range output.docs {
			for key, mapping := range mappings {
				if mapping.matches(obj.doc) != (key == ingress.mapping()) {
					return nil, ingress.error(errors.New("generated document must match only the selected ManifestMapping"))
				}
			}
			if !validFileContent(string(obj.doc.Content)) {
				return nil, ingress.error(errors.New("generated native document exceeds file limits"))
			}
		}
	}

	configs := slices.Clone(set.Configurations)
	projected := make(map[ingressPolicyKey]bool)
	for i, config := range configs {
		filesCloned := false
		for _, target := range slices.Sorted(maps.Keys(config.Spec.Files)) {
			file := config.Spec.Files[target]
			key := ingressBundleKey{MetadataKey{config.Metadata.Project, config.Metadata.Name}, target}
			bundle := bundles[key]
			if len(bundle.ingresses) > 0 {
				for mapping := range bundle.mappings {
					for _, doc := range mapped[mapping] {
						native, err := readIngressNative(doc.Content)
						if err != nil {
							return nil, err
						}
						bundle.native = append(bundle.native, native...)
					}
				}
			}
			tree, err := set.bindIngressTree(file.Tree, key, bundle, compiled, projected)
			if err != nil {
				return nil, err
			}
			if len(bundle.ingresses) == 0 {
				continue
			}
			// A Git file or directory can supply infrastructure or conflicting
			// attachments. BindAssets repeats the full check with those inputs.
			if !bundle.pendingAssets {
				if err := bundle.check(compiled); err != nil {
					return nil, err
				}
			}
			for _, ingress := range bundle.ingresses {
				for name := range compiled[ingress.id()].private {
					if !projected[ingressPolicyKey{ingress.id(), name}] {
						return nil, ingress.error(errors.New("private policy requires an ingressPolicyRef in the same Configuration tree"))
					}
				}
			}
			if tree != nil {
				if !filesCloned {
					// Clone before binding projections so snapshots retain their typed references.
					configs[i].Spec.Files = maps.Clone(configs[i].Spec.Files)
					filesCloned = true
				}
				file.Tree = tree
				configs[i].Spec.Files[target] = file
			}
		}
	}
	for _, ingress := range set.Ingresses {
		key := ingress.mapping()
		for _, obj := range compiled[ingress.id()].docs {
			mapped[key] = append(mapped[key], obj.doc)
		}
		sortMappedDocuments(mapped[key])
	}
	return configs, nil
}

func visitIngressTree(entry TreeEntry, visit func(TreeEntry)) {
	visit(entry)
	for _, child := range entry.Tree {
		visitIngressTree(child, visit)
	}
}

func (set Set) bindIngressTree(tree map[string]TreeEntry, key ingressBundleKey, bundle *ingressBundle,
	compiled map[MetadataKey]compiledIngress, projected map[ingressPolicyKey]bool) (map[string]TreeEntry, error) {
	var out map[string]TreeEntry
	for _, name := range slices.Sorted(maps.Keys(tree)) {
		entry := tree[name]
		switch {
		case entry.Tree != nil:
			children, err := set.bindIngressTree(entry.Tree, key, bundle, compiled, projected)
			if err != nil {
				return nil, err
			}
			if children == nil {
				continue
			}
			entry.Tree = children
		case entry.IngressPolicyRef != nil:
			ref := entry.IngressPolicyRef
			id := MetadataKey{key.config.Project, ref.Name}
			projection := ingressPolicyKey{id, ref.Policy}
			if !slices.ContainsFunc(bundle.ingresses, func(ingress Ingress) bool { return ingress.id() == id }) {
				return nil, errors.New("ingressPolicyRef must use a same-project Ingress mapped in the same Configuration tree")
			}
			obj, ok := compiled[id].private[ref.Policy]
			if !ok || projected[projection] {
				return nil, errors.New("ingressPolicyRef must project a private policy exactly once")
			}
			projected[projection] = true
			// A JSON document is valid YAML. Use the existing structured leaf
			// compiler so authorization and materialization stay on the broker path.
			raw, err := json.Marshal(nativeTemplate(obj))
			if err != nil || validateStructuredDoc(raw) != nil {
				return nil, errors.New("invalid generated Ingress policy template")
			}
			entry = TreeEntry{YAML: raw}
		default:
			if len(bundle.ingresses) > 0 {
				if err := set.addIngressLeafDocuments(bundle, entry); err != nil {
					return nil, err
				}
			}
			continue
		}
		if out == nil {
			out = maps.Clone(tree)
		}
		out[name] = entry
	}
	return out, nil
}

func nativeTemplate(obj nativeObject) map[string]any {
	metadata := map[string]any{"name": obj.doc.Name, "namespace": obj.doc.Namespace}
	if len(obj.doc.Labels) > 0 {
		metadata["labels"] = obj.doc.Labels
	}
	return map[string]any{
		"apiVersion": obj.doc.APIVersion,
		"kind":       obj.doc.Kind,
		"metadata":   metadata,
		"spec":       obj.spec,
	}
}

func (set Set) addIngressLeafDocuments(bundle *ingressBundle, entry TreeEntry) error {
	var contents [][]byte
	switch {
	case entry.Value != nil:
		contents = append(contents, []byte(*entry.Value))
	case len(entry.YAML) > 0:
		contents = append(contents, entry.YAML)
	case len(entry.JSON) > 0:
		contents = append(contents, entry.JSON)
	case entry.ValueFrom != nil && entry.ValueFrom.GitPath != "":
		asset, ok := set.Assets[entry.ValueFrom.GitPath]
		if !ok && !bundle.pendingAssets {
			return errors.New("Ingress Configuration tree requires bound Git assets")
		}
		if asset.IsDir {
			for _, name := range slices.Sorted(maps.Keys(asset.Files)) {
				contents = append(contents, asset.Files[name])
			}
		} else {
			contents = append(contents, asset.Data)
		}
	}
	for _, content := range contents {
		docs, err := readIngressNative(content)
		if err != nil {
			return err
		}
		bundle.native = append(bundle.native, docs...)
	}
	return nil
}

func readIngressNative(content []byte) ([]nativeObject, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	var docs []nativeObject
	for {
		var root map[string]any
		if err := decoder.Decode(&root); err != nil {
			if errors.Is(err, io.EOF) {
				return docs, nil
			}
			// This file is in the Gateway's tree. Treat malformed input as
			// unknown ownership instead of missing a conflicting attachment.
			return nil, errors.New("cannot inspect native document in Ingress Configuration tree")
		}
		version, _ := root["apiVersion"].(string)
		group, _, _ := splitAPIVersion(version)
		if group != gatewayGroup && group != envoyGroup {
			continue
		}
		doc, err := extractForeignDocument(root)
		if err != nil {
			return nil, err
		}
		if doc.Name == "" {
			return nil, errors.New("native document in Ingress Configuration tree requires metadata.name")
		}
		spec, _ := root["spec"].(map[string]any)
		docs = append(docs, nativeObject{doc: doc, spec: spec})
	}
}

func (bundle ingressBundle) check(compiled map[MetadataKey]compiledIngress) error {
	identities := make(map[ForeignIdentity]nativeObject)
	add := func(obj nativeObject) error {
		id, err := obj.doc.Identity()
		if err != nil {
			return err
		}
		id.Namespace = nativeNamespace(id.Namespace)
		if _, found := identities[id]; found {
			return fmt.Errorf("duplicate native %s identity in Ingress Configuration tree", id.Kind)
		}
		identities[id] = obj
		return nil
	}
	for _, doc := range bundle.native {
		if err := add(doc); err != nil {
			return err
		}
	}
	// Resolve references against all generated backends before checking routes.
	for _, ingress := range bundle.ingresses {
		for _, obj := range compiled[ingress.id()].docs {
			if obj.doc.Kind == "Backend" {
				if err := add(obj); err != nil {
					return ingress.error(err)
				}
			}
		}
	}
	type claim struct {
		listener IngressListenerRef
		host     string
	}
	claims := make(map[claim]bool)
	referenced := make(map[ForeignIdentity]bool)
	for _, ingress := range bundle.ingresses {
		ref := ingress.Spec.ListenerRef
		kind, protocol, hostname := ingress.Spec.routeScope()
		key := claim{ref, hostname}
		if claims[key] {
			return ingress.error(errors.New("duplicate Ingress hostname and listener claim"))
		}
		claims[key] = true
		gateway := identities[ForeignIdentity{gatewayGroup, "Gateway", ref.Namespace, ref.Name}]
		listener, err := findIngressListener(gateway, ref, kind, protocol, hostname)
		if err != nil {
			return ingress.error(err)
		}
		if err := ingress.checkNativeRoutes(bundle.native, listener, kind, hostname); err != nil {
			return ingress.error(err)
		}
		output := compiled[ingress.id()]
		if err := ingress.checkNativeAttachments(bundle.native, listener, gateway, output.policyRefs); err != nil {
			return ingress.error(err)
		}
		if err := ingress.checkSecurityPolicyRefs(identities, output.policyRefs, referenced); err != nil {
			return ingress.error(err)
		}
		if err := ingress.checkBackendDestinations(identities); err != nil {
			return ingress.error(err)
		}
		for _, obj := range output.docs {
			if obj.doc.Kind == "Backend" {
				continue
			}
			if err := add(obj); err != nil {
				return ingress.error(err)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(output.private)) {
			if err := add(output.private[name]); err != nil {
				return ingress.error(err)
			}
		}
	}
	return nil
}

func nativeNamespace(namespace string) string {
	return defaultString(namespace, "default")
}

func nativeMaps(value any) []map[string]any {
	switch list := value.(type) {
	case []map[string]any:
		return list
	case []any:
		result := make([]map[string]any, 0, len(list))
		for _, item := range list {
			if obj, ok := item.(map[string]any); ok {
				result = append(result, obj)
			}
		}
		return result
	default:
		return nil
	}
}

func nativePort(value any) int {
	port, _ := value.(int)
	return port
}

func nativeString(node map[string]any, key string) string {
	value, _ := node[key].(string)
	return value
}

func hostMatches(pattern, host string) bool {
	if pattern == "" || pattern == host {
		return true
	}
	suffix, wildcard := strings.CutPrefix(pattern, "*")
	return wildcard && strings.HasPrefix(suffix, ".") && strings.HasSuffix(host, suffix)
}

func findIngressListener(gateway nativeObject, ref IngressListenerRef, kind, protocol, host string) (map[string]any, error) {
	var selected map[string]any
	for _, listener := range nativeMaps(gateway.spec["listeners"]) {
		if listener["name"] != ref.SectionName {
			continue
		}
		if selected != nil {
			return nil, errors.New("multiple native listeners match the Ingress listenerRef")
		}
		selected = listener
	}
	compatible := selected["protocol"] == protocol ||
		(protocol == "HTTP" && selected["protocol"] == "HTTPS")
	if selected == nil || !compatible {
		return nil, errors.New("Ingress requires an existing Gateway listener with a compatible protocol in the same Configuration tree")
	}
	if protocol == "TLS" {
		tls, _ := selected["tls"].(map[string]any)
		if tls["mode"] != "Passthrough" {
			return nil, errors.New("Ingress TLS requires explicit Passthrough mode on the Gateway listener")
		}
	}
	if host != "" && !hostMatches(nativeString(selected, "hostname"), host) {
		return nil, errors.New("Ingress hostname does not match the Gateway listener")
	}
	allowed, _ := selected["allowedRoutes"].(map[string]any)
	if kinds := nativeMaps(allowed["kinds"]); len(kinds) > 0 && !slices.ContainsFunc(kinds, func(allowed map[string]any) bool {
		return allowed["kind"] == kind && defaultString(nativeString(allowed, "group"), gatewayGroup) == gatewayGroup
	}) {
		return nil, errors.New("listener does not allow the generated route kind")
	}
	return selected, nil
}

func (ing Ingress) checkNativeRoutes(docs []nativeObject, listener map[string]any, kind, host string) error {
	for _, doc := range docs {
		id, _ := doc.doc.Identity()
		if id.Group == gatewayGroup && (id.Kind == kind || (kind == "HTTPRoute" && id.Kind == "GRPCRoute")) &&
			routeClaimsHost(doc, ing.Spec.ListenerRef, nativePort(listener["port"]), host) {
			return errors.New("Ingress traffic claims overlap an authored native route")
		}
	}
	return nil
}

func (ing Ingress) checkNativeAttachments(docs []nativeObject, listener map[string]any, gatewayDoc nativeObject, policyRefs map[string]string) error {
	http := ing.Spec.HTTP
	if http == nil {
		return nil
	}
	forwarding, mtls := false, false
	for _, profile := range http.AuthProfiles {
		mtls = mtls || profile.MTLS != nil
		if (profile.OIDC != nil || profile.MTLS != nil) && listener["protocol"] != "HTTPS" {
			return errors.New("Ingress OIDC and mTLS require an HTTPS listener")
		}
		forwarding = forwarding || (profile.OIDC != nil && len(profile.OIDC.ForwardTo) > 0)
	}

	hasClientCA := false
	for _, doc := range docs {
		id, _ := doc.doc.Identity()
		if id.Group != envoyGroup {
			continue
		}
		gateway, route := ing.policyTargets(doc, gatewayDoc.doc.Labels)
		switch id.Kind {
		case "SecurityPolicy":
			if (gateway || route) && (nativeNamespace(doc.doc.Namespace) != ing.Spec.ListenerRef.Namespace ||
				!slices.Contains(slices.Collect(maps.Values(policyRefs)), id.Name)) {
				return errors.New("native SecurityPolicy conflicts with an Ingress auth binding")
			}
		case "ClientTrafficPolicy":
			tls, _ := doc.spec["tls"].(map[string]any)
			validation, _ := tls["clientValidation"].(map[string]any)
			hasClientCA = hasClientCA || (ing.targetsGatewayDirectly(doc) && len(nativeMaps(validation["caCertificateRefs"])) > 0)
		case "EnvoyExtensionPolicy", "EnvoyPatchPolicy":
			if forwarding && (gateway || route) {
				return errors.New("Ingress token forwarding cannot prove destinations through a native Envoy extension policy")
			}
		case "BackendTrafficPolicy":
			if route {
				for name, spec := range http.Routes {
					if spec.RequestTimeout != "" && ing.policyTargetsRoute(doc, name) {
						return errors.New("native BackendTrafficPolicy conflicts with an Ingress timeout binding")
					}
				}
			}
		}
	}
	if mtls && !hasClientCA {
		return errors.New("Ingress mTLS requires a ClientTrafficPolicy with a trusted CA on its Gateway listener")
	}
	return nil
}

// checkSecurityPolicyRefs proves that each referenced native SecurityPolicy
// exists, is referenced once, and targets exactly the routes selecting its
// profile. OIDC stays a built-in profile because the Ingress must isolate the
// host's session cookie and prove token destinations.
func (ing Ingress) checkSecurityPolicyRefs(identities map[ForeignIdentity]nativeObject, refs map[string]string, used map[ForeignIdentity]bool) error {
	for _, profile := range slices.Sorted(maps.Keys(refs)) {
		id := ForeignIdentity{envoyGroup, "SecurityPolicy", ing.Spec.ListenerRef.Namespace, refs[profile]}
		policy, found := identities[id]
		if !found {
			return errors.New("Ingress securityPolicyRef must select a native SecurityPolicy in the Gateway namespace")
		}
		if used[id] {
			return errors.New("native SecurityPolicy is referenced by more than one Ingress profile")
		}
		used[id] = true
		if _, selected := policy.spec["targetSelectors"]; selected {
			return errors.New("referenced SecurityPolicy must use explicit targetRefs, not targetSelectors")
		}
		if _, oidc := policy.spec["oidc"]; oidc {
			return errors.New("referenced SecurityPolicy cannot use oidc; select the built-in oidc profile")
		}
		want := make(map[string]bool)
		for route, spec := range ing.Spec.HTTP.Routes {
			if spec.Auth == profile {
				want[route] = true
			}
		}
		got := make(map[string]bool)
		for _, target := range nativePolicyTargets(policy) {
			name, _ := target["name"].(string)
			if target["group"] != gatewayGroup || target["kind"] != "HTTPRoute" || !want[name] || got[name] {
				return errors.New("referenced SecurityPolicy must target exactly the routes selecting its profile")
			}
			got[name] = true
		}
		if len(got) != len(want) {
			return errors.New("referenced SecurityPolicy must target exactly the routes selecting its profile")
		}
	}
	return nil
}

func routeClaimsHost(doc nativeObject, listener IngressListenerRef, port int, host string) bool {
	parents := nativeMaps(doc.spec["parentRefs"])
	for _, parent := range parents {
		if defaultString(nativeString(parent, "group"), gatewayGroup) != gatewayGroup ||
			defaultString(nativeString(parent, "kind"), "Gateway") != "Gateway" ||
			parent["name"] != listener.Name ||
			defaultString(nativeString(parent, "namespace"), nativeNamespace(doc.doc.Namespace)) != listener.Namespace {
			continue
		}
		if section := nativeString(parent, "sectionName"); section != "" && section != listener.SectionName {
			continue
		}
		if selectedPort, ok := parent["port"]; ok && nativePort(selectedPort) != port {
			continue
		}
		hosts, _ := doc.spec["hostnames"].([]any)
		if host == "" || len(hosts) == 0 {
			return true
		}
		for _, rawHost := range hosts {
			if hostname, ok := rawHost.(string); !ok || hostMatches(hostname, host) {
				return true
			}
		}
	}
	return false
}

func (ing Ingress) targetsGatewayDirectly(doc nativeObject) bool {
	ref := ing.Spec.ListenerRef
	if nativeNamespace(doc.doc.Namespace) != ref.Namespace {
		return false
	}
	for _, target := range nativePolicyTargets(doc) {
		section := nativeString(target, "sectionName")
		if target["kind"] == "Gateway" && target["name"] == ref.Name &&
			(section == "" || section == ref.SectionName) {
			return true
		}
	}
	return false
}

func (ing Ingress) policyTargets(doc nativeObject, labels map[string]string) (gateway, route bool) {
	gateway = ing.targetsGatewayDirectly(doc) || ing.policySelects(doc, "Gateway", labels)
	for name := range ing.Spec.HTTP.Routes {
		route = route || ing.policyTargetsRoute(doc, name)
	}
	return gateway, route
}

func (ing Ingress) policySelects(doc nativeObject, kind string, labels map[string]string) bool {
	for _, selector := range nativeMaps(doc.spec["targetSelectors"]) {
		if selector["kind"] != kind {
			continue
		}
		namespaces, _ := selector["namespaces"].(map[string]any)
		if defaultString(nativeString(namespaces, "from"), "Same") == "Same" &&
			nativeNamespace(doc.doc.Namespace) != ing.Spec.ListenerRef.Namespace {
			continue
		}
		matchLabels, _ := selector["matchLabels"].(map[string]any)
		matches := true
		for key, value := range matchLabels {
			label, exists := labels[key]
			if !exists || value != label {
				matches = false
				break
			}
		}
		for _, expr := range nativeMaps(selector["matchExpressions"]) {
			label, exists := labels[nativeString(expr, "key")]
			values, _ := expr["values"].([]any)
			switch expr["operator"] {
			case "In":
				matches = matches && exists && slices.Contains(values, any(label))
			case "NotIn":
				matches = matches && (!exists || !slices.Contains(values, any(label)))
			case "Exists":
				matches = matches && exists
			case "DoesNotExist":
				matches = matches && !exists
			}
		}
		if matches {
			return true
		}
	}
	return false
}

func nativePolicyTargets(doc nativeObject) []map[string]any {
	targets := nativeMaps(doc.spec["targetRefs"])
	if target, ok := doc.spec["targetRef"].(map[string]any); ok {
		targets = append(targets, target)
	}
	return targets
}

func (ing Ingress) policyTargetsRoute(doc nativeObject, name string) bool {
	if nativeNamespace(doc.doc.Namespace) == ing.Spec.ListenerRef.Namespace {
		for _, ref := range nativePolicyTargets(doc) {
			if ref["kind"] == "HTTPRoute" && ref["name"] == name {
				return true
			}
		}
	}
	return ing.policySelects(doc, "HTTPRoute", ing.Metadata.Labels)
}

func (ing Ingress) checkBackendDestinations(identities map[ForeignIdentity]nativeObject) error {
	namespace := ing.Spec.ListenerRef.Namespace
	if ing.Spec.HTTP == nil {
		ref := ing.Spec.transportBackend()
		if !qualifiedEndpointBackend(identities[ForeignIdentity{envoyGroup, "Backend", namespace, ref.Name}], ref.Port) {
			return errors.New("Ingress transport requires a standalone Envoy Backend with IP or FQDN endpoints and matching ports")
		}
		return nil
	}
	for _, route := range ing.Spec.HTTP.Routes {
		if route.BackendRef == nil {
			continue
		}
		id := ForeignIdentity{envoyGroup, "Backend", namespace, route.BackendRef.Name}
		if _, exists := identities[id]; !exists {
			return errors.New("Ingress backendRef must select a native Backend in the same Configuration tree")
		}
	}
	for _, profile := range ing.Spec.HTTP.AuthProfiles {
		if profile.OIDC == nil {
			continue
		}
		for _, binding := range profile.OIDC.ForwardTo {
			id := ForeignIdentity{envoyGroup, "Backend", namespace, binding.BackendRef.Name}
			backend := identities[id]
			if !qualifiedEndpointBackend(backend, binding.BackendRef.Port) {
				return errors.New("Ingress token forwarding requires a native Backend with fixed endpoints")
			}
		}
	}
	return nil
}

// Standalone Gateway v1.10.0 with Envoy v1.40.2 is qualified with IP
// or FQDN addresses. Dynamic resolution, socket endpoints and fallback
// destinations do not satisfy the fixed Backend contract.
func qualifiedEndpointBackend(backend nativeObject, port int) bool {
	endpoints := nativeMaps(backend.spec["endpoints"])
	if len(endpoints) == 0 || backend.spec["fallback"] == true || defaultString(nativeString(backend.spec, "type"), "Endpoints") != "Endpoints" {
		return false
	}
	for _, endpoint := range endpoints {
		keys := slices.Sorted(maps.Keys(endpoint))
		if len(keys) != 1 || (keys[0] != "ip" && keys[0] != "fqdn") {
			return false
		}
		address, _ := endpoint[keys[0]].(map[string]any)
		target := nativePort(address["port"])
		host := nativeString(address, "hostname")
		ip := net.ParseIP(nativeString(address, "address"))
		if (keys[0] == "fqdn" && !exactHostname(host)) || (keys[0] == "ip" && ip == nil) {
			return false
		}
		if target < 1 || target > 65535 || (port != 0 && target != port) {
			return false
		}
	}
	return true
}
