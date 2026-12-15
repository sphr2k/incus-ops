package policy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	EncodingUTF8   = "UTF8"
	EncodingBase64 = "Base64"

	CertificateChain      = "Chain"
	CertificatePrivateKey = "PrivateKey"

	FormatYAML = "yaml"
	FormatJSON = "json"
)

// Projection contains only the input selection and rendering instructions.
// The broker applies the source freshness policy to authorized resolutions.
type Projection struct {
	Source      ProviderSource        `json:"source,omitempty"`
	Key         string                `json:"key,omitempty"`
	Pointer     string                `json:"pointer,omitempty"`
	Certificate *CertificateSource    `json:"certificate,omitempty"`
	Encoding    string                `json:"encoding,omitempty"`
	Structured  *StructuredProjection `json:"structured,omitempty"`
}

type CertificateSource struct {
	Name string `json:"name"`
	Part string `json:"part"`
}

type StructuredProjection struct {
	Format string                `json:"format"`
	Body   json.RawMessage       `json:"body"`
	Inputs map[string]Projection `json:"inputs,omitempty"`
}

type ProviderSource struct {
	LocalFile *LocalSource   `json:"localFile,omitempty"`
	Doppler   *DopplerSource `json:"doppler,omitempty"`
}

type LocalSource struct {
	Volume    string `json:"volume"`
	Directory string `json:"directory"`
	UID       uint32 `json:"uid,omitempty"`
	GID       uint32 `json:"gid,omitempty"`
}

// DopplerSource reads one Doppler config. Its service token is the file of
// the named SecretProvider in the reconciler's credentials layout (ADR-044).
//
// LegacyToken and LegacyTokenKey are the token location of a bundle that an
// earlier release persisted. They are decoded so that a broker or journal can
// still read and acknowledge that bundle across the upgrade; new bundles name
// Provider instead and never set them.
type DopplerSource struct {
	Project        string        `json:"project"`
	Config         string        `json:"config"`
	Provider       string        `json:"provider,omitempty"`
	LegacyToken    *LocalSource  `json:"token,omitempty"`
	LegacyTokenKey string        `json:"tokenKey,omitempty"`
	MaxAge         time.Duration `json:"maxAge,omitempty"`
}

var ErrProjection = errors.New("invalid secret projection")

// CertificateNames visits the declared certificate inputs of a compiled
// projection. Structured inputs cannot themselves be structured.
func (p Projection) CertificateNames(yield func(string) bool) {
	if p.Certificate != nil && !yield(p.Certificate.Name) {
		return
	}
	if p.Structured != nil {
		for _, input := range p.Structured.Inputs {
			if input.Certificate != nil && !yield(input.Certificate.Name) {
				return
			}
		}
	}
}

func (p Projection) Selector() string {
	data, _ := json.Marshal(p)
	return "s_" + hash(data)
}

func ValidFileKey(key string) bool { return len(key) <= 128 && name.MatchString(key) }

func ValidEncoding(enc string) bool {
	return enc == "" || enc == EncodingUTF8 || enc == EncodingBase64
}

func (c CertificateSource) Valid() bool {
	return ValidFileKey(c.Name) && (c.Part == CertificateChain || c.Part == CertificatePrivateKey)
}

func (source LocalSource) Valid() bool {
	if !strings.HasPrefix(source.Volume, "ops-") || !ValidFileKey(source.Volume) ||
		len(source.Directory) > 256 || path.IsAbs(source.Directory) || path.Clean(source.Directory) != source.Directory {
		return false
	}
	for _, part := range strings.Split(source.Directory, "/") {
		if !ValidFileKey(part) {
			return false
		}
	}
	return true
}

// Canonical names what the source reads, independent of the provider alias
// that declared it: a local directory on a volume, or a Doppler config. Two
// aliases of the same underlying source are equal here. It is empty for an
// empty source.
func (source ProviderSource) Canonical() string {
	switch {
	case source.LocalFile != nil:
		return "local:" + source.LocalFile.Volume + ":" + path.Clean("/"+strings.TrimPrefix(source.LocalFile.Directory, "/"))
	case source.Doppler != nil:
		return "doppler:" + source.Doppler.Project + "/" + source.Doppler.Config
	default:
		return ""
	}
}

func (source ProviderSource) Empty() bool {
	return source.LocalFile == nil && source.Doppler == nil
}

