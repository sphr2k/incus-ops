package manifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"
	strictjson "sigs.k8s.io/json"
)

const (
	MaxInputBytes = 1 << 20
	maxDocuments  = 1024
	maxDepth      = 64
)

type envelope struct {
	APIVersion string          `json:"apiVersion"`
	Kind       Kind            `json:"kind"`
	Metadata   Metadata        `json:"metadata"`
	Spec       json.RawMessage `json:"spec"`
}

// Set holds the typed manifests in one locally validated batch.
type Set struct {
	Instances      []Instance
	StorageVolumes []StorageVolume
	Configurations []Configuration
	Certificates   []Certificate
	StoragePools   []StoragePool
	Project        *Project
	IncusOps       *IncusOps
	// ManagementConfiguration declares the management credentials (ADR-040).
	ManagementConfiguration *ManagementConfiguration
	Providers               []SecretProvider
	Networks                []Network
	DNSProviders            []DNSProvider
	ScrapeTargets           []ScrapeTarget
	ManifestMappings        []ManifestMapping
	Ingresses               []Ingress
	ForeignDocuments        []ForeignDocument
	Assets                  map[string]AssetEntry
	// management is the authored input of management identity scheme 2.
	// Decoding Git manifests records it; snapshots carry it.
	management *managementInput
}

func (set Set) Count() int {
	count := len(set.Instances) + len(set.StorageVolumes) + len(set.Configurations) +
		len(set.Certificates) + len(set.StoragePools) + len(set.Providers) + len(set.Networks) +
		len(set.DNSProviders) + len(set.ScrapeTargets) + len(set.ManifestMappings) + len(set.Ingresses)
	if set.Project != nil {
		count++
	}
	if set.IncusOps != nil {
		count++
	}
	if set.ManagementConfiguration != nil {
		count++
	}
	return count
}

// Decode normalizes YAML manifests to KYAML and validates the whole batch.
// The combined size of all input readers is bounded.
func Decode(defaultProject string, inputs ...io.Reader) (Set, error) {
	return decodeWithinLimit(defaultProject, MaxInputBytes, decodeLive, inputs...)
}

// DecodeCluster validates explicit placement against enrolled member names.
// Enrollment is independent of reachability and does not authorize writes.
func DecodeCluster(defaultProject string, members []string, inputs ...io.Reader) (Set, error) {
	if len(members) == 0 {
		return Set{}, errors.New("cluster placement requires enrolled members")
	}
	return decodeWithPlacement(defaultProject, MaxInputBytes, decodeLive, members, inputs...)
}

type decodeMode uint8

const (
	decodeLive decodeMode = iota
	decodeJournal
	// decodeRemovedForm decodes a Git revision like decodeLive but accepts
	// the credential fields removed by ADR-040, as releases before it did.
	decodeRemovedForm
)

func decodeWithinLimit(defaultProject string, maxBytes int, mode decodeMode, inputs ...io.Reader) (Set, error) {
	return decodeWithPlacement(defaultProject, maxBytes, mode, nil, inputs...)
}

func decodeWithPlacement(defaultProject string, maxBytes int, mode decodeMode, members []string, inputs ...io.Reader) (Set, error) {
	return decodeWithSource(defaultProject, maxBytes, mode, members, Set{}, inputs...)
}

func decodeWithSource(defaultProject string, maxBytes int, mode decodeMode, members []string, set Set, inputs ...io.Reader) (Set, error) {
	sources := &lifecycleSources{refs: make(map[int]NamedReference)}
	remaining := int64(maxBytes)
	documents := 0
	for file, input := range inputs {
		data, err := io.ReadAll(io.LimitReader(input, remaining+1))
		if err != nil {
			return Set{}, fmt.Errorf("input %d: unable to read manifest", file+1)
		}
		remaining -= int64(len(data))
		if remaining < 0 {
			return Set{}, fmt.Errorf("manifest input exceeds %d bytes", maxBytes)
		}

		decoder := yaml.NewDecoder(bytes.NewReader(data))
		for document := 1; ; document++ {
			var node yaml.Node
			err := decoder.Decode(&node)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return Set{}, fmt.Errorf("input %d document %d: invalid YAML syntax", file+1, document)
			}
			documents++
			if documents > maxDocuments {
				return Set{}, fmt.Errorf("manifest input exceeds %d documents", maxDocuments)
			}
			if node.Kind != yaml.DocumentNode || len(node.Content) != 1 {
				return Set{}, fmt.Errorf("input %d document %d: expected one manifest object", file+1, document)
			}
			if err := set.add(node.Content[0], mode, sources); err != nil {
				return Set{}, fmt.Errorf("input %d document %d: %w", file+1, document, err)
			}
		}
	}
	if documents == 0 {
		return Set{}, errors.New("no manifests provided")
	}
	if err := set.bindProject(defaultProject); err != nil {
		return Set{}, err
	}
	if err := sources.normalize(set, defaultProject); err != nil {
		return Set{}, err
	}
	if mode == decodeLive {
		if err := set.rejectRemovedCredentials(); err != nil {
			return Set{}, err
		}
	}
	if err := set.validate(members, mode != decodeJournal); err != nil {
		return Set{}, err
	}
	if err := set.validateIncusOps(); err != nil {
		return Set{}, err
	}
	if mode != decodeJournal && set.IncusOps != nil {
		// Sets without both declared roles have no management identity.
		set.management, _ = set.buildManagementInput(sources.authored)
	}
	return set, nil
}

