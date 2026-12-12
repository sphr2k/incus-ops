package manifest

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// IngressNetworkRequirement is a live prerequisite for delivering a generated
// backend on a network owned outside Git manifest admission.
type IngressNetworkRequirement struct {
	Name        string
	DNSDomain   string
	CrossMember bool
}

func (set Set) bindIngressInstances(ing Ingress, config MetadataKey, networks map[MetadataKey][]IngressNetworkRequirement) (Ingress, []nativeObject, error) {
	var docs []nativeObject
	backends := make(map[IngressInstanceRef]*IngressBackendRef)
	bind := func(ref *IngressInstanceRef, hasOtherTarget bool) (*IngressBackendRef, error) {
		if hasOtherTarget {
			return nil, errors.New("instanceRef cannot be combined with backendRef or native rules")
		}
		key := *ref
		key.DNSDomain = defaultString(ref.DNSDomain, "incus")
		if backend := backends[key]; backend != nil {
			return backend, nil
		}
		endpoint, network, err := set.ingressInstanceEndpoint(ing, config, key)
		if err != nil {
			return nil, err
		}
		name := fmt.Sprintf("%s-%s-%d", ing.Metadata.Name, key.Name, key.Port)
		if !exactHostname(name) {
			id := sha256.Sum256([]byte(name))
			name = fmt.Sprintf("instance-%x", id[:12])
		}
		doc, err := ing.native(envoyVersion, "Backend", name, map[string]any{
			"endpoints": []map[string]any{endpoint},
		})
		if err != nil {
			return nil, err
		}
		docs = append(docs, doc)
		if known := networks[config]; !slices.Contains(known, network) {
			networks[config] = append(known, network)
		}
		backend := &IngressBackendRef{Name: name, Port: key.Port}
		backends[key] = backend
		return backend, nil
	}

	// Rewrite a copy so accepted snapshots retain typed instance references.
	for _, transport := range []**IngressTransport{&ing.Spec.TCP, &ing.Spec.UDP} {
		if original := *transport; original != nil && original.InstanceRef != nil {
			backend, err := bind(original.InstanceRef, original.BackendRef != nil)
			if err != nil {
				return ing, nil, err
			}
			*transport = &IngressTransport{BackendRef: backend}
		}
	}
	if tls := ing.Spec.TLSPassthrough; tls != nil && tls.InstanceRef != nil {
		backend, err := bind(tls.InstanceRef, tls.BackendRef != nil)
		if err != nil {
			return ing, nil, err
		}
		ing.Spec.TLSPassthrough = &IngressTLS{Hostname: tls.Hostname, IngressTransport: IngressTransport{BackendRef: backend}}
	}
	if h := ing.Spec.HTTP; h != nil {
		http := *h
		http.Routes = maps.Clone(h.Routes)
		http.AuthProfiles = maps.Clone(h.AuthProfiles)
		for _, name := range slices.Sorted(maps.Keys(http.Routes)) {
			route := http.Routes[name]
			if route.InstanceRef != nil {
				backend, err := bind(route.InstanceRef, route.BackendRef != nil || len(route.Rules) != 0)
				if err != nil {
					return ing, nil, err
				}
				route.BackendRef, route.InstanceRef = backend, nil
			}
			rules, err := bindIngressRuleInstances(route.Rules, bind)
			if err != nil {
				return ing, nil, err
			}
			route.Rules = rules
			http.Routes[name] = route
		}
		for _, name := range slices.Sorted(maps.Keys(http.AuthProfiles)) {
			profile := http.AuthProfiles[name]
			if oidc := profile.OIDC; oidc != nil && oidc.InstanceRef != nil {
				backend, err := bind(oidc.InstanceRef, oidc.BackendRef != nil)
				if err != nil {
					return ing, nil, err
				}
				copy := *oidc
				copy.BackendRef, copy.InstanceRef = backend, nil
				profile.OIDC = &copy
			}
			if jwt := profile.JWT; jwt != nil && jwt.InstanceRef != nil {
				backend, err := bind(jwt.InstanceRef, jwt.BackendRef != nil)
				if err != nil {
					return ing, nil, err
				}
				copy := *jwt
				copy.BackendRef, copy.InstanceRef = backend, nil
				profile.JWT = &copy
			}
			http.AuthProfiles[name] = profile
		}
		ing.Spec.HTTP = &http
	}
	return ing, docs, nil
}

