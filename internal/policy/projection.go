package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"
	"text/template"
	"text/template/parse"
	"time"
	"unicode/utf8"
)

// Projection contains only the input selection and rendering instructions.
// The broker applies the source freshness policy to authorized resolutions.
type Projection struct {
	Source   ProviderSource    `json:"source"`
	Key      string            `json:"key,omitempty"`
	Template string            `json:"template,omitempty"`
	Extract  map[string]string `json:"extract,omitempty"`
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

type DopplerSource struct {
	Project  string        `json:"project"`
	Config   string        `json:"config"`
	Token    LocalSource   `json:"token"`
	TokenKey string        `json:"tokenKey"`
	MaxAge   time.Duration `json:"maxAge,omitempty"`
}

var ErrProjection = errors.New("invalid secret projection")

func (p Projection) Selector() string {
	data, _ := json.Marshal(p)
	return "s_" + hash(data)
}

func ValidFileKey(key string) bool { return len(key) <= 128 && name.MatchString(key) }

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

// Plan checks the narrowly scoped text-template grammar and selects only
// the provider keys mentioned by this output.
func (p Projection) Plan() (ProjectionPlan, error) {
	local := p.Source.LocalFile
	doppler := p.Source.Doppler
	if (local != nil && (doppler != nil || !local.Valid())) ||
		(doppler != nil && (!ValidFileKey(doppler.Project) || !ValidFileKey(doppler.Config) ||
			!doppler.Token.Valid() || !ValidFileKey(doppler.TokenKey) || doppler.MaxAge < 0)) {
		return ProjectionPlan{}, ErrProjection
	}
	validKey := ValidSecretKey
	if local != nil {
		validKey = ValidFileKey
	}
	if p.Key != "" {
		if !validKey(p.Key) || p.Template != "" || len(p.Extract) != 0 {
			return ProjectionPlan{}, ErrProjection
		}
		return ProjectionPlan{Keys: []string{p.Key}, key: p.Key}, nil
	}
	if len(p.Template) == 0 || len(p.Template) > 8192 || len(p.Extract) > 64 {
		return ProjectionPlan{}, ErrProjection
	}
	t, err := template.New("output").Option("missingkey=error").Parse(p.Template)
	if err != nil || len(t.Templates()) != 1 {
		return ProjectionPlan{}, ErrProjection
	}
	selected := make(map[string]bool)
	extract := make(map[string]string)
	for _, node := range t.Root.Nodes {
		switch n := node.(type) {
		case *parse.TextNode:
		case *parse.ActionNode:
			pipe := n.Pipe
			if len(pipe.Decl) != 0 || len(pipe.Cmds) != 1 || len(pipe.Cmds[0].Args) != 1 {
				return ProjectionPlan{}, ErrProjection
			}
			fields, ok := pipe.Cmds[0].Args[0].(*parse.FieldNode)
			if !ok || len(fields.Ident) < 2 || len(fields.Ident) > 16 || !validKey(p.Extract[fields.Ident[0]]) {
				return ProjectionPlan{}, ErrProjection
			}
			alias := fields.Ident[0]
			key := p.Extract[alias]
			selected[key] = true
			extract[alias] = key
		default:
			return ProjectionPlan{}, ErrProjection
		}
	}
	if len(selected) == 0 {
		return ProjectionPlan{}, ErrProjection
	}
	return ProjectionPlan{Keys: slices.Sorted(maps.Keys(selected)), template: t, extract: extract}, nil
}

type ProjectionPlan struct {
	Keys     []string
	key      string
	template *template.Template
	extract  map[string]string
}

func (plan ProjectionPlan) Render(values map[string]string) (string, error) {
	if plan.template == nil {
		value, found := values[plan.key]
		if !found || len(value) > MaxResolutionBody || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
			return "", ErrProjection
		}
		return value, nil
	}
	objects := make(map[string]any)
	decoded := make(map[string]map[string]any)
	for alias, key := range plan.extract {
		raw, found := values[key]
		if !found {
			return "", ErrProjection
		}
		object, seen := decoded[key]
		if !seen {
			if len(raw) > MaxResolutionBody || DecodeStrict([]byte(raw), &object) != nil || object == nil {
				return "", ErrProjection
			}
			decoded[key] = object
		}
		objects[alias] = object
	}
	var result projectionBuffer
	if plan.template.Execute(&result, objects) != nil || !utf8.Valid(result.data.Bytes()) || bytes.ContainsRune(result.data.Bytes(), 0) {
		return "", ErrProjection
	}
	return result.data.String(), nil
}

type projectionBuffer struct{ data bytes.Buffer }

func (b *projectionBuffer) Write(value []byte) (int, error) {
	if b.data.Len()+len(value) > MaxResolutionBody {
		return 0, ErrProjection
	}
	return b.data.Write(value)
}
