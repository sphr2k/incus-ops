package buildinfo

import (
	"encoding/json"
	"fmt"
	"io"
)

// Write handles the standalone build-identity commands shared by the entrypoints.
// --version retains its historical single-token output for scripts.
func Write(arg string, output io.Writer, name, version, revision string) bool {
	switch arg {
	case "--version":
		_, _ = fmt.Fprintln(output, version)
	case "--build-info":
		_ = json.NewEncoder(output).Encode(struct {
			Name           string `json:"name"`
			Version        string `json:"version"`
			SourceRevision string `json:"sourceRevision"`
		}{name, version, revision})
	default:
		return false
	}
	return true
}