// Replace the destination fields of a rule backendRef. Preserve the native
// rule, weight, backend filters, and all other entries exactly as authored.
func bindIngressRuleInstances(rules []map[string]any, bind func(*IngressInstanceRef, bool) (*IngressBackendRef, error)) ([]map[string]any, error) {
	out := slices.Clone(rules)
	for i, rule := range rules {
		refs, ok := rule["backendRefs"].([]any)
		if !ok {
			continue
		}
		var replacement []any
		for j, item := range refs {
			fields, ok := item.(map[string]any)
			if !ok {
				continue
			}
			raw, ok := fields["instanceRef"]
			if !ok {
				continue
			}
			encoded, err := json.Marshal(raw)
			if err != nil {
				return nil, errors.New("invalid rule backend instanceRef")
			}
			var ref IngressInstanceRef
			if err := decodeStrict(encoded, &ref); err != nil {
				return nil, errors.New("invalid rule backend instanceRef")
			}
			if _, found := fields["namespace"]; found {
				return nil, errors.New("rule backend instanceRef cannot set namespace")
			}
			for _, key := range []string{"group", "kind", "name", "port"} {
				if _, found := fields[key]; found {
					return nil, errors.New("rule backend instanceRef cannot set group, kind, name or port")
				}
			}
			backend, err := bind(&ref, false)
			if err != nil {
				return nil, err
			}
			if replacement == nil {
				replacement = slices.Clone(refs)
				out[i] = maps.Clone(rule)
				out[i]["backendRefs"] = replacement
			}
			output := maps.Clone(fields)
			delete(output, "instanceRef")
			maps.Copy(output, backend.nativeRef())
			replacement[j] = output
		}
	}
	return out, nil
}

func (set Set) ingressInstanceEndpoint(ing Ingress, config MetadataKey, ref IngressInstanceRef) (map[string]any, IngressNetworkRequirement, error) {
	var network IngressNetworkRequirement
	if !exactHostname(ref.Name) || ref.Port < 1 || ref.Port > 65535 || !exactHostname(ref.DNSDomain) {
		return nil, network, errors.New("instanceRef requires a valid name, port and DNS domain")
	}
	index := slices.IndexFunc(set.Instances, func(instance Instance) bool {
		return instance.Metadata.Project == ing.Metadata.Project && instance.Metadata.Name == ref.Name
	})
	if index < 0 {
		return nil, network, fmt.Errorf("instanceRef %q must select a declared same-project Instance", ref.Name)
	}
	instance := set.Instances[index]
	if ManagementName(ref.Name) {
		return nil, network, errors.New("instanceRef cannot target a reserved management Instance")
	}
	if deployment := set.IncusOps; deployment != nil && deployment.Metadata.Project == instance.Metadata.Project {
		if ref.Name == deployment.Spec.BrokerRef.Name {
			return nil, network, errors.New("instanceRef cannot target the management broker")
		}
		if ref.Name == deployment.Spec.ReconcilerRef.Name {
			control := deployment.Spec.ControlAPI
			if ing.Spec.TLSPassthrough == nil || control == nil || control.ListenPort() != ref.Port {
				return nil, network, errors.New("instanceRef to the reconciler requires TLS passthrough to its declared control API port")
			}
		}
	}
	consumers := 0
	for _, consumer := range set.Instances {
		if consumer.Metadata.Project != config.Project || !slices.Contains(consumer.Spec.ConfigurationRefs, NamedReference{Name: config.Name}) {
			continue
		}
		consumers++
		if consumer.Spec.NetworkRef == nil || instance.Spec.NetworkRef == nil || consumer.Spec.NetworkRef.Name != instance.Spec.NetworkRef.Name {
			return nil, network, fmt.Errorf("instanceRef %q and every Gateway Configuration consumer must share a managed network", ref.Name)
		}
		network.Name = instance.Spec.NetworkRef.Name
		network.CrossMember = network.CrossMember || placementMember(consumer.Spec.Placement) != placementMember(instance.Spec.Placement)
	}
	if consumers == 0 {
		return nil, network, errors.New("instanceRef requires a Gateway Configuration consumer")
	}
	if ip := instance.Spec.IPv4Address; ip != "" {
		return map[string]any{"ip": map[string]any{"address": ip, "port": ref.Port}}, network, nil
	}
	network.DNSDomain = ref.DNSDomain
	hostname := ref.Name + "." + ref.DNSDomain
	if !exactHostname(hostname) {
		return nil, network, errors.New("instanceRef generates an invalid network hostname")
	}
	return map[string]any{"fqdn": map[string]any{"hostname": hostname, "port": ref.Port}}, network, nil
}
