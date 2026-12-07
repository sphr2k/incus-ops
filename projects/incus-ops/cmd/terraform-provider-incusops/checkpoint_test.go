package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func TestCheckpointConditionalWrites(t *testing.T) {
	var exists atomic.Bool
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && !exists.Load():
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, "<Error><Code>NoSuchKey</Code></Error>")
		case r.Method == http.MethodGet:
			w.Header().Set("ETag", `"old"`)
			_, _ = fmt.Fprint(w, "{}")
		case r.Method == http.MethodPut && !exists.Load() && r.Header.Get("If-None-Match") == "*":
			exists.Store(true)
			w.Header().Set("ETag", `"old"`)
		case r.Method == http.MethodPut && r.Header.Get("If-Match") == `"old"`:
			w.Header().Set("ETag", `"new"`)
		default:
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = fmt.Fprint(w, "<Error><Code>PreconditionFailed</Code></Error>")
		}
	}))
	defer host.Close()

	client := s3.New(s3.Options{
		Region: "auto", BaseEndpoint: &host.URL, UsePathStyle: true,
		Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("fixture", "fixture", "")),
	})
	newStore := func() *checkpointStore {
		return &checkpointStore{client: client, bucket: "test", key: "x.bootstrap.json"}
	}
	ctx := context.Background()
	first, stale := newStore(), newStore()
	for _, store := range []*checkpointStore{first, stale} {
		if _, err := store.Load(ctx); err != os.ErrNotExist {
			t.Fatalf("load missing checkpoint: %v", err)
		}
	}
	if err := first.Save(ctx, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if err := stale.Save(ctx, []byte("{}")); err == nil {
		t.Fatal("stale writer replaced the reserved checkpoint")
	}
	update := newStore()
	if _, err := update.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if err := update.Save(ctx, []byte("{}")); err != nil {
		t.Fatal(err)
	}
}

func TestProviderSchema(t *testing.T) {
	if err := provider().InternalValidate(); err != nil {
		t.Fatal(err)
	}
}
