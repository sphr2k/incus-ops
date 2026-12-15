package manifest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Inclusion records declarations that could not be admitted. Invalid identities
// are matched by kind, project and name even when their pool or placement
// could not be decoded.
type Inclusion struct {
	Invalid []Identity
	Unknown bool
}

func (i Inclusion) Partial() bool { return i.Unknown || len(i.Invalid) != 0 }

func (i Inclusion) Protects(key Identity) bool {
	for _, invalid := range i.Invalid {
		if invalid.Kind == key.Kind && invalid.Project == key.Project && invalid.Name == key.Name {
			return true
		}
	}
	return false
}

// DecodeIncludedFiles isolates malformed documents while keeping the existing
// set validator authoritative for shared constraints and management roles.
func DecodeIncludedFiles(ctx context.Context, project string, members []string, files [][]byte, evidence Inclusion, bind func(*Set) error) (Set, error) {
	var docs []includedDocument
	count := make(map[Identity]int)
	documents := 0
	for _, file := range yamlDocumentStreams(files) {
		if err := ctx.Err(); err != nil {
			return Set{}, err
		}
		reader := yaml.NewDecoder(bytes.NewReader(file))
		for {
			var doc yaml.Node
			err := reader.Decode(&doc)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				evidence.Unknown = true
				break
			}
			documents++
			if documents > maxDocuments {
				return Set{}, errors.New("manifest input exceeds document limit")
			}
			if len(doc.Content) != 1 {
				evidence.Unknown = true
				continue
			}
			node := doc.Content[0]
			id := documentIdentity(node, project)
			var probe Set
			if err := probe.add(node, decodeLive, &lifecycleSources{refs: make(map[int]NamedReference)}); err != nil {
				if id.Kind == IncusOpsKind {
					return Set{}, errors.New("invalid management declaration")
				}
				if id.Kind == "" {
					evidence.Unknown = true
				} else {
					evidence.exclude(id)
				}
				continue
			}
			if id.Kind == StorageVolumeKind && len(probe.StorageVolumes) == 1 {
				id.Pool = probe.StorageVolumes[0].Spec.Pool
				id.Member = placementMember(probe.StorageVolumes[0].Spec.Placement)
			}
			if id.Kind != "" {
				count[id]++
			}
			data, err := yaml.Marshal(node)
			if err != nil {
				return Set{}, errors.New("unable to encode manifest document")
			}
			docs = append(docs, includedDocument{id, data})
		}
	}

	for _, doc := range docs {
		if doc.id.Kind == "" || count[doc.id] <= 1 {
			continue
		}
		if doc.id.Kind == IncusOpsKind {
			return Set{}, errors.New("duplicate management declaration")
		}
		evidence.exclude(doc.id)
	}

	for {
		if err := ctx.Err(); err != nil {
			return Set{}, err
		}
		admitted := make([][]byte, 0, len(docs))
		for _, doc := range docs {
			if !evidence.excludes(doc.id) {
				admitted = append(admitted, doc.data)
			}
		}
		set, err := decodeIncluded(project, members, admitted, evidence)
		if err == nil && bind != nil {
			err = bind(&set)
		}
		if err == nil {
			return set, nil
		}
		var local *declarationError
		if !errors.As(err, &local) || evidence.excludes(local.id) ||
			!slices.ContainsFunc(docs, func(doc includedDocument) bool { return (Inclusion{Invalid: []Identity{local.id}}).excludes(doc.id) }) {
			return Set{}, err
		}
		evidence.exclude(local.id)
	}
}

// A column-zero document start cannot be part of a YAML scalar. Start
// a new decoder there after a syntax error so later documents survive.
func yamlDocumentStreams(files [][]byte) [][]byte {
	var streams [][]byte
	for _, file := range files {
		start, offset := 0, 0
		for line := range bytes.SplitAfterSeq(file, []byte("\n")) {
			if bytes.HasPrefix(line, []byte("---")) &&
				(len(line) == 3 || strings.ContainsRune(" \t\r\n", rune(line[3]))) && offset != start {
				streams = append(streams, file[start:offset])
				start = offset
			}
			offset += len(line)
		}
		streams = append(streams, file[start:])
	}
	return streams
}

func (i Inclusion) excludes(key Identity) bool {
	for _, invalid := range i.Invalid {
		if invalid == key || invalid.Pool == "" && invalid.Kind == key.Kind &&
			invalid.Project == key.Project && invalid.Name == key.Name {
			return true
		}
	}
	return false
}

func (i *Inclusion) exclude(key Identity) {
	if !i.excludes(key) {
		i.Invalid = append(i.Invalid, key)
	}
}

type declarationError struct {
	id  Identity
	err error
}

func (e *declarationError) Error() string { return e.err.Error() }
func (e *declarationError) Unwrap() error { return e.err }

func invalidDeclaration(kind Kind, meta Metadata, err error) error {
	return &declarationError{Identity{Kind: kind, Project: meta.Project, Name: meta.Name}, err}
}

type includedDocument struct {
	id   Identity
	data []byte
}

func decodeIncluded(project string, members []string, docs [][]byte, evidence Inclusion) (Set, error) {
	if len(docs) == 0 && evidence.Partial() {
		return Set{Inclusion: evidence}, nil
	}
	set, err := decodeWithSource(project, 4*MaxInputBytes, decodeLive, members, Set{Inclusion: evidence}, fileReaders(docs)...)
	if err != nil {
		return Set{}, err
	}
	set.Inclusion = evidence
	return set, nil
}

func documentIdentity(node *yaml.Node, project string) Identity {
	version := documentScalar(documentField(node, "apiVersion"))
	if !isIncusOpsAPIVersion(version) {
		return Identity{}
	}
	kind := Kind(documentScalar(documentField(node, "kind")))
	switch kind {
	case InstanceKind, StorageVolumeKind, IncusOpsKind, ConfigurationKind, CertificateKind,
		SecretProviderKind, DNSProviderKind, IngressKind, ScrapeTargetKind, ManifestMappingKind, "Image":
	default:
		return Identity{}
	}
	meta := documentField(node, "metadata")
	name := documentScalar(documentField(meta, "name"))
	if field := documentField(meta, "project"); field != nil {
		project = documentScalar(field)
	} else if !unambiguousMapping(meta) {
		project = ""
	}
	if !unambiguousMapping(node) || !validName(project) || !validName(name) {
		return Identity{}
	}
	return Identity{Kind: kind, Project: project, Name: name}
}

func unambiguousMapping(node *yaml.Node) bool {
	if node == nil || node.Kind != yaml.MappingNode || node.Anchor != "" || node.Style&yaml.TaggedStyle != 0 {
		return false
	}
	seen := make(map[string]bool)
	for pos := 0; pos < len(node.Content); pos += 2 {
		key := documentScalar(node.Content[pos])
		if key == "" || key == "<<" || seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

func documentField(node *yaml.Node, field string) *yaml.Node {
	if !unambiguousMapping(node) {
		return nil
	}
	for pos := 0; pos < len(node.Content); pos += 2 {
		if node.Content[pos].Value == field {
			return node.Content[pos+1]
		}
	}
	return nil
}

func documentScalar(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.ScalarNode || node.ShortTag() != "!!str" ||
		node.Anchor != "" || node.Style&yaml.TaggedStyle != 0 {
		return ""
	}
	return node.Value
}
