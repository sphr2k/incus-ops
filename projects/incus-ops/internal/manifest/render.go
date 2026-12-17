package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"text/template"
	"text/template/parse"
	"unicode/utf8"

	"go.yaml.in/yaml/v4"
)

const (
	MaxSourceFiles  = 128
	PlatformFile    = "platform.yaml"
	templateSuffix  = ".gotmpl"
	maxIncludeDepth = 16
	maxIncludes     = 1024
)

type SourceFile struct {
	Name string
	Data []byte
}

// IsSourceFile selects deployment manifests, the platform values and templates.
func IsSourceFile(name string) bool {
	return isManifestFile(name) || strings.HasSuffix(name, templateSuffix)
}

func isManifestFile(name string) bool {
	if base, templated := strings.CutSuffix(name, templateSuffix); templated {
		if strings.HasPrefix(name, "includes/") {
			return false
		}
		name = base
	}
	switch path.Ext(name) {
	case ".yaml", ".yml", ".kyaml", ".json":
		return true
	default:
		return false
	}
}

// RenderSource expands an immutable deployment input. The output contains
// only resource documents, sorted by source path for consistent diagnostics.
func RenderSource(ctx context.Context, files []SourceFile) ([][]byte, error) {
	return renderSource(ctx, files, nil)
}

// RenderIncludedSource marks failed individual templates as unknown declarations.
func RenderIncludedSource(ctx context.Context, files []SourceFile) ([][]byte, Inclusion, error) {
	var evidence Inclusion
	docs, err := renderSource(ctx, files, &evidence)
	return docs, evidence, err
}

func renderSource(ctx context.Context, files []SourceFile, evidence *Inclusion) ([][]byte, error) {
	if len(files) > MaxSourceFiles {
		return nil, errors.New("too many deployment source files")
	}
	r := sourceRenderer{
		ctx: ctx, files: make(map[string][]byte, len(files)),
		templates: make(map[string]*template.Template), active: make(map[string]bool),
		remaining: 4 * MaxInputBytes, includes: maxIncludes,
	}
	names := make([]string, 0, len(files))
	remaining := MaxInputBytes
	for _, file := range files {
		if !sourcePath(file.Name) || !IsSourceFile(file.Name) {
			return nil, errors.New("invalid deployment source path")
		}
		if _, exists := r.files[file.Name]; exists {
			return nil, errors.New("duplicate deployment source path")
		}
		remaining -= len(file.Data)
		if remaining < 0 {
			return nil, errors.New("deployment source exceeds input size limit")
		}
		r.files[file.Name] = file.Data
		if file.Name != PlatformFile && isManifestFile(file.Name) {
			names = append(names, file.Name)
		}
	}
	platform := map[string]any{}
	if data, present := r.files[PlatformFile]; present {
		if err := decodePlatform(data, &platform); err != nil {
			return nil, fmt.Errorf("%s: %w", PlatformFile, err)
		}
	}
	r.data = map[string]any{"Platform": platform}

	slices.Sort(names)
	rendered := make([][]byte, 0, len(names))
	remaining = MaxInputBytes
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data := r.files[name]
		if strings.HasSuffix(name, templateSuffix) {
			var err error
			data, err = r.render(name)
			if err != nil {
				if evidence == nil || ctx.Err() != nil {
					return nil, err
				}
				evidence.Unknown = true
				continue
			}
		}
		remaining -= len(data)
		if remaining < 0 {
			return nil, errors.New("rendered manifests exceed input size limit")
		}
		rendered = append(rendered, data)
	}
	return rendered, nil
}

func sourcePath(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\\\x00\r\n")
}

func decodePlatform(data []byte, platform *map[string]any) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return errors.New("expected a single YAML mapping")
	}
	node := doc.Content[0]
	if err := validateNode(node, 0, false); err != nil {
		return err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("expected a single YAML mapping")
	}
	if err := node.Decode(platform); err != nil {
		return errors.New("invalid platform values")
	}
	if _, err := json.Marshal(*platform); err != nil {
		return errors.New("platform values must be representable as JSON")
	}
	return nil
}

// DecodeFiles validates pre-rendered resource documents through the same
// decoder used by explicit manifest inputs.
func DecodeFiles(project string, files [][]byte) (Set, error) {
	return Decode(project, fileReaders(files)...)
}

// DecodeClusterFiles validates pre-rendered documents using explicit member enrollment.
func DecodeClusterFiles(project string, members []string, files [][]byte) (Set, error) {
	return DecodeCluster(project, members, fileReaders(files)...)
}

func fileReaders(files [][]byte) []io.Reader {
	inputs := make([]io.Reader, 0, len(files))
	for _, data := range files {
		inputs = append(inputs, bytes.NewReader(data))
	}
	return inputs
}

type sourceRenderer struct {
	ctx       context.Context
	files     map[string][]byte
	templates map[string]*template.Template
	active    map[string]bool
	data      map[string]any
	remaining int
	includes  int
}

var errRenderBudget = errors.New("template expansion exceeds limit")

type templateError struct {
	path   string
	reason string
}

func (err *templateError) Error() string {
	return fmt.Sprintf("template %q: %s", err.path, err.reason)
}

