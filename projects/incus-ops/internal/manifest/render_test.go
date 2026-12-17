package manifest

import (
	"strings"
	"testing"
)

func TestRenderSourceRejectsInvalidInput(t *testing.T) {
	for _, test := range []struct {
		name, platform, source, partial, want string
	}{
		{name: "duplicate platform key", platform: "name: one\nname: two", want: "duplicate mapping key"},
		{name: "platform alias", platform: "name: &name one\nother: *name", want: "anchors"},
		{name: "multiple platform documents", platform: "name: one\n---\nname: two", want: "single YAML mapping"},
		{name: "missing field", platform: "name: one", source: "{{ .Platform.missing }}", want: "evaluation failed"},
		{name: "unsupported function", source: "{{ env \"HOME\" }}", want: "unsupported template action"},
		{name: "unbounded formatting", source: "{{ printf \"%1000000000s\" \"x\" }}", want: "unsupported template action"},
		{name: "silent loop", source: "{{ range .Platform }}{{ end }}", want: "unsupported template action"},
		{name: "loop writing only in a nested block", source: "{{ range .Platform }}{{ if . }}x{{ end }}{{ end }}", want: "unsupported template action"},
		{name: "deeply nested blocks", source: strings.Repeat("{{ if true }}", 5) + strings.Repeat("{{ end }}", 5), want: "unsupported template action"},
		{name: "variable declaration", source: "{{ $name := .Platform }}", want: "unsupported template action"},
		{name: "loop break", source: "{{ range .Platform }}x{{ break }}{{ end }}", want: "unsupported template action"},
		{name: "with block", source: "{{ with .Platform }}x{{ end }}", want: "unsupported template action"},
		{name: "named template", source: "{{ define \"x\" }}{{ end }}", want: "unsupported template action"},
		{name: "loop expansion", platform: "name: one", source: "{{ range 100000000 }}{{ $.Platform.name }}{{ end }}", want: "expansion exceeds limit"},
		{name: "loop of empty writes", source: "{{ range 100000000 }}{{ \"\" }}{{ end }}", want: "expansion exceeds limit"},
		{name: "outside include", source: "{{ include \"../Caddyfile.gotmpl\" }}", want: "evaluation failed"},
		{name: "missing include", source: "{{ include \"other.gotmpl\" }}", want: "include does not exist"},
		{name: "cyclic include", source: "{{ include \"Caddyfile.gotmpl\" }}", partial: "{{ include \"Caddyfile.gotmpl\" }}", want: "cyclic"},
		{name: "render expansion", source: strings.Repeat("{{ .Platform.name }}", 16), platform: "name: " + strings.Repeat("a", MaxInputBytes/12), want: "expansion exceeds limit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			files := []SourceFile{{Name: "resource.yaml.gotmpl", Data: []byte(test.source)}}
			if test.platform != "" {
				files = append(files, SourceFile{Name: PlatformFile, Data: []byte(test.platform)})
			}
			if test.partial != "" {
				files = append(files, SourceFile{Name: "Caddyfile.gotmpl", Data: []byte(test.partial)})
			}
			_, err := RenderSource(t.Context(), files)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}

func TestRenderSourceFormatsYAMLAndIncludesNestedText(t *testing.T) {
	files := []SourceFile{
		{Name: PlatformFile, Data: []byte("app-name: 'example: #1'\nflags: [true, 23]\n")},
		{Name: "instance.kyaml.gotmpl", Data: []byte(`name: {{ quote (get .Platform "app-name") }}
flags: {{ .Platform.flags | json }}
content: |
{{ include "includes/app.yaml.gotmpl" | indent 2 }}`)},
		{Name: "includes/app.yaml.gotmpl", Data: []byte("enabled: {{ include \"flag.gotmpl\" }}\n")},
		{Name: "flag.gotmpl", Data: []byte("true")},
		{Name: "plain.yaml", Data: []byte("content: '{{ .Provider.value }}'\n")},
	}
	got, err := RenderSource(t.Context(), files)
	const want = "name: \"example: #1\"\nflags: [true,23]\ncontent: |\n  enabled: true\n"
	if err != nil || len(got) != 2 || string(got[0]) != want || string(got[1]) != string(files[4].Data) {
		t.Fatalf("rendered files: %q, %v", got, err)
	}
}

func TestRenderSourceExpandsLoopsAndConditionals(t *testing.T) {
	files := []SourceFile{
		{Name: PlatformFile, Data: []byte(`consumers:
  video-client:
    tokenKey: "TOKEN_VIDEO"
    domains: ["video.example", "cdn.example"]
  empty-client:
    tokenKey: "TOKEN_EMPTY"
    domains: []
strict: true
`)},
		{Name: "proxy.yaml.gotmpl", Data: []byte(`policies:
{{- range $name, $consumer := .Platform.consumers }}
  {{ $name | quote }}:
    token: {{ $consumer.tokenKey | quote }}
    hosts:
{{- range $consumer.domains }}
      - {{ . | quote }}
{{- else }}
      []
{{- end }}
{{- end }}
mode: {{ if .Platform.strict }}"deny"{{ else }}"allow"{{ end }}
`)},
	}
	got, err := RenderSource(t.Context(), files)
	const want = `policies:
  "empty-client":
    token: "TOKEN_EMPTY"
    hosts:
      []
  "video-client":
    token: "TOKEN_VIDEO"
    hosts:
      - "video.example"
      - "cdn.example"
mode: "deny"
`
	if err != nil || len(got) != 1 || string(got[0]) != want {
		t.Fatalf("rendered files: %q, %v", got, err)
	}
}