func (source ProviderSource) Valid() bool {
	local := source.LocalFile
	doppler := source.Doppler
	if local != nil && doppler != nil {
		return false
	}
	if local != nil {
		return local.Valid()
	}
	if doppler != nil {
		if !ValidFileKey(doppler.Project) || !ValidFileKey(doppler.Config) || doppler.MaxAge < 0 {
			return false
		}
		if doppler.Provider != "" {
			return ValidFileKey(doppler.Provider) && doppler.LegacyToken == nil && doppler.LegacyTokenKey == ""
		}
		return doppler.LegacyToken != nil && doppler.LegacyToken.Valid() && ValidFileKey(doppler.LegacyTokenKey)
	}
	return true
}

// ValidJSONPointer checks RFC 6901 pointer syntax (non-empty, leading '/').
func ValidJSONPointer(pointer string) bool {
	if pointer == "" {
		return true
	}
	if len(pointer) > 512 || pointer[0] != '/' {
		return false
	}
	for i := 1; i < len(pointer); i++ {
		if pointer[i] == '~' {
			if i+1 >= len(pointer) || (pointer[i+1] != '0' && pointer[i+1] != '1') {
				return false
			}
			i++
		}
	}
	return true
}

// EvaluateJSONPointer extracts a strict string leaf using RFC 6901 syntax.
// No implicit conversion is performed; malformed JSON or missing paths fail closed.
func EvaluateJSONPointer(raw, pointer string) (string, error) {
	if pointer == "" {
		return raw, nil
	}
	if !ValidJSONPointer(pointer) || len(raw) > MaxResolutionBody {
		return "", ErrProjection
	}
	var doc any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return "", ErrProjection
	}
	var trailing any
	if err := dec.Decode(&trailing); err == nil {
		return "", ErrProjection
	}
	current := doc
	tokens := strings.Split(pointer[1:], "/")
	if len(tokens) > 32 {
		return "", ErrProjection
	}
	for _, rawTok := range tokens {
		tok := strings.ReplaceAll(strings.ReplaceAll(rawTok, "~1", "/"), "~0", "~")
		switch node := current.(type) {
		case map[string]any:
			next, exists := node[tok]
			if !exists {
				return "", ErrProjection
			}
			current = next
		case []any:
			if tok == "" || (len(tok) > 1 && tok[0] == '0') {
				return "", ErrProjection
			}
			idx, err := strconv.Atoi(tok)
			if err != nil || idx < 0 || idx >= len(node) {
				return "", ErrProjection
			}
			current = node[idx]
		default:
			return "", ErrProjection
		}
	}
	str, ok := current.(string)
	if !ok {
		return "", ErrProjection
	}
	return str, nil
}

// ProjectionInput identifies one authorized provider input key or certificate export.
type ProjectionInput struct {
	Source      ProviderSource
	Key         string
	Certificate *CertificateSource
}

type ProjectionPlan struct {
	Keys        []string
	Inputs      []ProjectionInput
	key         string
	pointer     string
	encoding    string
	certificate *CertificateSource
	structured  *StructuredProjection
	parsedBody  any
	inputPlans  map[string]ProjectionPlan
}

// Plan validates the projection and extracts all authorized provider/certificate inputs.
func (p Projection) Plan() (ProjectionPlan, error) {
	if !ValidEncoding(p.Encoding) || !p.Source.Valid() || !ValidJSONPointer(p.Pointer) {
		return ProjectionPlan{}, ErrProjection
	}
	if p.Structured != nil {
		if p.Key != "" || p.Pointer != "" || p.Certificate != nil || !p.Source.Empty() || p.Encoding != "" {
			return ProjectionPlan{}, ErrProjection
		}
		return p.planStructured()
	}
	if p.Certificate != nil {
		if !p.Certificate.Valid() || p.Key != "" || p.Pointer != "" || !p.Source.Empty() {
			return ProjectionPlan{}, ErrProjection
		}
		cert := *p.Certificate
		return ProjectionPlan{
			Inputs:      []ProjectionInput{{Certificate: &cert}},
			certificate: &cert,
			encoding:    p.Encoding,
		}, nil
	}
	validKey := ValidSecretKey
	if p.Source.LocalFile != nil {
		validKey = ValidFileKey
	}
	if p.Key == "" || !validKey(p.Key) {
		return ProjectionPlan{}, ErrProjection
	}
	return ProjectionPlan{
		Keys:     []string{p.Key},
		Inputs:   []ProjectionInput{{Source: p.Source, Key: p.Key}},
		key:      p.Key,
		pointer:  p.Pointer,
		encoding: p.Encoding,
	}, nil
}

