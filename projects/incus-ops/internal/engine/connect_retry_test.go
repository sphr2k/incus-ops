package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/incusapi"
)

func TestReconcilerRetriesItsFirstIncusConnection(t *testing.T) {
	unreachable := errors.New("dial tcp: no route to host")
	calls := 0
	client, err := connectIncus(t.Context(), func() (*incusapi.Client, error) {
		calls++
		if calls < 3 {
			return nil, unreachable
		}
		return &incusapi.Client{}, nil
	}, time.Minute, time.Millisecond)
	if err != nil || client == nil || calls != 3 {
		t.Fatalf("client %v, err %v after %d calls", client, err, calls)
	}

	calls = 0
	_, err = connectIncus(t.Context(), func() (*incusapi.Client, error) {
		calls++
		return nil, incusapi.ErrClusterMember
	}, time.Minute, time.Millisecond)
	if !errors.Is(err, incusapi.ErrClusterMember) || calls != 1 {
		t.Fatalf("a wrong member scope was retried: err %v after %d calls", err, calls)
	}

	calls = 0
	_, err = connectIncus(t.Context(), func() (*incusapi.Client, error) {
		calls++
		return nil, unreachable
	}, 20*time.Millisecond, 5*time.Millisecond)
	if !errors.Is(err, unreachable) || calls < 2 {
		t.Fatalf("window: err %v after %d calls", err, calls)
	}
}
