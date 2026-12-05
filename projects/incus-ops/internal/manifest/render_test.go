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
		{name: "loop", source: "{{ range .Platform }}{{ end }}", want: "unsupported template action"},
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
