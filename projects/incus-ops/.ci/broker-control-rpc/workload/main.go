package main

import (
	"os"
	"time"
)

func main() {
	if os.Getenv("FIXTURE_SECRET") != "fixture-authorized" {
		os.Exit(1)
	}
	if err := os.WriteFile("/fixture-ready/authorized", []byte("ready"), 0644); err != nil {
		os.Exit(1)
	}
	for {
		time.Sleep(time.Minute)
	}
}