func (set *Set) add(node *yaml.Node, mode decodeMode, preview *lifecycleSources) error {
	if node.Kind != yaml.MappingNode {
		return errors.New("expected a manifest object")
	}
	normalized, err := renderKYAML(node)
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(normalized, &document); err != nil || len(document.Content) != 1 {
		return errors.New("invalid rendered KYAML")
	}
	node = document.Content[0]
	if err := validateNode(node, 0, true); err != nil {
		return fmt.Errorf("invalid rendered KYAML: %w", err)
	}
	var value any
	if err := node.Decode(&value); err != nil {
		return errors.New("invalid manifest value")
	}
	data, err := json.Marshal(value)
	if err != nil {
		return errors.New("manifest values must be representable as JSON")
	}
	apiVersion, err := PeekAPIVersion(data)
	if err != nil {
		return err
	}
	if !isIncusOpsAPIVersion(apiVersion) {
		if apiVersion == "" {
			return errors.New("unsupported apiVersion")
		}
		doc, err := extractForeignDocument(value)
		if err != nil {
			return err
		}
		set.ForeignDocuments = append(set.ForeignDocuments, doc)
		return nil
	}
	var env envelope
	if err := decodeStrict(data, &env); err != nil {
		return fmt.Errorf("invalid manifest envelope: %w", err)
	}
	lifecyclePreview := env.APIVersion == LifecycleVersion &&
		(env.Kind == InstanceKind || env.Kind == IncusOpsKind)
	previewImage := env.Kind == "Image" && env.APIVersion == Version
	if env.APIVersion != Version && (env.Kind != InstanceKind || env.APIVersion != InstanceVersion) && !lifecyclePreview {
		return errors.New("unsupported apiVersion")
	}
	if env.Kind == StoragePoolKind || env.Kind == ProjectKind || env.Kind == NetworkKind {
		if env.Metadata.Project != "" || !validName(env.Metadata.Name) {
			return errors.New("server-scoped resource requires a valid name and no project")
		}
	} else {
		if !validName(env.Metadata.Name) || (env.Metadata.Project != "" && !validName(env.Metadata.Project)) {
			return errors.New("metadata requires valid name and project")
		}
	}
	if env.Spec == nil || env.Spec[0] != '{' {
		return errors.New("spec must be an object")
	}
	if mode != decodeJournal {
		preview.captureAuthored(env.Kind, env.Metadata, env.Spec)
	}

	switch env.Kind {
	case "Image":
		var spec ImageSpec
		if !previewImage || ManagementName(env.Metadata.Name) || decodeStrict(env.Spec, &spec) != nil || spec.normalize() != nil {
			return errors.New("invalid or unsupported Image")
		}
		preview.images = append(preview.images, Object[ImageSpec]{env.APIVersion, env.Kind, env.Metadata, spec})
	case ScrapeTargetKind:
		spec, err := decodeScrapeTarget(env.Spec)
		if err != nil {
			return err
		}
		set.ScrapeTargets = append(set.ScrapeTargets, ScrapeTarget{env.APIVersion, env.Kind, env.Metadata, spec})
	case IngressKind:
		var spec IngressSpec
		if err := decodeStrict(env.Spec, &spec); err != nil {
			return fmt.Errorf("invalid Ingress spec: %w", err)
		}
		set.Ingresses = append(set.Ingresses, Ingress{env.APIVersion, env.Kind, env.Metadata, spec})
	case ManifestMappingKind:
		var spec ManifestMappingSpec
		if err := decodeStrict(env.Spec, &spec); err != nil {
			return fmt.Errorf("invalid ManifestMapping spec: %w", err)
		}
		if err := spec.normalize(); err != nil {
			return err
		}
		set.ManifestMappings = append(set.ManifestMappings, ManifestMapping{env.APIVersion, env.Kind, env.Metadata, spec})
	case InstanceKind:
		var spec InstanceSpec
		if lifecyclePreview {
			var candidate struct {
				InstanceSpec
				ImageRef *NamedReference `json:"imageRef,omitempty"`
			}
			if err := decodeStrict(env.Spec, &candidate); err != nil {
				return fmt.Errorf("invalid Instance spec: %w", err)
			}
			if err := candidate.takeDerivedBootConfig(mode == decodeJournal); err != nil {
				return err
			}
			if candidate.ImageRef != nil {
				preview.refs[len(set.Instances)] = *candidate.ImageRef
			}
			spec = candidate.InstanceSpec
		} else {
			if err := decodeStrict(env.Spec, &spec); err != nil {
				return fmt.Errorf("invalid Instance spec: %w", err)
			}
			if err := spec.takeDerivedBootConfig(mode == decodeJournal); err != nil {
				return err
			}
			if err := spec.normalizeInstancePolicy(env.APIVersion); err != nil {
				return err
			}
			if err := spec.normalize(false, false); err != nil {
				return err
			}
		}
		set.Instances = append(set.Instances, Instance{env.APIVersion, env.Kind, env.Metadata, spec})
	case StorageVolumeKind:
		var spec StorageVolumeSpec
		if err := decodeStrict(env.Spec, &spec); err != nil {
			return fmt.Errorf("invalid StorageVolume spec: %w", err)
		}
		if err := spec.normalize(); err != nil {
			return err
		}
		set.StorageVolumes = append(set.StorageVolumes, StorageVolume{env.APIVersion, env.Kind, env.Metadata, spec})
	case ConfigurationKind:
		var spec ConfigurationSpec
		if err := decodeStrict(env.Spec, &spec); err != nil {
			return fmt.Errorf("invalid Configuration spec: %w", err)
		}
		if err := spec.normalize(); err != nil {
			return err
		}
		set.Configurations = append(set.Configurations, Configuration{env.APIVersion, env.Kind, env.Metadata, spec})
	case CertificateKind:
		var spec CertificateSpec
		if err := decodeStrict(env.Spec, &spec); err != nil {
			return fmt.Errorf("invalid Certificate spec: %w", err)
		}
		if err := spec.normalize(); err != nil {
			return err
		}
		set.Certificates = append(set.Certificates, Certificate{env.APIVersion, env.Kind, env.Metadata, spec})
	case StoragePoolKind:
		var spec StoragePoolSpec
		if decodeStrict(env.Spec, &spec) != nil || spec.normalize() != nil {
			return errors.New("StoragePool requires driver dir and Retain policy")
		}
		set.StoragePools = append(set.StoragePools, StoragePool{env.APIVersion, env.Kind, env.Metadata, spec})
	case ProjectKind:
		var spec ProjectSpec
		if set.Project != nil || env.Metadata.Name == "default" || ManagementName(env.Metadata.Name) ||
			decodeStrict(env.Spec, &spec) != nil || spec.normalize() != nil {
			return errors.New("expected exactly one valid non-default managed Project")
		}
		set.Project = &Project{env.APIVersion, env.Kind, env.Metadata, spec}
	case IncusOpsKind:
		var spec IncusOpsSpec
		if set.IncusOps != nil || decodeStrict(env.Spec, &spec) != nil ||
			(!lifecyclePreview && spec.Prune != nil) || spec.normalize() != nil {
			return errors.New("expected exactly one valid IncusOps")
		}
		set.IncusOps = &IncusOps{env.APIVersion, env.Kind, env.Metadata, spec}
	case ManagementConfigurationKind:
		var spec ManagementConfigurationSpec
		if set.ManagementConfiguration != nil || ManagementName(env.Metadata.Name) {
			return errors.New("expected at most one ManagementConfiguration")
		}
		if err := decodeStrict(env.Spec, &spec); err != nil {
			return fmt.Errorf("invalid ManagementConfiguration spec: %w", err)
		}
		if err := spec.normalize(); err != nil {
			return err
		}
		set.ManagementConfiguration = &ManagementConfiguration{env.APIVersion, env.Kind, env.Metadata, spec}
	case SecretProviderKind:
		var spec SecretProviderSpec
		if decodeStrict(env.Spec, &spec) != nil || spec.normalize() != nil {
			return errors.New("invalid SecretProvider")
		}
		set.Providers = append(set.Providers, SecretProvider{env.APIVersion, env.Kind, env.Metadata, spec})
	case DNSProviderKind:
		var spec DNSProviderSpec
		if decodeStrict(env.Spec, &spec) != nil || spec.normalize() != nil {
			return errors.New("invalid DNSProvider")
		}
		set.DNSProviders = append(set.DNSProviders, DNSProvider{env.APIVersion, env.Kind, env.Metadata, spec})
	case NetworkKind:
		var spec NetworkSpec
		if err := decodeStrict(env.Spec, &spec); err != nil {
			return fmt.Errorf("invalid Network spec: %w", err)
		}
		if err := spec.normalize(); err != nil {
			return err
		}
		set.Networks = append(set.Networks, Network{env.APIVersion, env.Kind, env.Metadata, spec})
	default:
		return errors.New("unsupported manifest kind")
	}
	return nil
}

