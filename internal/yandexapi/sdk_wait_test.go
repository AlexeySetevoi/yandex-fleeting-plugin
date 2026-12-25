package yandexapi

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func createForWait(t *testing.T, client *sdkCompute) CreateOperation {
	t.Helper()

	op, err := client.CreateInstance(testContext(t), CreateInstanceRequest{Name: "runner-ffff6666"})
	if err != nil {
		t.Fatalf("CreateInstance() = %v", err)
	}
	return op
}

func TestSDKWaitSurvivesTransientPollErrors(t *testing.T) {
	cloud := &fakeCloud{pollErrs: []error{
		status.Error(codes.Unavailable, "connection reset"),
		status.Error(codes.Internal, "internal error"),
		status.Error(codes.DeadlineExceeded, "too slow"),
		status.Error(codes.ResourceExhausted, "too many requests"),
		status.Error(codes.Unauthenticated, "iam Token create failed"),
	}}
	op := createForWait(t, newTestCompute(t, cloud))

	instance, err := op.Wait(testContext(t))
	if err != nil || instance.ID != "new-instance" {
		t.Fatalf("Wait() = %+v, %v, want the instance", instance, err)
	}
	if cloud.polls != 6 {
		t.Fatalf("operation polls = %d, want 6 (five failed, one done)", cloud.polls)
	}
}

func TestSDKWaitStopsOnPermanentPollError(t *testing.T) {
	cloud := &fakeCloud{pollErrs: []error{status.Error(codes.PermissionDenied, "denied")}}
	op := createForWait(t, newTestCompute(t, cloud))

	if _, err := op.Wait(testContext(t)); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("Wait() = %v, want PermissionDenied", err)
	}
}

// Те же коды в результате операции — отказ облака, а не сбой опроса.
func TestSDKWaitReportsOperationError(t *testing.T) {
	for _, code := range []codes.Code{codes.Unavailable, codes.ResourceExhausted} {
		for _, createDone := range []bool{false, true} {
			cloud := &fakeCloud{createDone: createDone, operationErr: status.Error(code, "zone is full")}
			op := createForWait(t, newTestCompute(t, cloud))

			_, err := op.Wait(testContext(t))
			if status.Code(err) != code || !strings.Contains(err.Error(), "zone is full") {
				t.Errorf("Wait(createDone=%v) = %v, want the %s operation error", createDone, err, code)
			}
			if id := op.InstanceID(); id != "new-instance" {
				t.Errorf("InstanceID() after Wait = %q, want new-instance", id)
			}
			if cloud.polls > 1 {
				t.Errorf("Wait(createDone=%v) polled a finished operation %d times", createDone, cloud.polls)
			}
		}
	}
}

func TestSDKWaitCancelledDuringTransientErrors(t *testing.T) {
	cloud := &fakeCloud{pollErrs: []error{status.Error(codes.Unavailable, "connection reset")}}
	client := newTestCompute(t, cloud)
	client.pollInterval = func(int) time.Duration { return time.Hour }
	op := createForWait(t, client)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	if _, err := op.Wait(ctx); err == nil {
		t.Fatal("Wait() = nil although the operation never finished")
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("Wait() returned after %s, want right after the cancellation", elapsed)
	}
}
