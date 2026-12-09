package incusapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

func TestInstanceUpdateDenialClassification(t *testing.T) {
	const denial = "Failed checking if instance update allowed: Invalid device: Attaching disks not backed by a pool is forbidden"
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{api.StatusErrorf(http.StatusBadRequest, denial), true},
		{api.StatusErrorf(http.StatusForbidden, denial), true},
		{api.StatusErrorf(http.StatusUnprocessableEntity, denial), true},
		{api.StatusErrorf(http.StatusBadRequest, "Invalid device: disk pool missing"), true},
		{api.StatusErrorf(http.StatusForbidden, "not authorized"), true},
		{api.StatusErrorf(http.StatusUnprocessableEntity, "invalid configuration"), true},
		{api.StatusErrorf(http.StatusPreconditionFailed, "etag mismatch"), false},
		{api.StatusErrorf(http.StatusInternalServerError, denial), false},
		{errors.New(denial), false},
		{context.DeadlineExceeded, false},
		{nil, false},
	} {
		if got := instanceUpdateDenied(tc.err); got != tc.want {
			t.Errorf("%v: got %t want %t", tc.err, got, tc.want)
		}
	}
}

func TestUpdateInstanceReturnsSanitizedAdmissionDenial(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusUnprocessableEntity} {
		t.Run(fmt.Sprintf("http-%d", code), func(t *testing.T) {
			c, err := Connect(t.Context(), newTestMethodServer(t, http.MethodPut, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					replyServer(w)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(code)
				_, _ = fmt.Fprintf(w, `{"type":"error","error_code":%d,"error":"Invalid device"}`, code)
			}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(c.Close)
			w, err := NewWriter(c)
			if err != nil {
				t.Fatal(err)
			}
			op, err := w.UpdateInstance(t.Context(), "app", `"rev1"`, api.InstancePut{})
			if op != uuid.Nil || !errors.Is(err, ErrUnsafeMutation) {
				t.Fatalf("http %d: unexpected result: %v, %v", code, op, err)
			}
		})
	}
}

func TestUpdateInstancePreservesPreconditionFailed(t *testing.T) {
	c, err := Connect(t.Context(), newTestMethodServer(t, http.MethodPut, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			replyServer(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPreconditionFailed)
		_, _ = w.Write([]byte(`{"type":"error","error_code":412,"error":"ETag mismatch"}`))
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	w, err := NewWriter(c)
	if err != nil {
		t.Fatal(err)
	}
	op, err := w.UpdateInstance(t.Context(), "app", `"rev1"`, api.InstancePut{})
	if op != uuid.Nil || !api.StatusErrorCheck(err, http.StatusPreconditionFailed) {
		t.Fatalf("unexpected result: %v, %v", op, err)
	}
}
