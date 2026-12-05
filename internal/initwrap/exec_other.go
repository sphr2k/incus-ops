//go:build !linux && !darwin

package initwrap

func replaceProcess(string, []string, []string) error { return ErrExec }
