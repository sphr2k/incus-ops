package incusapi

import (
	"context"
	"errors"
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
		{api.StatusErrorf(http.StatusInternalServerError, denial), false},
		{api.StatusErrorf(http.StatusBadRequest, "generic failure"), false},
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
	c, err := Connect(t.Context(), newTestMethodServer(t, http.MethodPut, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			replyServer(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"type":"error","error_code":400,"error":"Failed checking if instance update allowed: Invalid device"}`))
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
	if op != uuid.Nil || err != ErrUnsafeMutation {
		t.Fatalf("unexpected result: %v, %v", op, err)
	}
}
