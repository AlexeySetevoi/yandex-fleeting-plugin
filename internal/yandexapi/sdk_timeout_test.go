package yandexapi

import (
	"context"
	"testing"
	"time"

	"github.com/yandex-cloud/go-sdk/v2/pkg/authentication"
	"github.com/yandex-cloud/go-sdk/v2/pkg/options"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSDKCallTimeout(t *testing.T) {
	client := newTestCompute(t, &fakeCloud{hangs: 1})
	client.callTimeout = 100 * time.Millisecond

	ctx := testContext(t)
	if _, err := client.ListInstances(ctx, "folder-1"); status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("ListInstances() = %v, want DeadlineExceeded", err)
	}
	if ctx.Err() != nil {
		t.Fatal("ListInstances() hung until the caller gave up")
	}
}

// Предел — на каждый опрос, а не на ожидание целиком.
func TestSDKCallTimeoutAppliesToEachPoll(t *testing.T) {
	cloud := &fakeCloud{pendingPolls: 10}
	client := newTestCompute(t, cloud)
	client.pollInterval = func(int) time.Duration { return 30 * time.Millisecond }

	op := createForWait(t, client)
	client.callTimeout = 200 * time.Millisecond
	cloud.mu.Lock()
	cloud.hangs = 1
	cloud.mu.Unlock()

	start := time.Now()
	if _, err := op.Wait(testContext(t)); err != nil {
		t.Fatalf("Wait() = %v, want it to outlive a hung poll", err)
	}
	if elapsed := time.Since(start); elapsed < 2*client.callTimeout {
		t.Fatalf("Wait() took %s: the test no longer exceeds the call timeout", elapsed)
	}
}

// hungAuthenticator — IAM, который не отвечает.
type hungAuthenticator struct{ authentication.Authenticator }

func (hungAuthenticator) CreateIAMToken(ctx context.Context) (authentication.IamToken, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestSDKCallTimeoutCoversIAMToken(t *testing.T) {
	client := newTestCompute(t, &fakeCloud{}, options.WithAuthenticator(hungAuthenticator{}))
	client.callTimeout = 100 * time.Millisecond

	ctx := testContext(t)
	if _, err := client.ListInstances(ctx, "folder-1"); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("ListInstances() = %v, want Unauthenticated", err)
	}
	if ctx.Err() != nil {
		t.Fatal("ListInstances() waited for the IAM token until the caller gave up")
	}
}