func (p Projection) planStructured() (ProjectionPlan, error) {
	s := p.Structured
	if (s.Format != FormatYAML && s.Format != FormatJSON) || len(s.Body) == 0 || len(s.Body) > MaxResolutionBody || len(s.Inputs) > 64 {
		return ProjectionPlan{}, ErrProjection
	}
	var body any
	dec := json.NewDecoder(bytes.NewReader(s.Body))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil {
		return ProjectionPlan{}, ErrProjection
	}
	inputPlans := make(map[string]ProjectionPlan, len(s.Inputs))
	var allInputs []ProjectionInput
	keySet := make(map[string]bool)
	for id, sub := range s.Inputs {
		if sub.Structured != nil {
			return ProjectionPlan{}, ErrProjection
		}
		subPlan, err := sub.Plan()
		if err != nil {
			return ProjectionPlan{}, ErrProjection
		}
		inputPlans[id] = subPlan
		allInputs = append(allInputs, subPlan.Inputs...)
		for _, k := range subPlan.Keys {
			keySet[k] = true
		}
	}
	referenced := make(map[string]bool)
	if err := validateStructuredNode(body, inputPlans, referenced, 0); err != nil {
		return ProjectionPlan{}, err
	}
	if len(referenced) != len(s.Inputs) {
		return ProjectionPlan{}, ErrProjection
	}
	return ProjectionPlan{
		Keys:       slices.Sorted(maps.Keys(keySet)),
		Inputs:     allInputs,
		structured: s,
		parsedBody: body,
		inputPlans: inputPlans,
	}, nil
}

