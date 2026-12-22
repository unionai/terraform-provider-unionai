package provider

import (
	"context"
	"fmt"
	"strings"
	"time"

	flytecommon "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/common"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/unionai/cloud/gen/pb-go/cluster"
	"github.com/unionai/cloud/gen/pb-go/clusterpool"
	"github.com/unionai/cloud/gen/pb-go/common"
	"github.com/unionai/cloud/gen/pb-go/queue"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// clusterPoolDeleteTimeout bounds how long destroy waits for deleting members to go away.
	clusterPoolDeleteTimeout = 15 * time.Minute
	clusterPoolPollInterval  = 5 * time.Second

	clusterPoolMemberPageSize = 100
)

// clusterPoolMember is a live cluster or queue assigned to a pool, which blocks its deletion.
type clusterPoolMember struct {
	kind  string
	name  string
	state string
	// deleting members go away by themselves. No other state leads there without someone acting.
	deleting bool
}

func describeMembers(members []clusterPoolMember) string {
	lines := make([]string, 0, len(members))
	for _, member := range members {
		lines = append(lines, fmt.Sprintf("  - %s %q (%s)", member.kind, member.name, member.state))
	}
	return strings.Join(lines, "\n")
}

// deletePool deletes a pool, waiting while everything that blocks it is already being deleted.
// Anything else in the pool needs someone to act, so it fails at once.
func (r *ClusterPoolResource) deletePool(ctx context.Context, org, name string) diag.Diagnostics {
	waitCtx, cancel := context.WithTimeout(ctx, r.deleteTimeout)
	defer cancel()

	var diags diag.Diagnostics
	var lastErr error
	var blocking []clusterPoolMember
	waiting, refusedWhileEmpty := false, false

	for {
		_, err := r.conn.Delete(waitCtx, &clusterpool.DeleteRequest{Id: clusterPoolId(org, name)})
		switch {
		case err == nil || status.Code(err) == codes.NotFound:
			return diags
		case waitCtx.Err() != nil:
			diags.Append(r.deleteStopped(ctx, name, blocking, lastErr))
			return diags
		case status.Code(err) == codes.FailedPrecondition:
			refusal := err
			members, err := r.poolMembers(waitCtx, org, name)
			switch {
			case waitCtx.Err() != nil:
				diags.Append(r.deleteStopped(ctx, name, blocking, lastErr))
				return diags
			case err != nil && !isTransient(err):
				diags.Append(clusterPoolNotEmpty(name, refusal, fmt.Sprintf("Listing what is in the pool failed: %s", err)))
				return diags
			case err != nil:
				lastErr = err
			case len(members) == 0:
				// The last member went away in between, or an earlier attempt deleted the pool.
				// Being refused twice with nothing in sight means something else is wrong.
				pool, getDiags := r.get(waitCtx, org, name)
				if !getDiags.HasError() && pool == nil {
					return diags
				}
				if refusedWhileEmpty {
					diags.Append(clusterPoolNotEmpty(name, refusal, "No cluster or queue in the pool is visible to this API key."))
					return diags
				}
				refusedWhileEmpty, blocking = true, nil
			default:
				refusedWhileEmpty, lastErr, blocking = false, nil, members
				var stuck []clusterPoolMember
				for _, member := range members {
					if !member.deleting {
						stuck = append(stuck, member)
					}
				}
				if len(stuck) > 0 {
					diags.Append(clusterPoolNotEmpty(name, refusal, "These are not being deleted:\n"+describeMembers(stuck)))
					return diags
				}
			}
			waiting = true
		case waiting && isTransient(err):
			lastErr = err
		default:
			diags.Append(clusterPoolError("delete", org, name, err))
			return diags
		}

		tflog.Info(ctx, "Waiting for the cluster pool's clusters and queues to finish deleting", map[string]interface{}{
			"cluster_pool": name,
			"blocking":     describeMembers(blocking),
			"last_error":   fmt.Sprint(lastErr),
		})
		select {
		case <-waitCtx.Done():
			diags.Append(r.deleteStopped(ctx, name, blocking, lastErr))
			return diags
		case <-time.After(r.pollInterval):
		}
	}
}

