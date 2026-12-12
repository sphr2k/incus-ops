package manifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// ManifestMapping selects foreign (non-Incus-Ops) documents for Configuration files and trees.
type ManifestMapping = Object[ManifestMappingSpec]

// ManifestMappingSpec declares nonempty match rules. Rules OR; fields within a rule AND.
type ManifestMappingSpec struct {
	Match []ManifestMatchRule `json:"match"`
}

// ManifestMatchRule matches one exact apiVersion with optional kind and label filters.
type ManifestMatchRule struct {
	APIVersion  string            `json:"apiVersion"`
	Kinds       []string          `json:"kinds,omitempty"`
	MatchLabels map[string]string `json:"matchLabels,omitempty"`
}

// ForeignDocument is one rendered non-Incus-Ops YAML object admitted for mapping.
type ForeignDocument struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Name       string            `json:"name"`
	Namespace  string            `json:"namespace,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Content    []byte            `json:"content"`
}

// ForeignIdentity identifies a mapped document without apiVersion (group/kind/ns/name).
type ForeignIdentity struct {
	Group     string
	Kind      string
	Namespace string
	Name      string
}

func (doc ForeignDocument) Identity() (ForeignIdentity, error) {
	group, _, err := splitAPIVersion(doc.APIVersion)
	if err != nil {
		return ForeignIdentity{}, err
	}
	return ForeignIdentity{Group: group, Kind: doc.Kind, Namespace: doc.Namespace, Name: doc.Name}, nil
}

func isIncusOpsAPIVersion(version string) bool {
	return strings.HasPrefix(version, "incus-ops.io/")
}

func splitAPIVersion(version string) (group, ver string, err error) {
	if version == "" || strings.ContainsAny(version, " \t\r\n") {
		return "", "", errors.New("invalid apiVersion")
	}
	if !strings.Contains(version, "/") {
		return "", version, nil
	}
	group, ver, ok := strings.Cut(version, "/")
	if !ok || group == "" || ver == "" || strings.Contains(ver, "/") {
		return "", "", errors.New("invalid apiVersion")
	}
	return group, ver, nil
}

func (spec *ManifestMappingSpec) normalize() error {
	if len(spec.Match) == 0 {
		return errors.New("manifestMapping requires a nonempty match list")
	}
	for i := range spec.Match {
		if err := spec.Match[i].normalize(); err != nil {
			return err
		}
	}
	return nil
}

func (rule *ManifestMatchRule) normalize() error {
	if rule.APIVersion == "" {
		return errors.New("match rule requires apiVersion")
	}
	group, _, err := splitAPIVersion(rule.APIVersion)
	if err != nil {
		return errors.New("match rule requires a valid apiVersion")
	}
	if len(rule.Kinds) == 0 {
		if group == "" {
			return errors.New("ungrouped apiVersion requires a nonempty kinds allowlist")
		}
	} else {
		seen := make(map[string]bool, len(rule.Kinds))
		for _, kind := range rule.Kinds {
			if kind == "" || kind == "Secret" || seen[kind] {
				return errors.New("match kinds must be a nonempty unique allowlist without Secret")
			}
			seen[kind] = true
		}
	}
	if rule.MatchLabels != nil {
		if len(rule.MatchLabels) == 0 {
			return errors.New("matchLabels must be nonempty when set")
		}
		for key, value := range rule.MatchLabels {
			if key == "" || value == "" {
				return errors.New("matchLabels require nonempty keys and values")
			}
		}
	}
	return nil
}

func extractForeignDocument(value any) (ForeignDocument, error) {
	root, ok := value.(map[string]any)
	if !ok {
		return ForeignDocument{}, errors.New("expected a manifest object")
	}
	apiVersion, err := requiredString(root, "apiVersion")
	if err != nil {
		return ForeignDocument{}, err
	}
	kind, err := requiredString(root, "kind")
	if err != nil {
		return ForeignDocument{}, err
	}
	if apiVersion == "v1" && kind == "Secret" {
		return ForeignDocument{}, errors.New("authored core Secret documents are rejected on the mapping path")
	}
	var meta map[string]any
	if raw, present := root["metadata"]; present {
		meta, ok = raw.(map[string]any)
		if !ok {
			return ForeignDocument{}, errors.New("foreign document metadata must be an object")
		}
	}
	var name string
	if _, present := meta["name"]; present {
		name, err = requiredString(meta, "name")
		if err != nil || !validName(name) {
			return ForeignDocument{}, errors.New("foreign document requires a valid metadata.name")
		}
	}
	var namespace string
	if rawNS, present := meta["namespace"]; present {
		ns, ok := rawNS.(string)
		if !ok || (ns != "" && !validName(ns)) {
			return ForeignDocument{}, errors.New("foreign document namespace must be a valid string")
		}
		namespace = ns
	}
	labels, err := literalStringMap(meta["labels"])
	if err != nil {
		return ForeignDocument{}, err
	}
	if _, _, err := splitAPIVersion(apiVersion); err != nil {
		return ForeignDocument{}, errors.New("foreign document requires a valid apiVersion")
	}
	if kind == "" {
		return ForeignDocument{}, errors.New("foreign document requires kind")
	}
	// Normalize through JSON so YAML scalar kinds match the deterministic encoder.
	encoded, err := json.Marshal(value)
	if err != nil {
		return ForeignDocument{}, errors.New("foreign document must be JSON-representable")
	}
	var normalized any
	if err := json.Unmarshal(encoded, &normalized); err != nil {
		return ForeignDocument{}, errors.New("foreign document must be JSON-representable")
	}
	content, err := policy.MarshalDeterministicYAML(normalized)
	if err != nil {
		return ForeignDocument{}, errors.New("unable to canonicalize foreign document")
	}
	return ForeignDocument{
		APIVersion: apiVersion,
		Kind:       kind,
		Name:       name,
		Namespace:  namespace,
		Labels:     labels,
		Content:    content,
	}, nil
}

func requiredString(obj map[string]any, key string) (string, error) {
	raw, ok := obj[key]
	if !ok {
		return "", fmt.Errorf("missing %s", key)
	}
	value, ok := raw.(string)
	if !ok || value == "" {
		return "", fmt.Errorf("%s must be a nonempty string", key)
	}
	return value, nil
}

func literalStringMap(raw any) (map[string]string, error) {
	if raw == nil {
		return nil, nil
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("labels must be a string map")
	}
	if len(obj) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(obj))
	for key, value := range obj {
		text, ok := value.(string)
		if !ok {
			return nil, errors.New("labels must use literal string values")
		}
		out[key] = text
	}
	return out, nil
}

func (rule ManifestMatchRule) matches(doc ForeignDocument) bool {
	if doc.APIVersion != rule.APIVersion {
		return false
	}
	if len(rule.Kinds) > 0 && !slices.Contains(rule.Kinds, doc.Kind) {
		return false
	}
	for key, want := range rule.MatchLabels {
		if doc.Labels[key] != want {
			return false
		}
	}
	return true
}

func (spec ManifestMappingSpec) matches(doc ForeignDocument) bool {
	for _, rule := range spec.Match {
		if rule.matches(doc) {
			return true
		}
	}
	return false
}

// mappingFilename derives a stable flat filename from document identity.
// Format: {group|core}__{kind}__{namespace|_}__{name}.yaml
func mappingFilename(id ForeignIdentity) (string, error) {
	group := id.Group
	if group == "" {
		group = "core"
	}
	namespace := id.Namespace
	if namespace == "" {
		namespace = "_"
	}
	parts := []string{
		sanitizeMappingSegment(group),
		sanitizeMappingSegment(id.Kind),
		sanitizeMappingSegment(namespace),
		sanitizeMappingSegment(id.Name),
	}
	for _, part := range parts {
		if part == "" || !validTreeChildName(part) {
			return "", errors.New("mapped document identity produces an unsafe filename")
		}
	}
	name := strings.Join(parts, "__") + ".yaml"
	if !validTreeChildName(name) {
		return "", errors.New("mapped document identity produces an unsafe filename")
	}
	return name, nil
}

func sanitizeMappingSegment(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	for _, r := range value {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func walkTreeEntries(cfg ConfigurationSpec, fn func(TreeEntry) error) error {
	var walk func(TreeEntry) error
	walk = func(e TreeEntry) error {
		if err := fn(e); err != nil {
			return err
		}
		for _, child := range e.Tree {
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}
	for _, file := range cfg.Files {
		if err := walk(file.entry()); err != nil {
			return err
		}
	}
	return nil
}

func treeContainsMappingRef(e TreeEntry) bool {
	if e.ManifestMappingRef != nil {
		return true
	}
	for _, child := range e.Tree {
		if treeContainsMappingRef(child) {
			return true
		}
	}
	return false
}

func (set Set) validateManifestMappings() (map[MetadataKey][]ForeignDocument, error) {
	mappings := make(map[MetadataKey]ManifestMappingSpec, len(set.ManifestMappings))
	for _, item := range set.ManifestMappings {
		key := MetadataKey{item.Metadata.Project, item.Metadata.Name}
		if _, exists := mappings[key]; exists || ManagementName(key.Name) {
			return nil, errors.New("duplicate or reserved ManifestMapping identity")
		}
		mappings[key] = item.Spec
	}

	assigned := make(map[MetadataKey][]ForeignDocument, len(mappings))
	for _, doc := range set.ForeignDocuments {
		if doc.APIVersion == "v1" && doc.Kind == "Secret" {
			return nil, errors.New("authored core Secret documents are rejected on the mapping path")
		}
		var hits []MetadataKey
		for key, spec := range mappings {
			if spec.matches(doc) {
				hits = append(hits, key)
			}
		}
		slices.SortFunc(hits, func(a, b MetadataKey) int {
			if a.Project != b.Project {
				return strings.Compare(a.Project, b.Project)
			}
			return strings.Compare(a.Name, b.Name)
		})
		switch len(hits) {
		case 0:
			return nil, errors.New("foreign document matched no ManifestMapping")
		case 1:
			assigned[hits[0]] = append(assigned[hits[0]], doc)
		default:
			return nil, errors.New("foreign document matched multiple ManifestMappings")
		}
	}

	refCounts := make(map[MetadataKey]int, len(mappings))
	fileMappings := make(map[MetadataKey]bool)
	for _, cfg := range set.Configurations {
		for _, file := range cfg.Spec.Files {
			entry := file.entry()
			if file.ManifestMappingRef != nil {
				fileMappings[MetadataKey{cfg.Metadata.Project, file.ManifestMappingRef.Name}] = true
			}
			if file.Activation == policy.ActivationLive && treeContainsMappingRef(entry) {
				return nil, errors.New("live activation cannot project a ManifestMapping")
			}
		}
		if err := walkTreeEntries(cfg.Spec, func(e TreeEntry) error {
			if e.ManifestMappingRef == nil {
				return nil
			}
			if !validName(e.ManifestMappingRef.Name) {
				return errors.New("invalid manifestMappingRef")
			}
			key := MetadataKey{cfg.Metadata.Project, e.ManifestMappingRef.Name}
			if _, ok := mappings[key]; !ok {
				return errors.New("manifestMappingRef must select a declared same-project ManifestMapping")
			}
			refCounts[key]++
			return nil
		}); err != nil {
			return nil, err
		}
	}
	for key, spec := range mappings {
		if refCounts[key] != 1 {
			return nil, errors.New("manifestMapping must be referenced by exactly one tree entry or file")
		}
		if !fileMappings[key] {
			continue
		}
		docs := assigned[key]
		if len(docs) != 1 {
			return nil, fmt.Errorf("manifestMapping %q for a Configuration file requires exactly one document", key.Name)
		}
		doc := docs[0]
		if doc.Name == "" && !slices.ContainsFunc(spec.Match, func(rule ManifestMatchRule) bool {
			return len(rule.Kinds) != 0 && rule.matches(doc)
		}) {
			return nil, errors.New("manifestMapping for a document without metadata.name requires an explicit matching kind")
		}
		if !validFileContent(string(doc.Content)) {
			return nil, errors.New("mapped document exceeds size or encoding limits")
		}
	}
	for key, docs := range assigned {
		if fileMappings[key] {
			continue
		}
		seen := make(map[ForeignIdentity]bool, len(docs))
		for _, doc := range docs {
			if doc.Name == "" {
				return nil, errors.New("foreign document in a tree mapping requires metadata.name")
			}
			id, err := doc.Identity()
			if err != nil {
				return nil, err
			}
			if seen[id] {
				return nil, errors.New("duplicate foreign document identity within ManifestMapping")
			}
			seen[id] = true
			if _, err := mappingFilename(id); err != nil {
				return nil, err
			}
		}
		sortMappedDocuments(assigned[key])
	}

	return assigned, nil
}

func sortMappedDocuments(docs []ForeignDocument) {
	slices.SortFunc(docs, func(a, b ForeignDocument) int {
		ia, _ := a.Identity()
		ib, _ := b.Identity()
		return strings.Compare(
			ia.Group+"/"+ia.Kind+"/"+ia.Namespace+"/"+ia.Name,
			ib.Group+"/"+ib.Kind+"/"+ib.Namespace+"/"+ib.Name,
		)
	})
}

// PeekAPIVersion reads apiVersion without strict decoding.
func PeekAPIVersion(data []byte) (string, error) {
	var peek struct {
		APIVersion string `json:"apiVersion"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&peek); err != nil {
		return "", errors.New("invalid manifest envelope")
	}
	return peek.APIVersion, nil
}
