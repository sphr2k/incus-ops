package main

import (
	"flag"
	"io"
	"strings"
	"testing"
)

func TestTCPControlFlagsFailClosed(t *testing.T) {
	for _, args := range [][]string{nil, {"-control-listen", "127.0.0.1:1234"}, {"-control-reconciler-pin", strings.Repeat("a", 66)}, {"-control-reconciler-pin", strings.Repeat("0", 64)}, {"-control-reconciler-pin", strings.Repeat("a", 64)}} {
		var cfg tcpControlFlags
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		cfg.register(fs)
		err := fs.Parse(args)
		if err != nil {
			if len(args) == 0 {
				t.Fatal(err)
			}
			continue
		}
		got, err := cfg.config()
		if got != nil || (err != nil) != (len(args) > 0) {
			t.Fatalf("unexpected result for %q: %v", args, err)
		}
	}
}