// poolMembers lists the live clusters and queues in a pool. It filters here rather than in the
// request, so it does not depend on which filters the control plane supports.
func (r *ClusterPoolResource) poolMembers(ctx context.Context, org, name string) ([]clusterPoolMember, error) {
	var members []clusterPoolMember

	for token := ""; ; {
		page, err := r.clusters.ListClusters(ctx, &cluster.ListRequest{
			Organization: org,
			Request:      &common.ListRequest{Limit: clusterPoolMemberPageSize, Token: token},
		})
		if err != nil {
			return nil, err
		}
		for _, item := range page.GetClusters() {
			state := item.GetDrainStatus().GetOverallState()
			if item.GetPool().GetName() != name || state == cluster.ClusterState_CLUSTER_STATE_DELETED {
				continue
			}
			members = append(members, clusterPoolMember{
				kind:     "cluster",
				name:     item.GetSpec().GetId().GetName(),
				state:    strings.ToLower(strings.TrimPrefix(state.String(), "CLUSTER_STATE_")),
				deleting: state == cluster.ClusterState_CLUSTER_STATE_DELETING,
			})
		}
		if token = page.GetToken(); token == "" {
			break
		}
	}

	for token := ""; ; {
		page, err := r.queues.ListQueues(ctx, &queue.ListQueuesRequest{
			Organization: org,
			Request:      &flytecommon.ListRequest{Limit: clusterPoolMemberPageSize, Token: token},
		})
		if err != nil {
			return nil, err
		}
		for _, item := range page.GetQueues() {
			state := item.GetStatus().GetState()
			if item.GetSpec().GetClusterPoolName() != name || state == queue.QueueState_QUEUE_STATE_DELETED {
				continue
			}
			members = append(members, clusterPoolMember{
				kind:     "queue",
				name:     item.GetId().GetName(),
				state:    strings.ToLower(strings.TrimPrefix(state.String(), "QUEUE_STATE_")),
				deleting: state == queue.QueueState_QUEUE_STATE_DELETING,
			})
		}
		if token = page.GetToken(); token == "" {
			return members, nil
		}
	}
}

// isTransient reports whether a call may succeed if it is simply made again.
func isTransient(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted:
		return true
	}
	return false
}

func clusterPoolNotEmpty(name string, refusal error, detail string) diag.Diagnostic {
	return diag.NewErrorDiagnostic(
		"Unable to delete cluster pool",
		fmt.Sprintf(
			"The control plane refused to delete cluster pool %q: %s\n\n%s\n\n"+
				"A pool can only be deleted once no live cluster or queue is assigned to it. Move or delete them first, "+
				"including the organization's `default` queue if it is in this pool, then run destroy again.",
			name, refusal, detail,
		),
	)
}

// deleteStopped reports a wait that ended early: ctx was cancelled, or the timeout passed.
func (r *ClusterPoolResource) deleteStopped(ctx context.Context, name string, blocking []clusterPoolMember, lastErr error) diag.Diagnostic {
	summary, detail := "Timed out deleting cluster pool", fmt.Sprintf("Cluster pool %q was not deleted within %s.", name, r.deleteTimeout)
	if ctx.Err() != nil {
		summary, detail = "Cluster pool deletion interrupted", fmt.Sprintf("Destroy was interrupted before cluster pool %q was deleted.", name)
	}
	if len(blocking) > 0 {
		detail += "\n\nStill in the pool when last checked:\n" + describeMembers(blocking)
	}
	if lastErr != nil {
		detail += fmt.Sprintf("\n\nLast error: %s", lastErr)
	}
	return diag.NewErrorDiagnostic(summary, detail+"\n\nThe pool stays in Terraform state. Run destroy again to continue.")
}