func (r *sourceRenderer) render(name string) ([]byte, error) {
	if r.active[name] || len(r.active) >= maxIncludeDepth {
		return nil, &templateError{name, "cyclic or too deeply nested include"}
	}
	t := r.templates[name]
	if t == nil {
		data := r.files[name]
		if !utf8.Valid(data) || bytes.ContainsRune(data, 0) {
			return nil, &templateError{name, "expected UTF-8 text"}
		}
		var err error
		t, err = template.New(name).Option("missingkey=error").Funcs(template.FuncMap{
			"include": r.include,
			"indent":  templateIndent,
			"quote":   templateQuote,
			"json":    templateJSON,
			"get":     templateGet,
		}).Parse(string(data))
		if err != nil || !validSourceTemplate(t) {
			return nil, &templateError{name, "invalid syntax or unsupported template action"}
		}
		r.templates[name] = t
	}

	r.active[name] = true
	defer delete(r.active, name)
	out := templateBuffer{ctx: r.ctx, remaining: &r.remaining}
	if err := t.Execute(&out, r.data); err != nil {
		if contextErr := r.ctx.Err(); contextErr != nil {
			return nil, contextErr
		}
		var nested *templateError
		if errors.As(err, &nested) {
			return nil, nested
		}
		if errors.Is(err, errRenderBudget) {
			return nil, &templateError{name, errRenderBudget.Error()}
		}
		// Go template errors can contain source expressions and values.
		return nil, &templateError{name, "evaluation failed (check platform keys and helper arguments)"}
	}
	return out.data.Bytes(), nil
}

func (r *sourceRenderer) include(name string) (string, error) {
	if err := r.ctx.Err(); err != nil {
		return "", err
	}
	if !sourcePath(name) || !strings.HasSuffix(name, templateSuffix) || isManifestFile(name) {
		return "", errors.New("expected a relative include template path")
	}
	if _, found := r.files[name]; !found {
		return "", &templateError{name, "include does not exist in the source"}
	}
	if r.includes == 0 {
		return "", errRenderBudget
	}
	r.includes--
	data, err := r.render(name)
	return string(data), err
}

func templateIndent(spaces int, text string) (string, error) {
	if spaces < 0 || spaces > 64 {
		return "", errors.New("indentation is out of range")
	}
	if text == "" || spaces == 0 {
		return text, nil
	}
	body := strings.TrimSuffix(text, "\n")
	if len(text)+spaces*(1+strings.Count(body, "\n")) > MaxInputBytes {
		return "", errRenderBudget
	}
	prefix := strings.Repeat(" ", spaces)
	return prefix + strings.ReplaceAll(body, "\n", "\n"+prefix) + text[len(body):], nil
}

func templateQuote(s string) (string, error) {
	return templateJSON(s)
}

func templateJSON(value any) (string, error) {
	data, err := json.Marshal(value)
	if len(data) > MaxInputBytes {
		return "", errRenderBudget
	}
	return string(data), err
}

func templateGet(object map[string]any, key string) (any, error) {
	value, exists := object[key]
	if !exists {
		return nil, errors.New("missing platform key")
	}
	return value, nil
}

type templateBuffer struct {
	data      bytes.Buffer
	ctx       context.Context
	remaining *int
}

// Write charges every call at least one unit, so a loop iteration always
// consumes render budget, also when it writes an empty value.
func (out *templateBuffer) Write(p []byte) (int, error) {
	if err := out.ctx.Err(); err != nil {
		return 0, err
	}
	cost := max(len(p), 1)
	if cost > *out.remaining || out.data.Len()+len(p) > MaxInputBytes {
		return 0, errRenderBudget
	}
	*out.remaining -= cost
	return out.data.Write(p)
}

const maxTemplateBlockDepth = 4

// Limit untrusted revisions to interpolation, bounded helpers, conditionals
// and loops. Named templates and formatting functions can expand
// independently of the size limit on bytes written. A loop cannot: each
// iteration must write, and every write consumes render budget.
func validSourceTemplate(t *template.Template) bool {
	if t.Tree == nil || t.Root == nil || len(t.Templates()) != 1 {
		return false
	}
	valid, _ := validTemplateList(t.Root, 0)
	return valid
}

// validTemplateList also reports whether the list itself writes output on
// every execution, outside nested blocks.
func validTemplateList(list *parse.ListNode, depth int) (valid, writes bool) {
	if list == nil {
		return true, false
	}
	for _, node := range list.Nodes {
		switch n := node.(type) {
		case *parse.TextNode:
			writes = writes || len(n.Text) > 0
		case *parse.ActionNode:
			if !validTemplatePipe(n.Pipe, 0, 0) {
				return false, false
			}
			writes = true
		case *parse.IfNode:
			if !validTemplateBranch(&n.BranchNode, depth, 0, false) {
				return false, false
			}
		case *parse.RangeNode:
			if !validTemplateBranch(&n.BranchNode, depth, 2, true) {
				return false, false
			}
		default:
			return false, false
		}
	}
	return true, writes
}

func validTemplateBranch(branch *parse.BranchNode, depth, variables int, loop bool) bool {
	if depth >= maxTemplateBlockDepth || !validTemplatePipe(branch.Pipe, 0, variables) {
		return false
	}
	valid, writes := validTemplateList(branch.List, depth+1)
	if !valid || loop && !writes {
		return false
	}
	valid, _ = validTemplateList(branch.ElseList, depth+1)
	return valid
}

// validTemplatePipe allows variable declarations only for the loop variables
// of a range.
func validTemplatePipe(pipe *parse.PipeNode, depth, variables int) bool {
	if pipe == nil || depth > 8 || len(pipe.Decl) > variables || pipe.IsAssign || len(pipe.Cmds) > 4 {
		return false
	}
	for _, command := range pipe.Cmds {
		if len(command.Args) > 4 {
			return false
		}
		for index, arg := range command.Args {
			switch n := arg.(type) {
			case *parse.IdentifierNode:
				if index != 0 {
					return false
				}
				switch n.Ident {
				case "include", "indent", "quote", "json", "get":
				default:
					return false
				}
			case *parse.FieldNode, *parse.VariableNode, *parse.DotNode, *parse.StringNode, *parse.NumberNode, *parse.BoolNode:
			case *parse.PipeNode:
				if !validTemplatePipe(n, depth+1, 0) {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}
