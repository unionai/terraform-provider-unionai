package provider

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/unionai/cloud/gen/pb-go/cluster"
	"github.com/unionai/cloud/gen/pb-go/clusterpool"
	"github.com/unionai/cloud/gen/pb-go/queue"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	clusterActive   = cluster.ClusterState_CLUSTER_STATE_ACTIVE
	clusterDeleting = cluster.ClusterState_CLUSTER_STATE_DELETING
	queueActive     = queue.QueueState_QUEUE_STATE_ACTIVE
	queueDrained    = queue.QueueState_QUEUE_STATE_DRAINED
	queueDeleting   = queue.QueueState_QUEUE_STATE_DELETING
)

// TestClusterPoolResource_DeletePool covers when a delete waits and when it gives up, without
// the Terraform CLI. The pool `other` has a live cluster that must never matter.
func TestClusterPoolResource_DeletePool(t *testing.T) {
	const longTimeout = 10 * time.Second

	for _, testCase := range []struct {
		name     string
		clusters map[string]cluster.ClusterState
		queues   map[string]queue.QueueState
		timeout  time.Duration
		listErr  error
		// onDelete changes the pool as deletes are attempted.
		onDelete func(fake *fakeClusterPoolServer, pool *fakeClusterPoolRecord, cancel context.CancelFunc, attempt int)

		wantDeleted bool
		// wantAttempts is the exact number of Delete calls, or 0 to not check.
		wantAttempts int
		wantError    []string
	}{
		{name: "empty pool", timeout: longTimeout, wantDeleted: true, wantAttempts: 1},
		{
			name:     "waits for a deleting cluster and its queue",
			clusters: map[string]cluster.ClusterState{"prod": clusterDeleting},
			queues:   map[string]queue.QueueState{"prod": queueDeleting},
			timeout:  longTimeout,
			onDelete: func(_ *fakeClusterPoolServer, pool *fakeClusterPoolRecord, _ context.CancelFunc, attempt int) {
				switch attempt {
				case 3:
					pool.clusters = nil
				case 4:
					pool.queues = nil
				}
			},
			wantDeleted: true, wantAttempts: 4,
		},
		{
			name:     "tolerates transient list errors",
			clusters: map[string]cluster.ClusterState{"prod": clusterDeleting},
			timeout:  longTimeout,
			onDelete: func(fake *fakeClusterPoolServer, pool *fakeClusterPoolRecord, _ context.CancelFunc, attempt int) {
				fake.listErr = nil
				if attempt == 2 {
					fake.listErr = status.Error(codes.Unavailable, "try again")
				}
				if attempt == 4 {
					pool.clusters = nil
				}
			},
			wantDeleted: true, wantAttempts: 4,
		},
		{
			name:     "times out",
			clusters: map[string]cluster.ClusterState{"prod": clusterDeleting},
			timeout:  100 * time.Millisecond,
			wantError: []string{
				"Timed out deleting cluster pool", "within 100ms", `cluster "prod" (deleting)`, "stays in Terraform state",
			},
		},
		{
			name:         "live cluster fails at once, on a later page too",
			clusters:     map[string]cluster.ClusterState{"first": clusterDeleting, "second": clusterActive},
			timeout:      longTimeout,
			wantAttempts: 1,
			wantError:    []string{"Unable to delete cluster pool", `cluster "second" (active)`},
		},
		{
			name:         "queue nobody is deleting fails at once",
			clusters:     map[string]cluster.ClusterState{"prod": clusterDeleting},
			queues:       map[string]queue.QueueState{"prod": queueDeleting, "default": queueActive},
			timeout:      longTimeout,
			wantAttempts: 1,
			wantError:    []string{"Unable to delete cluster pool", `queue "default" (active)`},
		},
		{
			name:         "drained queue fails at once",
			queues:       map[string]queue.QueueState{"batch": queueDrained},
			timeout:      longTimeout,
			wantAttempts: 1,
			wantError:    []string{`queue "batch" (drained)`},
		},
		{
			name:     "member added while waiting fails",
			clusters: map[string]cluster.ClusterState{"prod": clusterDeleting},
			timeout:  longTimeout,
			onDelete: func(_ *fakeClusterPoolServer, pool *fakeClusterPoolRecord, _ context.CancelFunc, attempt int) {
				if attempt == 3 {
					pool.clusters["new"] = clusterActive
				}
			},
			wantAttempts: 3,
			wantError:    []string{`cluster "new" (active)`},
		},
		{
			name:         "members cannot be listed",
			clusters:     map[string]cluster.ClusterState{"prod": clusterDeleting},
			timeout:      longTimeout,
			listErr:      status.Error(codes.PermissionDenied, "no access"),
			wantAttempts: 1,
			wantError:    []string{"Unable to delete cluster pool", "no access"},
		},
		{
			name:     "cancelled",
			clusters: map[string]cluster.ClusterState{"prod": clusterDeleting},
			timeout:  longTimeout,
			onDelete: func(_ *fakeClusterPoolServer, _ *fakeClusterPoolRecord, cancel context.CancelFunc, attempt int) {
				if attempt == 3 {
					cancel()
				}
			},
			wantAttempts: 3,
			wantError:    []string{"Cluster pool deletion interrupted", `cluster "prod" (deleting)`},
		},
		{
			name:    "deleted by someone else while waiting",
			timeout: longTimeout,
			clusters: map[string]cluster.ClusterState{
				"prod": clusterDeleting,
			},
			onDelete: func(_ *fakeClusterPoolServer, pool *fakeClusterPoolRecord, _ context.CancelFunc, attempt int) {
				pool.deleted = attempt == 2
			},
			wantDeleted: true, wantAttempts: 2,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fake, conn := startFakeClusterPoolServer(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			pool := &fakeClusterPoolRecord{clusters: testCase.clusters, queues: testCase.queues}
			fake.pools["gpu"] = pool
			fake.pools["other"] = &fakeClusterPoolRecord{clusters: map[string]cluster.ClusterState{"elsewhere": clusterActive}}
			fake.listErr = testCase.listErr
			if testCase.onDelete != nil {
				fake.onDelete = func(attempt int) { testCase.onDelete(fake, pool, cancel, attempt) }
			}

			poolResource := &ClusterPoolResource{
				conn:          clusterpool.NewClusterPoolServiceClient(conn),
				clusters:      cluster.NewClusterServiceClient(conn),
				queues:        queue.NewQueueServiceClient(conn),
				client:        &providerContext{conn: conn, org: "acme"},
				deleteTimeout: testCase.timeout,
				pollInterval:  5 * time.Millisecond,
			}
			diags := poolResource.deletePool(ctx, "acme", "gpu")

			var message strings.Builder
			for _, diagnostic := range diags {
				message.WriteString(diagnostic.Summary() + "\n" + diagnostic.Detail() + "\n")
			}
			if diags.HasError() != (len(testCase.wantError) > 0) {
				t.Fatalf("unexpected result: %q", message.String())
			}
			for _, want := range testCase.wantError {
				if !strings.Contains(message.String(), want) {
					t.Errorf("error does not mention %q:\n%s", want, message.String())
				}
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if pool.deleted != testCase.wantDeleted {
				t.Errorf("deleted = %v, want %v", pool.deleted, testCase.wantDeleted)
			}
			if testCase.wantAttempts != 0 && fake.attempts != testCase.wantAttempts {
				t.Errorf("Delete was called %d times, want %d", fake.attempts, testCase.wantAttempts)
			}
		})
	}
}
