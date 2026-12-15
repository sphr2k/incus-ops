package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/sphr2k/incus-ops/internal/bootstrap"
)

// OpenTofu owns the writer lock. Conditional writes also protect the
// checkpoint from a plan that starts before an Apply acquires that lock.
type checkpointStore struct {
	client      *s3.Client
	bucket, key string
	etag        *string
	loaded      bool
}

func (s *checkpointStore) Load(ctx context.Context) ([]byte, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &s.key})
	if err != nil {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchKey" {
			s.loaded = true
			s.etag = nil
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	defer func() { _ = out.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(out.Body, bootstrap.MaxCheckpointSize+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > bootstrap.MaxCheckpointSize || aws.ToString(out.ETag) == "" {
		return nil, errors.New("invalid R2 bootstrap checkpoint")
	}
	s.loaded = true
	s.etag = out.ETag
	return raw, nil
}

func (s *checkpointStore) Save(ctx context.Context, raw []byte) error {
	if !s.loaded {
		return errors.New("load the checkpoint before saving")
	}
	input := &s3.PutObjectInput{
		Bucket: &s.bucket, Key: &s.key, Body: bytes.NewReader(raw),
		ContentType: aws.String("application/json"),
		IfMatch:     s.etag,
	}
	if s.etag == nil {
		input.IfNoneMatch = aws.String("*")
	}
	out, err := s.client.PutObject(ctx, input)
	if err != nil {
		return err
	}
	if aws.ToString(out.ETag) == "" {
		return errors.New("R2 did not confirm the checkpoint ETag")
	}
	s.etag = out.ETag
	return nil
}