func validateStructuredNode(node any, inputs map[string]ProjectionPlan, referenced map[string]bool, depth int) error {
	if depth > 32 {
		return ErrProjection
	}
	switch v := node.(type) {
	case map[string]any:
		if len(v) == 1 {
			if rawID, ok := v["$input"]; ok {
				id, ok := rawID.(string)
				if !ok {
					return ErrProjection
				}
				if _, exists := inputs[id]; !exists {
					return ErrProjection
				}
				referenced[id] = true
				return nil
			}
			if _, ok := v["$literal"]; ok {
				return nil
			}
		}
		for _, child := range v {
			if err := validateStructuredNode(child, inputs, referenced, depth+1); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range v {
			if err := validateStructuredNode(item, inputs, referenced, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// Render evaluates a scalar provider projection using fetched key->value pairs.
func (plan ProjectionPlan) Render(values map[string]string) (string, error) {
	if plan.structured != nil || plan.certificate != nil {
		return "", ErrProjection
	}
	value, found := values[plan.key]
	if !found {
		return "", ErrProjection
	}
	return plan.formatScalar(value)
}

// RenderCertificate evaluates a certificate export projection.
func (plan ProjectionPlan) RenderCertificate(raw string) (string, error) {
	if plan.certificate == nil {
		return "", ErrProjection
	}
	return plan.formatScalar(raw)
}

func (plan ProjectionPlan) formatScalar(raw string) (string, error) {
	value := raw
	if plan.pointer != "" {
		extracted, err := EvaluateJSONPointer(raw, plan.pointer)
		if err != nil {
			return "", ErrProjection
		}
		value = extracted
	}
	if plan.encoding == EncodingBase64 {
		value = base64.StdEncoding.EncodeToString([]byte(value))
	}
	if len(value) > MaxResolutionBody || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return "", ErrProjection
	}
	return value, nil
}

// RenderStructured resolves all embedded inputs and emits deterministic YAML or JSON.
// Resolved string values always remain typed strings and are never reinterpreted as YAML syntax.
func (plan ProjectionPlan) RenderStructured(resolveInput func(id string, sub Projection) (string, error)) (string, error) {
	if plan.structured == nil {
		return "", ErrProjection
	}
	resolved := make(map[string]string, len(plan.structured.Inputs))
	for id, sub := range plan.structured.Inputs {
		val, err := resolveInput(id, sub)
		if err != nil {
			return "", err
		}
		resolved[id] = val
	}
	materialized, err := substituteStructured(plan.parsedBody, resolved)
	if err != nil {
		return "", err
	}
	var out []byte
	switch plan.structured.Format {
	case FormatJSON:
		out, err = json.Marshal(materialized)
		if err != nil {
			return "", ErrProjection
		}
	case FormatYAML:
		var buf bytes.Buffer
		if err := writeDeterministicYAML(&buf, materialized, 0); err != nil {
			return "", ErrProjection
		}
		buf.WriteByte('\n')
		out = buf.Bytes()
	default:
		return "", ErrProjection
	}
	if len(out) > MaxResolutionBody || !utf8.Valid(out) || bytes.ContainsRune(out, 0) {
		return "", ErrProjection
	}
	return string(out), nil
}

func substituteStructured(node any, resolved map[string]string) (any, error) {
	switch v := node.(type) {
	case map[string]any:
		if len(v) == 1 {
			if rawID, ok := v["$input"]; ok {
				id, _ := rawID.(string)
				val, exists := resolved[id]
				if !exists {
					return nil, ErrProjection
				}
				return val, nil
			}
			if lit, ok := v["$literal"]; ok {
				return lit, nil
			}
		}
		out := make(map[string]any, len(v))
		for k, child := range v {
			sub, err := substituteStructured(child, resolved)
			if err != nil {
				return nil, err
			}
			out[k] = sub
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			sub, err := substituteStructured(item, resolved)
			if err != nil {
				return nil, err
			}
			out[i] = sub
		}
		return out, nil
	default:
		return v, nil
	}
}

// MarshalDeterministicYAML emits a stable YAML document with sorted mapping keys.
// Callers use it when formatting-only input differences must not change projection bytes.
func MarshalDeterministicYAML(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeDeterministicYAML(&buf, v, 0); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	out := buf.Bytes()
	if len(out) > MaxResolutionBody || !utf8.Valid(out) || bytes.ContainsRune(out, 0) {
		return nil, ErrProjection
	}
	return out, nil
}

func writeDeterministicYAML(buf *bytes.Buffer, v any, indent int) error {
	pad := strings.Repeat(" ", indent)
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if val {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		buf.WriteString(val.String())
	case float64:
		buf.WriteString(strconv.FormatFloat(val, 'g', -1, 64))
	case int:
		buf.WriteString(strconv.Itoa(val))
	case int64:
		buf.WriteString(strconv.FormatInt(val, 10))
	case string:
		encoded, err := json.Marshal(val)
		if err != nil {
			return ErrProjection
		}
		buf.Write(encoded)
	case []any:
		if len(val) == 0 {
			buf.WriteString("[]")
			return nil
		}
		for i, item := range val {
			if i > 0 {
				buf.WriteByte('\n')
				buf.WriteString(pad)
			}
			buf.WriteString("- ")
			if isYAMLCompound(item) {
				buf.WriteByte('\n')
				buf.WriteString(strings.Repeat(" ", indent+2))
				if err := writeDeterministicYAML(buf, item, indent+2); err != nil {
					return err
				}
			} else if err := writeDeterministicYAML(buf, item, indent+2); err != nil {
				return err
			}
		}
	case map[string]any:
		if len(val) == 0 {
			buf.WriteString("{}")
			return nil
		}
		for i, k := range slices.Sorted(maps.Keys(val)) {
			if i > 0 {
				buf.WriteByte('\n')
				buf.WriteString(pad)
			}
			keyBytes, err := json.Marshal(k)
			if err != nil {
				return ErrProjection
			}
			buf.Write(keyBytes)
			buf.WriteByte(':')
			child := val[k]
			if isYAMLCompound(child) {
				buf.WriteByte('\n')
				buf.WriteString(strings.Repeat(" ", indent+2))
				if err := writeDeterministicYAML(buf, child, indent+2); err != nil {
					return err
				}
			} else {
				buf.WriteByte(' ')
				if err := writeDeterministicYAML(buf, child, indent+2); err != nil {
					return err
				}
			}
		}
	default:
		return ErrProjection
	}
	return nil
}

func isYAMLCompound(v any) bool {
	switch c := v.(type) {
	case map[string]any:
		return len(c) > 0
	case []any:
		return len(c) > 0
	default:
		return false
	}
}