func decodeStrict(data []byte, target any) error {
	strictErrors, err := strictjson.UnmarshalStrict(data, target)
	// Decoder errors may include user-supplied values and keys.
	if err != nil {
		return errors.New("unexpected field type")
	}
	if len(strictErrors) > 0 {
		return errors.New("unknown or duplicate field")
	}
	return nil
}

func renderKYAML(node *yaml.Node) ([]byte, error) {
	// Reject unsafe YAML before it can be reinterpreted by the renderer.
	if err := validateNode(node, 0, false); err != nil {
		return nil, err
	}
	formatKYAML(node)
	data, err := yaml.Marshal(node)
	if err != nil {
		return nil, errors.New("unable to render manifest as KYAML")
	}
	return data, nil
}

func formatKYAML(node *yaml.Node) {
	node.HeadComment, node.LineComment, node.FootComment = "", "", ""
	switch node.Kind {
	case yaml.MappingNode, yaml.SequenceNode:
		node.Style = yaml.FlowStyle
	case yaml.ScalarNode:
		if node.ShortTag() == "!!str" {
			node.Style = yaml.DoubleQuotedStyle
		}
	}
	for _, child := range node.Content {
		formatKYAML(child)
	}
}

func validateNode(node *yaml.Node, depth int, strictKYAML bool) error {
	if depth > maxDepth {
		return errors.New("manifest nesting is too deep")
	}
	if node.Anchor != "" || node.Kind == yaml.AliasNode || node.Style&yaml.TaggedStyle != 0 {
		return fmt.Errorf("line %d: anchors, aliases and explicit tags are forbidden", node.Line)
	}
	switch node.Kind {
	case yaml.MappingNode:
		if strictKYAML && node.Style&yaml.FlowStyle == 0 {
			return fmt.Errorf("line %d: KYAML requires mappings enclosed in braces", node.Line)
		}
		keys := make(map[string]struct{}, len(node.Content)/2)
		for index := 0; index < len(node.Content); index += 2 {
			key := node.Content[index]
			if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" || key.Value == "<<" || key.Anchor != "" || key.Style&yaml.TaggedStyle != 0 {
				return fmt.Errorf("line %d: expected an untagged string key without anchors or merges", key.Line)
			}
			if strictKYAML && key.Style != yaml.DoubleQuotedStyle && (key.Style != 0 || !plainKYAMLKey(key.Value)) {
				return fmt.Errorf("line %d: KYAML requires double quotes around this mapping key", key.Line)
			}
			if _, duplicate := keys[key.Value]; duplicate {
				return fmt.Errorf("line %d: duplicate mapping key", key.Line)
			}
			keys[key.Value] = struct{}{}
			if err := validateNode(node.Content[index+1], depth+1, strictKYAML); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		if strictKYAML && node.Style&yaml.FlowStyle == 0 {
			return fmt.Errorf("line %d: KYAML requires sequences enclosed in brackets", node.Line)
		}
		for _, child := range node.Content {
			if err := validateNode(child, depth+1, strictKYAML); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		switch node.ShortTag() {
		case "!!str":
			if strictKYAML && node.Style != yaml.DoubleQuotedStyle {
				return fmt.Errorf("line %d: KYAML requires double-quoted string values", node.Line)
			}
		case "!!bool":
			if node.Value != "true" && node.Value != "false" {
				return fmt.Errorf("line %d: KYAML requires lowercase booleans", node.Line)
			}
		case "!!int", "!!float":
		default:
			return fmt.Errorf("line %d: unsupported scalar type, quote strings and omit unset fields", node.Line)
		}
	default:
		return fmt.Errorf("line %d: unsupported YAML node", node.Line)
	}
	return nil
}

// KYAML permits bare keys with letters, numbers and underscores, plus some
// interior punctuation. The node's tag has already ruled out YAML 1.2 types.
var kyamlKeyPattern = regexp.MustCompile(`^[\pL\pN_](?:[\pL\pN_./-]*[\pL\pN_])?$`)

func plainKYAMLKey(value string) bool {
	if !kyamlKeyPattern.MatchString(value) {
		return false
	}
	switch strings.ToLower(value) {
	case "y", "yes", "n", "no", "on", "off", "true", "false", "null":
		return false
	}
	// YAML parsers also differ on bare number-like and special float strings.
	number := strings.ReplaceAll(value, "_", "")
	_, intErr := strconv.ParseInt(number, 0, 64)
	_, floatErr := strconv.ParseFloat(number, 64)
	return errors.Is(intErr, strconv.ErrSyntax) && errors.Is(floatErr, strconv.ErrSyntax)
}
